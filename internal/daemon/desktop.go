package daemon

import (
	"cmp"
	"context"
	"encoding/base64"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ryanmwright/tether/internal/config"
	"github.com/ryanmwright/tether/internal/desktop"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/waypipe"
)

// tetherCommand is how a .desktop entry runs tether: by name if it's on
// PATH (so the entry survives an upgrade that moves the binary), else by
// this binary's path.
func tetherCommand() string {
	if _, err := exec.LookPath("tether"); err == nil {
		return "tether"
	}
	if p, err := os.Executable(); err == nil {
		return p
	}
	return "tether"
}

// entryID is the .desktop entry ID of app id (from appLaunch).
func entryID(host, id string) string {
	if isAdhocApp(id) {
		_, name, _ := strings.Cut(id, ":")
		return desktop.AdhocEntryID(host, name)
	}
	profile, name, _ := strings.Cut(id, "/")
	return desktop.AppEntryID(profile, name)
}

// hereTitle stands for this machine in the names of local apps' entries,
// as the host's name does for a remote's: "Kate (here)".
const hereTitle = "here"

// entryMu keeps writes of an app's entry from crossing: the daemon's on a
// config load, and a session's when it learns the app's app_id and icon.
var entryMu sync.Mutex

// baseEntry is app a's entry (ID id, from appLaunch) on host, before what
// the remote says about it: its name, how it runs, and whether launchers
// show it. Ad-hoc apps' entries are only for their taskbar icons.
func baseEntry(host, title string, local bool, id string, a config.App) desktop.Entry {
	if local {
		title = hereTitle
	}
	e := desktop.Entry{
		ID:   entryID(host, id),
		Name: a.DisplayLabel() + " (" + cmp.Or(title, host) + ")",
		App:  id,
		Host: host,
	}
	// --notify: started from a launcher, there's no terminal to ask or
	// report on.
	if isAdhocApp(id) {
		e.Exec = append([]string{tetherCommand(), "app", "run", "--notify", host, "--"}, a.Command...)
		e.NoDisplay = true
	} else {
		e.Exec = []string{tetherCommand(), "app", "run", "--notify", id}
		e.NoDisplay = !a.ShowInLauncher()
	}
	return e
}

// wantsEntry says whether app a on a host gets an entry at all. A remote
// app always does, for its taskbar icon, if only a hidden one; a local app
// has its own, so only when it's to show in launchers.
func wantsEntry(local bool, a config.App) bool { return !local || a.ShowInLauncher() }

// writeEntry writes e, and reports whether it's new: then the desktop
// needs telling (refreshDesktop).
func writeEntry(dirs desktop.Dirs, e desktop.Entry) (created bool, err error) {
	entryMu.Lock()
	defer entryMu.Unlock()
	return dirs.Write(e)
}

// refreshDesktop tells the desktop about new entries (desktop.Refresh).
func refreshDesktop(ctx context.Context, log *slog.Logger) {
	if err := desktop.Refresh(ctx); err != nil {
		log.Debug("refreshing the desktop's app database", "err", err)
	}
}

