package waypipe

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// entriesFixture is a remote with .desktop files in its data home and one
// data dir.
func entriesFixture(t *testing.T) (home, sys string) {
	t.Helper()
	root := t.TempDir()
	home, sys = filepath.Join(root, "home"), filepath.Join(root, "sys")
	write := func(dir, name, content string) {
		p := filepath.Join(dir, "applications", name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(sys, "org.kde.kate.desktop", "[Desktop Entry]\nType=Application\nName=Kate\nExec=kate -b %U\nIcon=kate\nStartupWMClass=kate\n"+
		"Name[de]=Kate DE\n\n[Desktop Action newWindow]\nName=New Window\nExec=kate -n\n")
	write(sys, "org.gnome.Meld.desktop", desktopFixtures[1].content)
	write(sys, "gone.desktop", "[Desktop Entry]\nType=Application\nName=Gone\nExec=gone\n")
	write(sys, "hidden.desktop", "[Desktop Entry]\nType=Application\nName=Hidden\nExec=hidden\nNoDisplay=true\n")
	write(sys, "org.kde.kwrite.desktop", "[Desktop Entry]\nType=Application\nName=KWrite\nExec=kwrite %U\n")
	write(sys, "vim.desktop", "[Desktop Entry]\nType=Application\nName=Vim\nExec=vim %F\nTerminal=true\n")
	write(sys, "link.desktop", "[Desktop Entry]\nType=Link\nName=A link\nURL=https://example.org\n")
	write(sys, "nix-app.desktop", "[Desktop Entry]\nType=Application\nName=Nix App\nExec=/nix/store/abc-nix-app-1.0/bin/nix-app --flag %u\n")
	write(sys, "kde4/old.desktop", "[Desktop Entry]\nType=Application\nName=Old\nExec=old\n")
	// The data home's copy wins; a Hidden one deletes the entry.
	write(home, "org.kde.kate.desktop", "[Desktop Entry]\nType=Application\nName=My Kate\nExec=kate\n")
	write(home, "gone.desktop", "[Desktop Entry]\nType=Application\nName=Gone\nHidden=true\n")
	write(home, "jetbrains-datagrip-a1b2c3.desktop", desktopFixtures[0].content)
	return home, sys
}

// runEntries runs the listing script locally, with awk (prog and its
// arguments) as its awk.
func runEntries(t *testing.T, awk []string, home, sys, only string) string {
	t.Helper()
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nexec"
	for _, a := range awk {
		wrapper += " '" + a + "'"
	}
	wrapper += " \"$@\"\n"
	os.WriteFile(filepath.Join(bin, "awk"), []byte(wrapper), 0o755)
	cmd := exec.Command("sh", "-c", entriesScript, "tether-entries", only)
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir(),
		"XDG_DATA_HOME=" + home, "XDG_DATA_DIRS=" + sys}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestEntries: the remote's entries as the launch script would find them,
// first by precedence, and how an app would run each.
func TestEntries(t *testing.T) {
	home, sys := entriesFixture(t)
	for name, awk := range awks(t) {
		t.Run(name, func(t *testing.T) {
			entries := ParseEntries(runEntries(t, awk, home, sys, ""))
			byID := map[string]RemoteEntry{}
			var ids []string
			for _, e := range entries {
				ids = append(ids, e.ID)
				byID[e.ID] = e
			}
			// kde4/old.desktop is kde4-old by the spec, which the launch
			// script doesn't look for: not listed.
			want := []string{"gone", "jetbrains-datagrip-a1b2c3", "org.kde.kate", "hidden", "link", "nix-app", "org.gnome.Meld", "org.kde.kwrite", "vim"}
			if !slices.Equal(ids, want) {
				t.Fatalf("ids = %q, want %q", ids, want)
			}
			var listed []string
			for _, e := range entries {
				if e.Listed() {
					listed = append(listed, e.ID)
				}
			}
			if want := []string{"jetbrains-datagrip-a1b2c3", "org.kde.kate", "nix-app", "org.gnome.Meld", "org.kde.kwrite"}; !slices.Equal(listed, want) {
				t.Errorf("listed = %q, want %q", listed, want)
			}
			if !byID["hidden"].Launchable() || byID["gone"].Launchable() || byID["link"].Launchable() {
				t.Errorf("launchable: hidden %v, gone %v, link %v", byID["hidden"].Launchable(), byID["gone"].Launchable(), byID["link"].Launchable())
			}
			if e := byID["org.kde.kate"]; e.Name != "My Kate" || e.File != filepath.Join(home, "applications", "org.kde.kate.desktop") {
				t.Errorf("kate: %+v", e)
			}

			for _, c := range []struct {
				id     string
				kind   Kind
				target string
				argv   []string
			}{
				{"org.kde.kate", KindCommand, "", []string{"kate", "-b"}},
				{"org.kde.kwrite", KindCommand, "", []string{"kwrite", "-b"}},
				{"org.gnome.Meld", KindFlatpak, "org.gnome.Meld", nil},
				{"jetbrains-datagrip-a1b2c3", KindDesktopEntry, "jetbrains-datagrip-a1b2c3", nil},
				{"nix-app", KindCommand, "", []string{"nix-app", "--flag"}},
				{"vim", KindCommand, "", []string{"vim"}},
			} {
				kind, target, argv := byID[c.id].Import()
				if kind != c.kind || target != c.target || !slices.Equal(argv, c.argv) {
					t.Errorf("%s: Import() = %s %q %q, want %s %q %q", c.id, kind, target, argv, c.kind, c.target, c.argv)
				}
			}
			if !byID["jetbrains-datagrip-a1b2c3"].JetBrains() || byID["org.kde.kate"].JetBrains() {
				t.Error("JetBrains() wrong")
			}

			// Only one entry; the data dir's kate is shadowed.
			only := ParseEntries(runEntries(t, awk, home, sys, "org.kde.kate"))
			if len(only) != 1 || only[0].Name != "My Kate" {
				t.Errorf("only org.kde.kate: %+v", only)
			}
		})
	}
}

// TestFlatpakID: a Flatpak found by its `flatpak run` command, without
// X-Flatpak.
func TestFlatpakID(t *testing.T) {
	e := RemoteEntry{DesktopEntry: DesktopEntry{Exec: []string{"flatpak", "run", "--branch=stable", "com.example.App", "--x"}}}
	if got := e.FlatpakID(); got != "com.example.App" {
		t.Errorf("FlatpakID() = %q", got)
	}
	e.Exec = []string{"flatpak-spawn", "run", "x"}
	if got := e.FlatpakID(); got != "" {
		t.Errorf("FlatpakID() of a non-Flatpak = %q", got)
	}
}
