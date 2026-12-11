package desktop

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ryanmwright/tether/internal/waypipe"
)

func TestEntryContent(t *testing.T) {
	e := Entry{
		ID: AppEntryID("work", "kate"), Name: "Kate (Office)",
		Exec:           []string{"/opt/tether bin/tether", "app", "run", "work/kate"},
		Icon:           "/home/me/.local/share/tether/icons/laptop/work-kate.svg",
		StartupWMClass: "org.kde.kate", NoDisplay: true, App: "work/kate", Host: "laptop",
	}
	want := `[Desktop Entry]
Type=Application
Version=1.5
Name=Kate (Office)
Exec="/opt/tether bin/tether" app run work/kate
Icon=/home/me/.local/share/tether/icons/laptop/work-kate.svg
StartupWMClass=org.kde.kate
Categories=Network;RemoteAccess;
NoDisplay=true
X-Tether-App=work/kate
X-Tether-Host=laptop
`
	if got := e.Content(); got != want {
		t.Errorf("content:\n%s\nwant:\n%s", got, want)
	}
	if e.ID != "tether-work-kate" || AdhocEntryID("10.0.0.5", "my app") != "tether-adhoc-10.0.0.5-my_app" {
		t.Errorf("IDs: %q, %q", e.ID, AdhocEntryID("10.0.0.5", "my app"))
	}
}

// TestExecLine: what's written reads back as the same arguments.
func TestExecLine(t *testing.T) {
	args := []string{"tether", "app", "run", "dev", "--", "sh", "-c", `echo "$HOME" \ 'x' 50% ` + "`id`", "a=b", ""}
	e := Entry{ID: "tether-x", Name: "x", Exec: args}
	got := waypipe.ParseDesktopEntry(e.Content()).Exec
	if !slices.Equal(got, args) {
		t.Errorf("read back %q\nwant      %q\nline: %s", got, args, ExecLine(args))
	}
}