// resolveEntry writes the local .desktop entry for app a (ID id), with its
// icon: launchers list it, and a window finds its taskbar icon through it.
// It asks the host for the app's app_id and icon (the icon only when the
// cached copy is out of date), and returns the registry key it resolved,
// empty if it couldn't. Failing here doesn't stop a launch: the window just
// gets a generic icon.
func (s *session) resolveEntry(ctx context.Context, m *openssh.Master, w want, id string, a config.App, wa waypipe.App) string {
	local := m.IsLocal()
	cacheKey := strings.ReplaceAll(id, ":", "/")
	_, stamp := s.desktop.CachedIcon(s.name, cacheKey)
	wa.Resolve, wa.KnownIconStamp, wa.Native = true, stamp, local
	if local {
		wa.KnownIconStamp = waypipe.NoIconData // it's here already
	}
	wa.Move = string(config.MoveNever)
	rctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	out, code, msg := resolveApp(rctx, m, wa)
	if code != 0 || out.AppID == "" {
		s.log.Debug("resolving the app's app_id and icon", "app", id, "status", code, "err", msg)
		return out.Key
	}
	if !wantsEntry(local, a) {
		return out.Key
	}

	e := baseEntry(s.name, w.title, local, id, a)
	e.Icon = a.Icon
	switch {
	case local:
		// The app's own entry gives its windows their icon; this one only
		// launches it, so it doesn't claim the app_id.
		if e.Icon == "" {
			e.Icon = localIcon(out)
		}
	default:
		if out.AppIDFrom == "binary" {
			s.log.Warn("app_id guessed from the command's name; its taskbar icon may be generic: set app_id for it",
				"app", id, "app_id", out.AppID)
		}
		if e.Icon == "" {
			var err error
			if e.Icon, err = cacheIcon(s.desktop, s.name, cacheKey, out); err != nil {
				s.log.Warn("caching the app's icon", "app", id, "err", err)
			}
		}
		e.StartupWMClass, e.Aliases = out.AppID, out.AppIDAlts
	}
	if created, err := writeEntry(s.desktop, e); err != nil {
		s.log.Warn("writing the app's .desktop entry", "app", id, "err", err)
	} else if created {
		refreshDesktop(ctx, s.log) // before the app's window opens
	}
	return out.Key
}

// localIcon is the icon for an entry of an app installed here: its theme
// icon name, if a theme has it, else the file it resolved to.
func localIcon(out waypipe.Output) string {
	if !filepath.IsAbs(out.IconName) && desktop.ThemeHas(desktop.IconDirs(), out.IconName) {
		return out.IconName
	}
	return cmp.Or(out.IconPath, out.IconName)
}

// refreshEntries brings the entries of the host's apps up to date once per
// connection, in the background: their app_ids and icons, which only the
// host can tell, and which change when the app is updated there. Session
// goroutine only.
func (s *session) refreshEntries(ctx context.Context, m *openssh.Master, w want, rt *appRuntime) {
	if !w.desktopEntries {
		return
	}
	if rt.entriesFor != m {
		rt.entriesFor, rt.entriesDone = m, map[string]bool{}
	}
	var todo []wantApp
	for _, id := range slices.Sorted(maps.Keys(w.entries)) {
		if !rt.entriesDone[id] {
			rt.entriesDone[id] = true
			todo = append(todo, w.entries[id])
		}
	}
	if len(todo) == 0 {
		return
	}
	go func() {
		for _, wa := range todo {
			select {
			case <-m.Done():
				return
			case <-ctx.Done():
				return
			default:
			}
			s.resolveEntry(ctx, m, w, wa.app.ID(wa.profile), wa.app, appScript(wa.app, w))
		}
	}()
}

// cacheIcon stores the icon a resolve run sent (if it sent one, because the
// cached copy for key on host was out of date), and returns the icon an
// entry should name: the local theme's icon of the same name, if there is
// one, as it matches the rest of this desktop; otherwise the cached copy of
// the remote's; failing both, the remote's icon name.
func cacheIcon(dirs desktop.Dirs, host, key string, out waypipe.Output) (string, error) {
	var err error
	if out.IconB64 != "" {
		var data []byte
		if data, err = base64.StdEncoding.DecodeString(out.IconB64); err == nil {
			_, err = dirs.StoreIcon(host, key, data, out.IconStamp)
		}
	}
	icon := out.IconName
	if filepath.IsAbs(icon) || !desktop.ThemeHas(desktop.IconDirs(), icon) {
		if path, _ := dirs.CachedIcon(host, key); path != "" {
			icon = path
		}
	}
	return icon, err
}

// dropAdhocEntry removes the entry of an ad-hoc app once it has ended.
func (s *session) dropAdhocEntry(id string) {
	if !isAdhocApp(id) {
		return
	}
	if err := s.desktop.Remove(entryID(s.name, id)); err != nil {
		s.log.Warn("removing the app's .desktop entry", "app", id, "err", err)
	}
}

