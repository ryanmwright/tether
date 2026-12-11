// Package desktop writes the local .desktop entries that go with remote
// apps, and keeps their icons.
//
// A window shown through waypipe keeps the remote app's Wayland app_id. The
// desktop finds its taskbar icon by matching that app_id to a local .desktop
// file (its name, or StartupWMClass), and an app that's only installed on the
// remote has none. So tether writes an entry per app, with StartupWMClass set
// to the app_id and Icon pointing at a copy of the remote's icon (or at the
// same icon name, if a local theme has it). The same entries are the app
// launcher entries: hidden (NoDisplay) unless the app asks to be shown.
//
// Entries are $XDG_DATA_HOME/applications/tether-*.desktop, and icons
// $XDG_DATA_HOME/tether/icons/<host>/.
package desktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ryanmwright/tether/internal/waypipe"
)

// Prefix starts the name of every entry tether writes.
const Prefix = "tether-"

// Dirs is where entries and icons go.
type Dirs struct {
	Applications string // .desktop entries
	Icons        string // the icon cache, by host
}

// DirsIn is the layout under a data home ($XDG_DATA_HOME).
func DirsIn(dataHome string) Dirs {
	return Dirs{
		Applications: filepath.Join(dataHome, "applications"),
		Icons:        filepath.Join(dataHome, "tether", "icons"),
	}
}

// Entry is one app's .desktop entry.
type Entry struct {
	ID             string   // the file name without .desktop; starts with Prefix
	Name           string   // e.g. "Kate (Office)"
	Exec           []string // the command line, unquoted
	Icon           string   // an icon file, or a theme icon name
	StartupWMClass string   // the window's app_id
	NoDisplay      bool     // keep it out of menus: only for the taskbar icon
	// Aliases are other app_ids the window may have. Each gets a hidden entry
	// of its own, ID--alias, that's otherwise the same.
	Aliases   []string
	App, Host string // tether's names for it, recorded in the entry
}

// AppEntryID is the entry ID for app name in profile.
func AppEntryID(profile, name string) string { return Prefix + safe(profile) + "-" + safe(name) }

// AdhocEntryID is the entry ID for an app launched by hand on host.
func AdhocEntryID(host, name string) string { return Prefix + "adhoc-" + safe(host) + "-" + safe(name) }

// safe keeps the characters desktop file IDs should have.
func safe(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		}
		return '_'
	}, s)
}

// Content is the entry's file contents.
func (e Entry) Content() string {
	var b strings.Builder
	line := func(k, v string) { fmt.Fprintf(&b, "%s=%s\n", k, escape(v)) }
	b.WriteString("[Desktop Entry]\n")
	line("Type", "Application")
	line("Version", "1.5")
	line("Name", e.Name)
	// Exec is a string value too: the quoting comes first, then the escapes.
	line("Exec", ExecLine(e.Exec))
	if e.Icon != "" {
		line("Icon", e.Icon)
	}
	if e.StartupWMClass != "" {
		line("StartupWMClass", e.StartupWMClass)
	}
	line("Categories", "Network;RemoteAccess;")
	if e.NoDisplay {
		line("NoDisplay", "true")
	}
	if e.App != "" {
		line("X-Tether-App", e.App)
	}
	if e.Host != "" {
		line("X-Tether-Host", e.Host)
	}
	return b.String()
}

// escape applies the string value escapes of the Desktop Entry spec.
func escape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\t", `\t`, "\r", `\r`)
	return r.Replace(s)
}