func TestWriteAndSweep(t *testing.T) {
	d := DirsIn(t.TempDir())
	e := Entry{ID: AppEntryID("work", "kate"), Name: "Kate", Exec: []string{"tether"}}
	if created, err := d.Write(e); err != nil || !created {
		t.Fatalf("first write: created %v, %v", created, err)
	}
	if created, err := d.Write(e); err != nil || created {
		t.Errorf("same again: created %v, %v", created, err)
	}
	e.Name = "Kate (Office)"
	if created, err := d.Write(e); err != nil || created {
		t.Errorf("changed: created %v, %v", created, err)
	}
	if b, _ := os.ReadFile(filepath.Join(d.Applications, "tether-work-kate.desktop")); !strings.Contains(string(b), "Name=Kate (Office)\n") {
		t.Errorf("not rewritten: %s", b)
	}
	if _, err := d.Write(Entry{ID: "org.kde.kate"}); err == nil {
		t.Error("wrote an entry that isn't tether's")
	}

	d.Write(Entry{ID: AppEntryID("old", "gone"), Exec: []string{"tether"}})
	d.Write(Entry{ID: AdhocEntryID("dev", "x"), Exec: []string{"tether"}})
	other := filepath.Join(d.Applications, "org.kde.kate.desktop")
	os.WriteFile(other, []byte("[Desktop Entry]\n"), 0o644)

	removed, err := d.Sweep(func(id string) bool { return id == "tether-work-kate" })
	slices.Sort(removed)
	if err != nil || !slices.Equal(removed, []string{"tether-adhoc-dev-x", "tether-old-gone"}) {
		t.Errorf("swept %q, %v", removed, err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("swept an entry that isn't tether's")
	}
	if err := d.Remove("tether-work-kate"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("tether-work-kate"); err != nil {
		t.Errorf("removing again: %v", err)
	}
}

// TestIconCache: an icon is kept with its stamp; a new stamp replaces it,
// in whichever format comes.
func TestIconCache(t *testing.T) {
	d := DirsIn(t.TempDir())
	if p, s := d.CachedIcon("laptop", "work/kate"); p != "" || s != "" {
		t.Errorf("empty cache: %q %q", p, s)
	}
	png := append([]byte("\x89PNG\r\n\x1a\n"), "data"...)
	p, err := d.StoreIcon("laptop", "work/kate", png, "100:/usr/share/icons/kate.png")
	if err != nil || filepath.Ext(p) != ".png" {
		t.Fatalf("stored %q, %v", p, err)
	}
	if got, s := d.CachedIcon("laptop", "work/kate"); got != p || s != "100:/usr/share/icons/kate.png" {
		t.Errorf("cached %q %q", got, s)
	}

	svg, err := d.StoreIcon("laptop", "work/kate", []byte(`<?xml version="1.0"?><svg/>`), "200:/nix/store/new/kate.svg")
	if err != nil || filepath.Ext(svg) != ".svg" {
		t.Fatalf("stored %q, %v", svg, err)
	}
	if got, s := d.CachedIcon("laptop", "work/kate"); got != svg || s != "200:/nix/store/new/kate.svg" {
		t.Errorf("after the update: %q %q", got, s)
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("the old PNG is still there")
	}
	if _, err := d.StoreIcon("laptop", "x", []byte("GIF89a"), "1"); err == nil {
		t.Error("stored a GIF")
	}
}

func TestThemeHas(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"hicolor/48x48/apps/org.kde.kate.png", "breeze/apps/48/accessories-calculator.svg"} {
		p := filepath.Join(dir, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, nil, 0o644)
	}
	dirs := []string{filepath.Join(t.TempDir(), "none"), dir}
	for name, want := range map[string]bool{"org.kde.kate": true, "accessories-calculator": true, "org.kde.kcalc": false, "*": false, "": false} {
		if got := ThemeHas(dirs, name); got != want {
			t.Errorf("ThemeHas(%q) = %v", name, got)
		}
	}
}

// TestAliases: each other app_id gets a hidden entry of its own; aliases
// that go away are removed, and so are all of them with the entry.
func TestAliases(t *testing.T) {
	d := DirsIn(t.TempDir())
	e := Entry{ID: AppEntryID("work", "gedit"), Name: "Text Editor (Office)", Exec: []string{"tether"},
		StartupWMClass: "org.gnome.gedit", Aliases: []string{"gedit", "gedit-x"}}
	if created, err := d.Write(e); err != nil || !created {
		t.Fatalf("write: %v, %v", created, err)
	}
	read := func(id string) string {
		b, _ := os.ReadFile(filepath.Join(d.Applications, id+".desktop"))
		return string(b)
	}
	if c := read("tether-work-gedit--gedit"); !strings.Contains(c, "StartupWMClass=gedit\n") || !strings.Contains(c, "NoDisplay=true\n") || !strings.Contains(c, "Name=Text Editor (Office)\n") {
		t.Errorf("alias:\n%s", c)
	}
	if BaseID("tether-work-gedit--gedit") != "tether-work-gedit" || BaseID("tether-work-gedit") != "tether-work-gedit" {
		t.Error("BaseID")
	}

	e.Aliases = []string{"gedit"}
	if _, err := d.Write(e); err != nil {
		t.Fatal(err)
	}
	if read("tether-work-gedit--gedit-x") != "" || read("tether-work-gedit--gedit") == "" {
		t.Error("aliases not updated")
	}
	if err := d.Remove(e.ID); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(filepath.Join(d.Applications, "*")); len(m) != 0 {
		t.Errorf("left after Remove: %q", m)
	}
}

// TestRead: what Write wrote reads back, aliases included.
func TestRead(t *testing.T) {
	d := DirsIn(t.TempDir())
	if _, ok := d.Read("tether-work-kate"); ok {
		t.Error("read an entry that isn't there")
	}
	e := Entry{ID: AppEntryID("work", "gedit"), Name: "Text Editor (Office)", Exec: []string{"tether"},
		Icon: "/icons/gedit.svg", StartupWMClass: "org.gnome.gedit", Aliases: []string{"gedit", "gedit-x"}, NoDisplay: true}
	if _, err := d.Write(e); err != nil {
		t.Fatal(err)
	}
	got, ok := d.Read(e.ID)
	if !ok || got.Name != e.Name || got.Icon != e.Icon || got.StartupWMClass != e.StartupWMClass ||
		!got.NoDisplay || !slices.Equal(slices.Sorted(slices.Values(got.Aliases)), e.Aliases) {
		t.Errorf("read back %+v", got)
	}
}