// sweepEntries removes .desktop entries tether wrote for apps that are gone
// from the config, and for ad-hoc apps that aren't running; all of them if
// entries are turned off. Callers hold d.mu.
func (d *Daemon) sweepEntries() {
	keep := map[string]bool{}
	if d.cfg.Defaults.DesktopEntries {
		for pname, p := range d.cfg.Profiles {
			host, _ := d.host(p.Host)
			for _, a := range p.Apps {
				if wantsEntry(host.Local, a) {
					keep[desktop.AppEntryID(pname, a.Name)] = true
				}
			}
		}
		for name, h := range d.sessions {
			h.s.mu.Lock()
			for id, st := range h.s.apps {
				if st.adhoc() && st.active() {
					keep[entryID(name, id)] = true
				}
			}
			h.s.mu.Unlock()
		}
	}
	removed, err := d.desktop.Sweep(func(id string) bool { return keep[desktop.BaseID(id)] })
	if err != nil {
		d.log.Warn("removing old .desktop entries", "err", err)
	}
	if len(removed) > 0 {
		d.log.Info("removed old .desktop entries", "entries", removed)
	}
}

// writeEntries writes an entry for each app in the config, whether its
// profile is up or not, so launchers list it and can bring it up. What only
// the host can tell (the app_id, the icon) is kept from the entry as last
// written, or taken from the icon cache, until the host's next connection
// fills it in (refreshEntries). Callers hold d.mu.
func (d *Daemon) writeEntries() {
	created := false
	if !d.cfg.Defaults.DesktopEntries {
		return
	}
	for _, pname := range slices.Sorted(maps.Keys(d.cfg.Profiles)) {
		p := d.cfg.Profiles[pname]
		host, ok := d.host(p.Host)
		if !ok {
			continue
		}
		for _, a := range p.Apps {
			if !wantsEntry(host.Local, a) {
				continue
			}
			id := a.ID(pname)
			e := baseEntry(p.Host, host.DisplayName, host.Local, id, a)
			old, _ := d.desktop.Read(e.ID)
			e.Icon, e.StartupWMClass, e.Aliases = old.Icon, old.StartupWMClass, old.Aliases
			switch {
			case a.Icon != "":
				e.Icon = a.Icon
			case e.Icon != "":
			case host.Local:
				e.Icon = guessLocalIcon(a)
			default:
				e.Icon, _ = d.desktop.CachedIcon(p.Host, id)
			}
			if a.AppID != "" && !host.Local {
				e.StartupWMClass, e.Aliases = a.AppID, nil // used alone, as on a launch
			}
			c, err := writeEntry(d.desktop, e)
			if err != nil {
				d.log.Warn("writing the app's .desktop entry", "app", id, "err", err)
			}
			created = created || c
		}
	}
	if created {
		go refreshDesktop(d.ctx, d.log) // not holding d.mu
	}
}

// guessLocalIcon is an icon for an entry of local app a before the app has
// been looked at: the theme icon named like its Flatpak or program, if
// there's one. Often there is (kate, org.kde.kate).
func guessLocalIcon(a config.App) string {
	name := a.Flatpak
	if name == "" && len(a.Command) > 0 {
		name = filepath.Base(a.Command[0])
	}
	if name != "" && desktop.ThemeHas(desktop.IconDirs(), name) {
		return name
	}
	return ""
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// resolveApp runs the launch script in resolve mode (wa.Resolve set): its
// report, its exit status, and its complaint, if any.
func resolveApp(ctx context.Context, m *openssh.Master, wa waypipe.App) (waypipe.Output, int, string) {
	cmd := m.Command(nil, wa.Command())
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var out waypipe.Output
	if err := cmd.Start(); err != nil {
		return out, -1, err.Error()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		cmd.Process.Kill()
		<-done
		return out, -1, "the remote didn't answer in time"
	}
	for line := range strings.Lines(stdout.String()) {
		out.ParseLine(line)
	}
	code := exitCode(err)
	if err == nil {
		code = 0
	}
	msg := ""
	for line := range strings.Lines(stderr.String()) {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "tether-app: "); ok {
			msg = m
		}
	}
	if msg == "" && err != nil {
		msg = cmp.Or(lastLine(stderr.String()), err.Error())
	}
	return out, code, msg
}
