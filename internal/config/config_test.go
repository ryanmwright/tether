package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseFull(t *testing.T) {
	c, err := Parse([]byte(`
[defaults]
reconnect_backoff = "2s..30s"

[hosts.devbox]
ssh = "devbox.lan"
autoconnect = true

[hosts."192.168.122.10"]
display_name = "Build VM"

[hosts.bastion]

[profiles.work]
host = "devbox"
gpg = true
forwards = ["L:5432:db.internal:5432", "D:1080"]

authorized_keys = [
  { key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl me@c" },
  { host = "c", from = "10.0.0.7", restrict = true },
]

[[profiles.work.mounts]]
direction = "remote-to-local"
remote = "~/src"
local = "~/mnt/src"

[[profiles.work.apps]]
name = "kate"
command = ["kate", "--new"]
label = "Kate"
app_id = "org.kde.kate"
dbus = "session"
env = { KATE_FOO = "1" }
waypipe_args = ["--video=hw"]
restart = "on-failure"
move = "auto"
quit = ["qdbus", "org.kde.kate", "/MainApplication", "quit"]
quit_timeout = "30s"

[[profiles.work.apps]]
name = "meld"
flatpak = "org.gnome.Meld"
portal = "none"
desktop = false
autostart = true

[[profiles.work.apps]]
name = "datagrip"
desktop_entry = "jetbrains-datagrip-a1b2c3"
args = ["~/proj"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Defaults.ReconnectBackoff; got.Min != 2*time.Second || got.Max != 30*time.Second {
		t.Errorf("backoff = %+v", got)
	}
	if h := c.Hosts["devbox"]; h.SSH != "devbox.lan" || !h.Autoconnect {
		t.Errorf("devbox = %+v", h)
	}
	if h := c.Hosts["192.168.122.10"]; h.DisplayName != "Build VM" || h.SSH != "192.168.122.10" {
		t.Errorf("VM = %+v", h)
	}
	if h := c.Hosts["bastion"]; h.SSH != "bastion" {
		t.Errorf("ssh should default to the host name, got %q", h.SSH)
	}
	p := c.Profiles["work"]
	if !p.GPG || len(p.Forwards) != 2 || len(p.Mounts) != 1 || p.Mounts[0].Direction != RemoteToLocal {
		t.Errorf("work = %+v", p)
	}
	if ak := p.AuthorizedKeys; len(ak) != 2 || !strings.HasPrefix(ak[0].ID(), "key:SHA256:") || ak[1].ID() != "host:c from=10.0.0.7 restrict" {
		t.Errorf("authorized keys = %+v", ak)
	}
	if len(p.Apps) != 3 {
		t.Fatalf("apps = %+v", p.Apps)
	}
	kate, meld, dg := p.Apps[0], p.Apps[1], p.Apps[2]
	if kate.ID("work") != "work/kate" || kate.DisplayLabel() != "Kate" || kate.DBusMode() != DBusSession ||
		kate.RestartPolicy() != RestartOnFailure || kate.MoveMode() != MoveAuto || kate.QuitTimeoutOrDefault() != 30*time.Second ||
		kate.Env["KATE_FOO"] != "1" || len(kate.Quit) != 4 || !kate.ShowInLauncher() {
		t.Errorf("kate = %+v", kate)
	}
	if meld.Flatpak != "org.gnome.Meld" || meld.PortalMode() != PortalNone || meld.ShowInLauncher() || !meld.Autostart {
		t.Errorf("meld = %+v", meld)
	}
	if dg.DisplayLabel() != "datagrip" || dg.DBusMode() != DBusIsolated || dg.PortalMode() != PortalAuto ||
		dg.RestartPolicy() != RestartNever || dg.QuitTimeoutOrDefault() != DefaultQuitTimeout || dg.Args[0] != "~/proj" {
		t.Errorf("datagrip = %+v", dg)
	}
}

func TestParseAppDefaults(t *testing.T) {
	c, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Defaults; d.Waypipe != "" || !slices.Equal(d.WaypipeArgs, DefaultWaypipeArgs) || !d.DesktopEntries {
		t.Errorf("defaults = %+v", d)
	}
	c, err = Parse([]byte("[defaults]\nwaypipe = \"/opt/waypipe\"\nwaypipe_args = []\ndesktop_entries = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Defaults; d.Waypipe != "/opt/waypipe" || len(d.WaypipeArgs) != 0 || d.DesktopEntries {
		t.Errorf("defaults = %+v", d)
	}
	if !slices.Equal(DefaultWaypipeArgs, []string{"--compress=lz4"}) {
		t.Errorf("parsing changed DefaultWaypipeArgs to %q", DefaultWaypipeArgs)
	}
}

func TestParseDefaults(t *testing.T) {
	c, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if b := c.Defaults.ReconnectBackoff; b.Min != time.Second || b.Max != time.Minute {
		t.Errorf("default backoff = %+v", b)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name, input string
		want        []string
	}{
		{"unknown key", "[hosts.a]\nsssh = \"x\"", []string{"unknown keys: hosts.a.sssh"}},
		{"bad backoff", `[defaults]` + "\n" + `reconnect_backoff = "60s..1s"`, []string{"invalid backoff"}},
		{"option injection", "[hosts.a]\nssh = \"-oProxyCommand=evil\"", []string{"hosts.a.ssh: invalid destination"}},
		{"whitespace in ssh", "[hosts.a]\nssh = \"a b\"", []string{"hosts.a.ssh: invalid destination"}},
		{"bad name", "[hosts.\"a b\"]", []string{`hosts.a b: name must match`}},
		{"line break in display name", "[hosts.a]\ndisplay_name = \"a\\nb\"", []string{"hosts.a.display_name: no control characters"}},
		{
			"collects all profile errors",
			"[profiles.p]\nforwards = [\"\"]\n[[profiles.p.mounts]]\ndirection = \"sideways\"",
			[]string{"profiles.p.host: required", "forwards[0]: invalid forward", "mounts[0]: remote and local are required"},
		},
		{"unknown host", "[profiles.p]\nhost = \"nope\"", []string{`unknown host "nope"`}},
		{"bad mount", "[hosts.h]\n[profiles.p]\nhost = \"h\"\n[[profiles.p.mounts]]\ndirection = \"sideways\"\nremote = \"x\"\nlocal = \"rel/path\"\n", []string{"mounts[0]: direction must be"}},
		{"bad usb", "[hosts.h]\n[profiles.p]\nhost = \"h\"\nusb = [\"1-1\", \"yubikey\"]\n", []string{`profiles.p.usb[1]: invalid USB device "yubikey"`}},
		{"authorized key with two sources", "[hosts.h]\n[profiles.p]\nhost = \"h\"\nauthorized_keys = [{ file = \"~/c.pub\", host = \"c\" }]\n", []string{"profiles.p.authorized_keys[0]: needs exactly one of key, file or host"}},
		{"authorized key not a key", "[hosts.h]\n[profiles.p]\nhost = \"h\"\nauthorized_keys = [{ key = \"ssh-ed25519 nope\" }]\n", []string{"profiles.p.authorized_keys[0]: not a public key"}},
		{"authorized key option injection", "[hosts.h]\n[profiles.p]\nhost = \"h\"\nauthorized_keys = [{ host = \"-oProxyCommand=evil\" }]\n", []string{"authorized_keys[0]: invalid ssh destination"}},
		{"authorized key bad from", "[hosts.h]\n[profiles.p]\nhost = \"h\"\nauthorized_keys = [{ host = \"c\", from = \"a\\\"b\" }]\n", []string{"authorized_keys[0]: invalid from pattern"}},
		{"authorized key path without host", "[hosts.h]\n[profiles.p]\nhost = \"h\"\nauthorized_keys = [{ file = \"~/c.pub\", path = \"x\" }]\n", []string{"authorized_keys[0]: path is only for host"}},
		{"app empty command", app(`name = "a"` + "\ncommand = []"), []string{"profiles.p.apps[0]: command: must not be empty"}},
		{"app no launch", app(`name = "a"`), []string{"apps[0]: needs exactly one of command, flatpak or desktop_entry"}},
		{"app two launches", app(`name = "a"` + "\ncommand = [\"kate\"]\nflatpak = \"org.kde.kate\""), []string{"apps[0]: needs exactly one of"}},
		{"app bad name", app(`name = "Kate"` + "\ncommand = [\"kate\"]"), []string{"apps[0]: name must match"}},
		{"app duplicate name", app(`name = "a"` + "\ncommand = [\"x\"]\n[[profiles.p.apps]]\nname = \"a\"\ncommand = [\"y\"]"), []string{`apps[1]: duplicate name "a"`}},
		{"app bad dbus", app(`name = "a"` + "\ncommand = [\"x\"]\ndbus = \"system\""), []string{`apps[0]: dbus: must be "isolated" or "session", not "system"`}},
		{"app bad portal", app(`name = "a"` + "\ncommand = [\"x\"]\nportal = \"kde\""), []string{"apps[0]: portal: must be"}},
		{"app bad restart", app(`name = "a"` + "\ncommand = [\"x\"]\nrestart = \"always\""), []string{"apps[0]: restart: must be"}},
		{"app bad flatpak", app(`name = "a"` + "\nflatpak = \"--filesystem=host\""), []string{"apps[0]: flatpak: invalid app ID"}},
		{"app desktop suffix", app(`name = "a"` + "\ndesktop_entry = \"kate.desktop\""), []string{`apps[0]: desktop_entry: leave out .desktop ("kate")`}},
		{"app desktop path", app(`name = "a"` + "\ndesktop_entry = \"../kate\""), []string{"apps[0]: desktop_entry: invalid ID"}},
		{"app bad env", app(`name = "a"` + "\ncommand = [\"x\"]\nenv = { \"A B\" = \"1\" }"), []string{`apps[0]: env: invalid variable name "A B"`}},
		{"app label line break", app(`name = "a"` + "\ncommand = [\"x\"]\nlabel = \"a\\nExec=evil\""), []string{"apps[0]: label: no control characters"}},
		{"app empty quit", app(`name = "a"` + "\ncommand = [\"x\"]\nquit = []"), []string{"apps[0]: quit: must not be empty"}},
		{"app bad quit timeout", app(`name = "a"` + "\ncommand = [\"x\"]\nquit_timeout = \"soon\""), []string{"invalid duration"}},
		{"app unknown key", app(`name = "a"` + "\ncommand = [\"x\"]\nbackend = \"xpra\""), []string{"unknown keys: profiles.p.apps.backend"}},
		{"app bad move", app(`name = "a"` + "\ncommand = [\"x\"]\nmove = \"maybe\""), []string{"apps[0]: move: must be"}},
		{"gpg on local host", "[hosts.h]\nlocal = true\n[profiles.p]\nhost = \"h\"\ngpg = true\n", []string{`host "h" is local`}},
		{"bad waypipe", "[defaults]\nwaypipe = \"-x\"", []string{"defaults.waypipe: invalid path"}},
		{"relative mount", "[hosts.h]\n[profiles.p]\nhost = \"h\"\n[[profiles.p.mounts]]\ndirection = \"remote-to-local\"\nremote = \"x\"\nlocal = \"rel/path\"\n", []string{"must be absolute or start with ~/"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			if err == nil {
				t.Fatal("expected error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

// app is a config with one app on profile p, whose fields are body.
func app(body string) string {
	return "[hosts.h]\n[profiles.p]\nhost = \"h\"\n[[profiles.p.apps]]\n" + body + "\n"
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()

	c, err := Load(filepath.Join(dir, "missing.toml"))
	if err != nil || len(c.Hosts) != 0 {
		t.Fatalf("missing file: %v, %+v", err, c)
	}

	bad := filepath.Join(dir, "bad.toml")
	os.WriteFile(bad, []byte("[profiles.p]\n"), 0o600)
	if _, err := Load(bad); err == nil || !strings.HasPrefix(err.Error(), bad+":") {
		t.Errorf("error should be prefixed with the path, got %v", err)
	}
}

func TestKubeConfig(t *testing.T) {
	c, err := Parse([]byte(`
[hosts.jump.kube]
kubeconfig = "~/.kube/prod"
image = "registry.internal/sftp:1"
run_as_user = 1000
start_timeout = "5m"
env = { KUBECTL_REMOTE_COMMAND_WEBSOCKETS = "true" }

[hosts.box]
local = true

[profiles.db]
host = "jump"
[[profiles.db.mounts]]
pvc = "prod/db/data-pg-0"
read_only = true
sub_path = "pgdata"

[profiles.here]
host = "local"
[[profiles.here.mounts]]
pvc = "db/cache"
local = "~/mnt/cache"
[[profiles.here.apps]]
name = "kate"
command = ["kate"]
`))
	if err != nil {
		t.Fatal(err)
	}
	opts := c.Hosts["jump"].Kube.Options()
	if opts.Kubeconfig != "~/.kube/prod" || opts.Image != "registry.internal/sftp:1" || *opts.RunAsUser != 1000 || opts.StartTimeout != 5*time.Minute || opts.Kubectl != "kubectl" {
		t.Errorf("kube options = %+v", opts)
	}
	if opts.Env["KUBECTL_REMOTE_COMMAND_WEBSOCKETS"] != "true" {
		t.Errorf("kube env = %v", opts.Env)
	}
	if h := c.Hosts["box"]; !h.Local || h.SSH != "" || h.Dest() == "" {
		t.Errorf("local host = %+v", h)
	}
	spec, err := c.Profiles["db"].Mounts[0].Spec(c.Hosts["jump"])
	if err != nil {
		t.Fatal(err)
	}
	if spec.Local != "~/mnt/k8s/prod/db/data-pg-0" || !spec.Kube.ReadOnly || spec.Kube.SubPath != "pgdata" || spec.Kube.Opts.Image != opts.Image {
		t.Errorf("pvc mount spec = %+v kube = %+v", spec, spec.Kube)
	}

	for _, bad := range []string{
		"[hosts.x]\nlocal = true\n[profiles.p]\nhost = \"x\"\nforwards = [\"D:1080\"]",
		"[hosts.x]\n[profiles.p]\nhost = \"x\"\n[[profiles.p.mounts]]\npvc = \"db/x\"\nremote = \"~/a\"",
		"[hosts.x]\n[profiles.p]\nhost = \"x\"\n[[profiles.p.mounts]]\nremote = \"~/a\"\nlocal = \"~/b\"\nread_only = true",
		"[hosts.x.kube]\nsftp_server = \"sftp-server\"",
		"[hosts.x.kube]\nstart_timeout = \"soon\"",
		"[defaults]\nlocal_host = false\n[profiles.p]\nhost = \"local\"",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
}
