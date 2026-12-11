package waypipe

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// desktopFixtures are .desktop files as Toolbox and Flatpak write them, and
// some quoting the spec allows.
var desktopFixtures = []struct {
	name, content string
	want          DesktopEntry
}{
	{
		"toolbox datagrip",
		`[Desktop Entry]
Version=1.0
Type=Application
Name=DataGrip 2026.3
Icon=/home/me/.local/share/JetBrains/Toolbox/apps/datagrip/bin/datagrip.svg
Exec="/home/me/.local/share/JetBrains/Toolbox/apps/datagrip/bin/datagrip.sh" %u
MimeType=application/x-sql;
Comment=A cross-platform IDE for databases
Categories=Development;IDE;
Terminal=false
StartupWMClass=jetbrains-datagrip
StartupNotify=true
`,
		DesktopEntry{
			Name:           "DataGrip 2026.3",
			Exec:           []string{"/home/me/.local/share/JetBrains/Toolbox/apps/datagrip/bin/datagrip.sh"},
			Icon:           "/home/me/.local/share/JetBrains/Toolbox/apps/datagrip/bin/datagrip.svg",
			StartupWMClass: "jetbrains-datagrip",
		},
	},
	{
		"flatpak export",
		`[Desktop Entry]
Name=Meld
Exec=/usr/bin/flatpak run --branch=stable --arch=x86_64 --command=meld --file-forwarding org.gnome.Meld @@ %F @@
Icon=org.gnome.Meld
Type=Application
X-Flatpak=org.gnome.Meld

[Desktop Action new-window]
Exec=/usr/bin/flatpak run --branch=stable --arch=x86_64 --command=meld org.gnome.Meld --newtab
`,
		DesktopEntry{
			Name: "Meld",
			Exec: []string{"/usr/bin/flatpak", "run", "--branch=stable", "--arch=x86_64", "--command=meld",
				"--file-forwarding", "org.gnome.Meld", "@@", "@@"},
			Icon: "org.gnome.Meld",
		},
	},
	{
		"quoting",
		"# comment\n[Desktop Entry]\r\nName = Odd\\sApp\nExec=\"/opt/my app/run\" --url=%u \"a \\\\\"quoted\\\\\" \\\\$word\" 100%% \"\" %i\nExec=ignored second\n",
		DesktopEntry{
			Name: "Odd App",
			Exec: []string{"/opt/my app/run", "--url=", `a "quoted" $word`, "100%", ""},
		},
	},
}

func TestParseDesktopEntry(t *testing.T) {
	for _, f := range desktopFixtures {
		t.Run(f.name, func(t *testing.T) {
			got := ParseDesktopEntry(f.content)
			if got.Name != f.want.Name || got.Icon != f.want.Icon || got.StartupWMClass != f.want.StartupWMClass ||
				!slices.Equal(got.Exec, f.want.Exec) {
				t.Errorf("got  %+v\nwant %+v", got, f.want)
			}
		})
	}
}

// awks are the awk implementations a remote may have.
func awks(t *testing.T) map[string][]string {
	found := map[string][]string{}
	for _, name := range []string{"gawk", "mawk", "nawk"} {
		if p, err := exec.LookPath(name); err == nil {
			found[name] = []string{p}
		}
	}
	// Some busybox builds (Nix's sandbox shell) have no awk applet.
	candidates, _ := filepath.Glob("/nix/store/*-busybox-*/bin/busybox")
	if p, err := exec.LookPath("busybox"); err == nil {
		candidates = append([]string{p}, candidates...)
	}
	for _, b := range candidates {
		if exec.Command(b, "awk", "BEGIN { exit 0 }").Run() == nil {
			found["busybox"] = []string{b, "awk"}
			break
		}
	}
	if len(found) == 0 {
		t.Skip("no awk")
	}
	return found
}

// TestDesktopAwkMatchesGo checks that desktop.awk, which the launch script
// runs on the remote, reads each fixture as ParseDesktopEntry does.
func TestDesktopAwkMatchesGo(t *testing.T) {
	prog := filepath.Join(t.TempDir(), "desktop.awk")
	os.WriteFile(prog, []byte(desktopAwk), 0o644)
	for name, awk := range awks(t) {
		for _, f := range desktopFixtures {
			t.Run(name+"/"+f.name, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "x.desktop")
				os.WriteFile(file, []byte(f.content), 0o644)
				out, err := exec.Command(awk[0], append(awk[1:], "-f", prog, file)...).Output()
				if err != nil {
					t.Fatal(err)
				}
				var words, wmclass, icon string
				for line := range strings.Lines(string(out)) {
					line = strings.TrimSuffix(line, "\n")
					if v, ok := strings.CutPrefix(line, "exec "); ok {
						words = v
					} else if v, ok := strings.CutPrefix(line, "wmclass "); ok {
						wmclass = v
					} else if v, ok := strings.CutPrefix(line, "icon "); ok {
						icon = v
					}
				}
				// The words are quoted for sh: let sh split them.
				argv, err := exec.Command("sh", "-c", `eval "set -- $1"; printf '%s\0' "$@"`, "x", words).Output()
				if err != nil {
					t.Fatal(err)
				}
				var exec []string
				if len(argv) > 0 {
					exec = strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00")
				}
				if !slices.Equal(exec, f.want.Exec) || wmclass != f.want.StartupWMClass || icon != f.want.Icon {
					t.Errorf("awk read exec %q wmclass %q icon %q; want %q %q %q",
						exec, wmclass, icon, f.want.Exec, f.want.StartupWMClass, f.want.Icon)
				}
			})
		}
	}
}
