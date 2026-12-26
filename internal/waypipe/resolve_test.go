package waypipe

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// put writes a file under the fake remote's directory, making its parents.
func (e *env) put(rel, content string) string {
	e.t.Helper()
	p := filepath.Join(e.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// resolve runs the script in resolve mode and returns what it reported.
func (e *env) resolve(a App) Output {
	e.t.Helper()
	a.Resolve = true
	s := e.start(a)
	if code := s.wait(e.t); code != 0 {
		e.t.Fatalf("resolve exited %d", code)
	}
	return s.out
}

func decoded(t *testing.T, b64 string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestResolveCommandApp: a command app takes its app_id and icon from the
// .desktop file that runs it, preferring one shown in menus; the icon is
// the theme's SVG, or else its largest PNG.
func TestResolveCommandApp(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		e.put("sysdata/applications/aaa-helper.desktop", "[Desktop Entry]\nExec=fake-app --helper\nNoDisplay=true\nIcon=wrong\n")
		e.put("sysdata/applications/org.example.Fake.desktop", "[Desktop Entry]\nName=Fake\nExec=/usr/bin/fake-app %U\nIcon=org.example.Fake\n")
		e.put("sysdata/applications/other.desktop", "[Desktop Entry]\nExec=other-app\nIcon=other\n")
		e.put("sysdata/icons/hicolor/48x48/apps/org.example.Fake.png", "png48")
		big := e.put("sysdata/icons/hicolor/256x256/apps/org.example.Fake.png", "png256")
		e.put("sysdata/icons/hicolor/32x32/apps/org.example.Fake.png", "png32")

		o := e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if o.AppID != "org.example.Fake" || o.AppIDFrom != "desktop" || o.Key != "org.example.Fake" || o.IconName != "org.example.Fake" {
			t.Errorf("resolved %+v", o)
		}
		if o.IconPath != big || decoded(t, o.IconB64) != "png256" || o.IconStamp == "" {
			t.Errorf("icon %q %q stamp %q; want the 256px PNG", o.IconPath, o.IconB64, o.IconStamp)
		}

		// An SVG wins. A reverse-DNS desktop file ID is the app_id, as for
		// Wayland apps, whatever StartupWMClass (their X11 class) says.
		svg := e.put("data/icons/hicolor/scalable/apps/org.example.Fake.svg", "<svg/>")
		e.put("data/applications/org.example.Fake.desktop", "[Desktop Entry]\nExec=fake-app\nIcon=org.example.Fake\nStartupWMClass=fake\n")
		o = e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if o.AppID != "org.example.Fake" || o.IconPath != svg || decoded(t, o.IconB64) != "<svg/>" {
			t.Errorf("resolved %+v", o)
		}

		// Otherwise StartupWMClass is the app_id.
		os.Remove(filepath.Join(e.dir, "data/applications/org.example.Fake.desktop"))
		os.Remove(filepath.Join(e.dir, "sysdata/applications/org.example.Fake.desktop"))
		e.put("data/applications/fakeapp.desktop", "[Desktop Entry]\nExec=fake-app\nIcon=org.example.Fake\nStartupWMClass=fake-wm\n")
		o = e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if o.AppID != "fake-wm" || o.IconPath != svg {
			t.Errorf("resolved %+v", o)
		}

		// Tether has this icon already: only the stamp comes back.
		stamp := o.IconStamp
		o = e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}, KnownIconStamp: stamp})
		if o.IconStamp != stamp || o.IconB64 != "" {
			t.Errorf("with the known stamp: %+v", o)
		}

		// app_id in the config is used as it is.
		o = e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}, Key: "org.example.Mine"})
		if o.AppID != "org.example.Mine" || o.AppIDFrom != "config" {
			t.Errorf("with app_id set: %+v", o)
		}
	})
}

// TestResolveBinaryName: without a .desktop file, the app_id is a guess.
func TestResolveBinaryName(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		o := e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if o.AppID != "fake-app" || o.AppIDFrom != "binary" || o.IconPath != "" || o.IconB64 != "" {
			t.Errorf("resolved %+v", o)
		}
	})
}

// TestResolveDesktopEntryApp: Toolbox-style entries point at an icon file.
func TestResolveDesktopEntryApp(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		icon := e.put("home/.local/share/JetBrains/Toolbox/apps/datagrip/bin/datagrip.svg", "<svg>dg</svg>")
		e.put("data/applications/jetbrains-datagrip-a1b2.desktop",
			"[Desktop Entry]\nExec=fake-app %u\nIcon="+icon+"\nStartupWMClass=jetbrains-datagrip\n")
		o := e.resolve(App{Kind: KindDesktopEntry, Target: "jetbrains-datagrip-a1b2"})
		if o.AppID != "jetbrains-datagrip" || o.AppIDFrom != "desktop" || o.IconPath != icon || decoded(t, o.IconB64) != "<svg>dg</svg>" {
			t.Errorf("resolved %+v", o)
		}
	})
}

