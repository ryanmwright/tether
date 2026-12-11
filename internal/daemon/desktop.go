package daemon

import (
	"cmp"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ryanmwright/tether/internal/api"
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

// prepareEntry writes the local .desktop entry for the app l is about to
// launch, with its icon: the window's taskbar icon comes from it. It asks
// the remote for the app's app_id and icon (sent only when the cached copy
// is out of date), and returns the registry key it resolved, empty if it
// couldn't. Failing here doesn't stop the launch: the window just gets a
// generic icon.
func (s *session) prepareEntry(ctx context.Context, m *openssh.Master, w want, l appLaunch, wa waypipe.App) string {
	cacheKey := strings.ReplaceAll(l.id, ":", "/")
	_, stamp := s.desktop.CachedIcon(s.name, cacheKey)
	wa.Resolve, wa.KnownIconStamp = true, stamp
	wa.Move = string(config.MoveNever)
	rctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	out, code, msg := resolveApp(rctx, m, wa)
	if code != 0 || out.AppID == "" {
		s.log.Debug("resolving the app's app_id and icon", "app", l.id, "status", code, "err", msg)
		return out.Key
	}
	if out.AppIDFrom == "binary" {
		s.log.Warn("app_id guessed from the command's name; its taskbar icon may be generic: set app_id for it",
			"app", l.id, "app_id", out.AppID)
	}

	icon := l.app.Icon
	if icon == "" {
		var err error
		if icon, err = cacheIcon(s.desktop, s.name, cacheKey, out); err != nil {
			s.log.Warn("caching the app's icon", "app", l.id, "err", err)
		}
	}

	e := desktop.Entry{
		ID:             entryID(s.name, l.id),
		Name:           l.app.DisplayLabel() + " (" + cmp.Or(w.title, s.name) + ")",
		Icon:           icon,
		StartupWMClass: out.AppID,
		Aliases:        out.AppIDAlts,
		NoDisplay:      true,
		App:            l.id,
		Host:           s.name,
	}
	if isAdhocApp(l.id) {
		e.Exec = append([]string{tetherCommand(), "app", "run", s.name, "--"}, l.app.Command...)
	} else {
		e.Exec = []string{tetherCommand(), "app", "run", l.id}
	}
	created, err := s.desktop.Write(e)
	if err != nil {
		s.log.Warn("writing the app's .desktop entry", "app", l.id, "err", err)
		return out.Key
	}
	if created {
		if err := desktop.Refresh(ctx); err != nil {
			s.log.Debug("refreshing the desktop's app database", "err", err)
		}
	}
	return out.Key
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
			for _, a := range p.Apps {
				keep[desktop.AppEntryID(pname, a.Name)] = true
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

// checkApps reports, for each of the host's apps, what the remote resolves
// it to: whether it's there, and whether its app_id (for its taskbar icon)
// is known or a guess.
func (dr *doctor) checkApps(ctx context.Context, m *openssh.Master) {
	for _, a := range dr.apps {
		wa := appScript(a.app, want{})
		wa.Resolve, wa.KnownIconStamp, wa.Move = true, waypipe.NoIconData, string(config.MoveNever)
		out, code, msg := resolveApp(ctx, m, wa)
		name := a.id
		switch {
		case code != 0:
			dr.add("apps", name, api.CheckFail, msg, appFix(code))
		case out.AppIDFrom == "binary":
			dr.add("apps", name, api.CheckWarn,
				"app_id "+out.AppID+" is a guess (the command's name): the taskbar may show a generic icon for it",
				"set app_id for the app: start it, then read \"Desktop file name\" or \"Window class\" in Plasma's window rules → Detect Window Properties")
		default:
			detail := "app_id " + out.AppID
			if out.IconPath != "" {
				detail += ", icon " + out.IconPath
			}
			dr.add("apps", name, api.CheckOK, detail, "")
		}
	}
}

func appFix(code int) string {
	switch code {
	case waypipe.ExitMissing:
		return "install what's missing on the remote (waypipe, for one)"
	case waypipe.ExitNotFound:
		return "install the app on the remote, or fix its command, flatpak or desktop_entry"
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
