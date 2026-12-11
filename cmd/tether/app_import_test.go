package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/config"
)

func TestAppNameFor(t *testing.T) {
	for id, want := range map[string]string{
		"org.kde.kate":                "kate",
		"org.gnome.Meld":              "meld",
		"com.visualstudio.code":       "code",
		"jetbrains-datagrip-a1b2c3":   "datagrip",
		"jetbrains-idea-ce-0f3e9a1b":  "idea-ce",
		"jetbrains-webstorm":          "webstorm",
		"firefox":                     "firefox",
		"Google_Chrome":               "google-chrome",
		"org.example.Two_Words-x":     "two-words-x",
		"___":                         "app",
		"jetbrains-pycharm-1-2c":      "pycharm",
		"gnome-system-monitor-kde":    "gnome-system-monitor-kde",
		"org.freedesktop.Piper.extra": "extra",
	} {
		if got := appNameFor(id); got != want {
			t.Errorf("appNameFor(%q) = %q, want %q", id, got, want)
		}
	}
}

// TestAppSnippet: the config printed for each kind of app is valid, and
// says what was found.
func TestAppSnippet(t *testing.T) {
	const hosts = "[hosts.office]\nssh = \"laptop\"\n"
	cases := []struct {
		name    string
		e       api.AppEntry
		newHost string
		check   func(a config.App) bool
		has     []string
	}{
		{"command", api.AppEntry{ID: "org.kde.kate", Name: `Kate "the editor"`, Command: []string{"kate", "-b", `C:\x`},
			AppID: "org.kde.kate", AppIDAlts: []string{"kate"}, AppIDFrom: "desktop"}, "office",
			func(a config.App) bool {
				return slices.Equal(a.Command, []string{"kate", "-b", `C:\x`}) && a.Label == `Kate "the editor"` && a.AppID == ""
			},
			[]string{"[profiles.office]\nhost = \"office\"\n", "# windows: app_id org.kde.kate (or kate)"}},
		{"flatpak", api.AppEntry{ID: "org.gnome.Meld", Name: "Meld", Flatpak: "org.gnome.Meld", AppID: "org.gnome.Meld", AppIDFrom: "flatpak"}, "",
			func(a config.App) bool { return a.Flatpak == "org.gnome.Meld" }, nil},
		{"toolbox", api.AppEntry{ID: "jetbrains-datagrip-a1", Name: "DataGrip", DesktopEntry: "jetbrains-datagrip-a1", JetBrains: true,
			AppID: "jetbrains-datagrip", AppIDFrom: "desktop"}, "",
			func(a config.App) bool { return a.DesktopEntry == "jetbrains-datagrip-a1" },
			[]string{"WLToolkit"}},
		{"guess", api.AppEntry{ID: "tool", Command: []string{"tool"}, AppID: "tool", AppIDFrom: "binary"}, "",
			func(a config.App) bool { return a.Label == "" }, []string{`guessed "tool"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := appSnippet("office", c.newHost, "x", c.e)
			cfgText := hosts + "\n" + s
			if c.newHost == "" {
				cfgText = hosts + "[profiles.office]\nhost = \"office\"\n\n" + s
			}
			cfg, err := config.Parse([]byte(cfgText))
			if err != nil {
				t.Fatalf("%v\n%s", err, s)
			}
			apps := cfg.Profiles["office"].Apps
			if len(apps) != 1 || apps[0].Name != "x" || !c.check(apps[0]) {
				t.Errorf("parsed %+v from\n%s", apps, s)
			}
			for _, h := range c.has {
				if !strings.Contains(s, h) {
					t.Errorf("snippet lacks %q:\n%s", h, s)
				}
			}
		})
	}
	// A profile name that isn't a bare key.
	if s := appSnippet("my.office", "", "x", api.AppEntry{Command: []string{"x"}}); !strings.HasPrefix(s, `[[profiles."my.office".apps]]`) {
		t.Errorf("quoted key:\n%s", s)
	}
}

func TestImportProfile(t *testing.T) {
	cfg, err := config.Parse([]byte(`
[hosts.office]
[hosts.lab]
[hosts.box]
[profiles.work]
host = "office"
[profiles.lab1]
host = "lab"
[profiles.lab2]
host = "lab"
[profiles.box]
host = "office"
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		host, asked, want string
		isNew             bool
		err               string
	}{
		{"lab", "lab2", "lab2", false, ""},
		{"lab", "", "", false, "profiles lab1, lab2 are on lab"},
		{"lab", "work", "", false, "profile work is on office"},
		{"lab", "fresh", "fresh", true, ""},
		{"box", "", "", false, "profile box is on another host"},
	} {
		got, isNew, err := importProfile(cfg, c.host, c.asked)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s %q: err %v, want %q", c.host, c.asked, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want || isNew != c.isNew {
			t.Errorf("%s %q: %q %v %v", c.host, c.asked, got, isNew, err)
		}
	}
	cfg.Profiles["box"] = config.Profile{Host: "box"}
	if got, isNew, err := importProfile(cfg, "box", ""); got != "box" || isNew || err != nil {
		t.Errorf("only profile on box: %q %v %v", got, isNew, err)
	}
	delete(cfg.Profiles, "box")
	if got, isNew, err := importProfile(cfg, "box", ""); got != "box" || !isNew || err != nil {
		t.Errorf("no profile on box: %q %v %v", got, isNew, err)
	}
}

// TestAppendConfig: the app goes at the end, the rest stays as it was
// (comments too), and a config it would break is left alone.
func TestAppendConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	orig := "# mine\n[hosts.office]\n\n[profiles.work]\nhost = \"office\" # trailing"
	os.WriteFile(path, []byte(orig), 0o640)
	snippet := appSnippet("work", "", "kate", api.AppEntry{Command: []string{"kate"}})
	if err := appendConfig(path, snippet); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != orig+"\n\n"+snippet {
		t.Errorf("config:\n%s", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", fi.Mode())
	}
	// The same name again: invalid, so unchanged.
	if err := appendConfig(path, snippet); err == nil || !strings.Contains(err.Error(), "unchanged") {
		t.Errorf("duplicate: %v", err)
	}
	if b2, _ := os.ReadFile(path); string(b2) != string(b) {
		t.Error("config changed by a failed append")
	}

	// Through a symlink, its target is written; a missing file is created.
	real := filepath.Join(dir, "real.toml")
	os.Rename(path, real)
	os.Symlink(real, path)
	if err := appendConfig(path, appSnippet("work", "", "meld", api.AppEntry{Flatpak: "org.gnome.Meld"})); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(path); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced")
	}
	if b, _ := os.ReadFile(real); !strings.Contains(string(b), `flatpak = "org.gnome.Meld"`) {
		t.Errorf("target:\n%s", b)
	}
	fresh := filepath.Join(dir, "sub", "new.toml")
	if err := appendConfig(fresh, "[hosts.office]\n\n"+appSnippet("office", "office", "kate", api.AppEntry{Command: []string{"kate"}})); err != nil {
		t.Fatal(err)
	}
}