// TestResolveToolboxEntryReplaced: Toolbox gave the IDE's entry a new
// install ID; the one entry for the same product is used, and with two it
// says which.
func TestResolveToolboxEntryReplaced(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		old := "jetbrains-datagrip-1870d65a-b1bd-4b27-87e8-fa86b9e24c81"
		e.put("data/applications/jetbrains-datagrip-5f0c2e1b-aaaa-4c3d-9e8f-0123456789ab.desktop",
			"[Desktop Entry]\nExec=fake-app %u\nStartupWMClass=jetbrains-datagrip\n")
		// Other products, and an entry that isn't Toolbox's, don't count.
		e.put("data/applications/jetbrains-datagrip-eap.desktop", "[Desktop Entry]\nExec=fake-app\n")
		e.put("data/applications/jetbrains-clion-1a2b.desktop", "[Desktop Entry]\nExec=fake-app\n")
		o := e.resolve(App{Kind: KindDesktopEntry, Target: old})
		if o.AppID != "jetbrains-datagrip" {
			t.Errorf("resolved %+v", o)
		}

		e.put("sysdata/applications/jetbrains-datagrip-9a9a.desktop", "[Desktop Entry]\nExec=fake-app\n")
		if code := e.start(App{Kind: KindDesktopEntry, Target: old, Resolve: true}).wait(t); code != ExitNotFound {
			t.Errorf("two candidates: exit = %d, want %d", code, ExitNotFound)
		}
		if code := e.start(App{Kind: KindDesktopEntry, Target: "jetbrains-rider-1a2b", Resolve: true}).wait(t); code != ExitNotFound {
			t.Errorf("no candidate: exit = %d, want %d", code, ExitNotFound)
		}
	})
}

// TestResolveFlatpak: a Flatpak's app_id is its ID, and its icon is in the
// Flatpak exports.
func TestResolveFlatpak(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		e.put("home/.local/share/flatpak/exports/share/applications/org.example.App.desktop",
			"[Desktop Entry]\nExec=flatpak run org.example.App\nIcon=org.example.App\n")
		png := e.put("home/.local/share/flatpak/exports/share/icons/hicolor/128x128/apps/org.example.App.png", "fp")
		o := e.resolve(App{Kind: KindFlatpak, Target: "org.example.App"})
		if o.AppID != "org.example.App" || o.AppIDFrom != "flatpak" || o.IconPath != png || decoded(t, o.IconB64) != "fp" {
			t.Errorf("resolved %+v", o)
		}
	})
}

// TestResolveLaunchKey: the launch finds the same key as resolve, so the
// registry and move check agree with the window's app_id.
func TestResolveLaunchKey(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		e.put("sysdata/applications/org.example.Fake.desktop", "[Desktop Entry]\nExec=fake-app\n")
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if l := s.waitFor(t, "key="); !strings.HasSuffix(l, "=org.example.Fake") {
			t.Errorf("launch key line = %q", l)
		}
	})
}

// TestResolveBreezeIcon: breeze lays icons out by category, then size.
func TestResolveBreezeIcon(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		e.put("sysdata/applications/org.example.Fake.desktop", "[Desktop Entry]\nExec=fake-app\nIcon=accessories-calculator\n")
		svg := e.put("sysdata/icons/breeze/apps/48/accessories-calculator.svg", "<svg>calc</svg>")
		o := e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if o.IconName != "accessories-calculator" || o.IconPath != svg {
			t.Errorf("resolved %+v", o)
		}
	})
}

// TestResolveAppIDAlts: the other app_ids a window may have are reported:
// the desktop file ID, StartupWMClass and the program's name.
func TestResolveAppIDAlts(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		e.put("sysdata/applications/org.example.Fake.desktop", "[Desktop Entry]\nExec=fake-app\nStartupWMClass=fake\n")
		o := e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if o.AppID != "org.example.Fake" || strings.Join(o.AppIDAlts, " ") != "fake fake-app" {
			t.Errorf("resolved %q, alts %q", o.AppID, o.AppIDAlts)
		}
		if o := e.resolve(App{Kind: KindCommand, Argv: []string{"fake-app"}, Key: "org.example.Mine"}); len(o.AppIDAlts) != 0 {
			t.Errorf("app_id set in the config, but alts %q", o.AppIDAlts)
		}
	})
}