// ExecLine quotes args for an Exec key, by the Desktop Entry spec: arguments
// with reserved characters in double quotes, with ", `, $ and \ escaped, and
// % doubled everywhere.
func ExecLine(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		a = strings.ReplaceAll(a, "%", "%%")
		if a == "" || strings.ContainsAny(a, " \t\n\"'\\><~|&;$*?#()`") {
			a = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", `$`, `\$`).Replace(a) + `"`
		}
		q[i] = a
	}
	return strings.Join(q, " ")
}

// aliasSep joins an entry ID and an alias in the alias entry's ID.
const aliasSep = "--"

// BaseID is the ID of the entry that entry id is an alias of, or id.
func BaseID(id string) string {
	base, _, _ := strings.Cut(id, aliasSep)
	return base
}

// Write writes e and its aliases where they changed, and removes aliases it
// no longer has. It reports whether any entry is new, which is when the
// desktop may need telling (see Refresh).
func (d Dirs) Write(e Entry) (created bool, err error) {
	if !strings.HasPrefix(e.ID, Prefix) || strings.Contains(e.ID, aliasSep) {
		return false, fmt.Errorf("entry %q: not one of tether's", e.ID)
	}
	want := map[string]bool{}
	for _, alias := range e.Aliases {
		a := e
		a.ID, a.StartupWMClass, a.NoDisplay, a.Aliases = e.ID+aliasSep+safe(alias), alias, true, nil
		want[a.ID] = true
		c, err := d.writeOne(a)
		if err != nil {
			return created, err
		}
		created = created || c
	}
	if err := d.removeAliases(e.ID, want); err != nil {
		return created, err
	}
	c, err := d.writeOne(e)
	return created || c, err
}

func (d Dirs) writeOne(e Entry) (created bool, err error) {
	if !strings.HasPrefix(e.ID, Prefix) {
		return false, fmt.Errorf("entry %q: not one of tether's", e.ID)
	}
	path := filepath.Join(d.Applications, e.ID+".desktop")
	content := []byte(e.Content())
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, content) {
		return false, nil
	}
	created = errors.Is(err, fs.ErrNotExist)
	return created, writeAtomic(path, content, 0o644)
}

// Read reads back entry id as written: its Name, Icon, StartupWMClass and
// NoDisplay, and its Aliases (from the alias entries). ok is false when
// there's no such entry.
func (d Dirs) Read(id string) (e Entry, ok bool) {
	e.ID = id
	data, err := os.ReadFile(filepath.Join(d.Applications, id+".desktop"))
	if err != nil {
		return e, false
	}
	pe := waypipe.ParseDesktopEntry(string(data))
	e.Name, e.Icon, e.StartupWMClass, e.NoDisplay = pe.Name, pe.Icon, pe.StartupWMClass, pe.NoDisplay
	files, _ := filepath.Glob(filepath.Join(d.Applications, id+aliasSep+"*.desktop"))
	slices.Sort(files)
	for _, f := range files {
		if data, err := os.ReadFile(f); err == nil {
			if c := waypipe.ParseDesktopEntry(string(data)).StartupWMClass; c != "" {
				e.Aliases = append(e.Aliases, c)
			}
		}
	}
	return e, true
}

// Remove removes entry id and its aliases, if they're there.
func (d Dirs) Remove(id string) error {
	if !strings.HasPrefix(id, Prefix) {
		return fmt.Errorf("entry %q: not one of tether's", id)
	}
	if err := d.removeAliases(id, nil); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(d.Applications, id+".desktop"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Sweep removes tether's entries whose ID keep doesn't want, and returns
// their IDs.
func (d Dirs) Sweep(keep func(id string) bool) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(d.Applications, Prefix+"*.desktop"))
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".desktop")
		if keep(id) {
			continue
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, id)
	}
	return removed, errors.Join(errs...)
}

// iconExts are the icon formats the cache keeps.
var iconExts = []string{".svg", ".png"}

// CachedIcon is the cached icon for key on host, and the stamp it was
// stored with; empty if there's none.
func (d Dirs) CachedIcon(host, key string) (path, stamp string) {
	base := filepath.Join(d.Icons, safe(host), safe(key))
	for _, ext := range iconExts {
		if _, err := os.Stat(base + ext); err == nil {
			s, _ := os.ReadFile(base + ".stamp")
			return base + ext, strings.TrimSpace(string(s))
		}
	}
	return "", ""
}

// StoreIcon caches the icon for key on host, replacing any older one, and
// returns its path. stamp is what the remote said identifies this version
// of the file.
func (d Dirs) StoreIcon(host, key string, data []byte, stamp string) (string, error) {
	ext := ".png"
	if isSVG(data) {
		ext = ".svg"
	} else if !bytes.HasPrefix(data, []byte("\x89PNG")) {
		return "", errors.New("icon is neither SVG nor PNG")
	}
	base := filepath.Join(d.Icons, safe(host), safe(key))
	for _, other := range iconExts {
		if other != ext {
			os.Remove(base + other)
		}
	}
	if err := writeAtomic(base+ext, data, 0o644); err != nil {
		return "", err
	}
	return base + ext, writeAtomic(base+".stamp", []byte(stamp+"\n"), 0o644)
}

func isSVG(data []byte) bool {
	head := data[:min(len(data), 512)]
	return bytes.Contains(head, []byte("<svg")) || bytes.HasPrefix(bytes.TrimSpace(head), []byte("<?xml"))
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tether-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// IconDirs are where local icon themes live, by the icon theme spec:
// ~/.icons, $XDG_DATA_HOME/icons and each $XDG_DATA_DIRS/icons.
func IconDirs() []string {
	home, _ := os.UserHomeDir()
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	dirs := []string{filepath.Join(home, ".icons"), filepath.Join(dataHome, "icons")}
	dataDirs := os.Getenv("XDG_DATA_DIRS")
	if dataDirs == "" {
		dataDirs = "/usr/local/share:/usr/share"
	}
	for d := range strings.SplitSeq(dataDirs, ":") {
		if d != "" {
			dirs = append(dirs, filepath.Join(d, "icons"))
		}
	}
	return slices.Compact(dirs)
}

// ThemeHas says whether an icon theme in dirs has icon name, so an entry can
// name it and get this machine's version of it.
func ThemeHas(dirs []string, name string) bool {
	if name == "" || strings.ContainsAny(name, `/*?[\`) {
		return false
	}
	for _, d := range dirs {
		// theme/size/category/name (hicolor) or theme/category/size/name (breeze).
		for _, ext := range []string{".svg", ".png", ".svgz"} {
			if m, _ := filepath.Glob(filepath.Join(d, "*", "*", "*", name+ext)); len(m) > 0 {
				return true
			}
		}
	}
	return false
}

// Refresh tells KDE about new entries now, so a window that opens right
// away finds its icon: kbuildsycoca6, if it's installed. Other desktops
// watch the directory.
func Refresh(ctx context.Context) error {
	bin, err := exec.LookPath("kbuildsycoca6")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--noincremental").CombinedOutput()
	if err != nil {
		return fmt.Errorf("kbuildsycoca6: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// removeAliases removes id's alias entries that keep doesn't have.
func (d Dirs) removeAliases(id string, keep map[string]bool) error {
	files, err := filepath.Glob(filepath.Join(d.Applications, id+aliasSep+"*.desktop"))
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range files {
		if keep[strings.TrimSuffix(filepath.Base(f), ".desktop")] {
			continue
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
