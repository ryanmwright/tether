package waypipe

import (
	_ "embed"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ryanmwright/tether/internal/remotesh"
)

//go:embed app.sh
var appScript string

//go:embed desktop.awk
var desktopAwk string

// Kind is how an app is launched.
type Kind string

const (
	KindCommand      Kind = "command"       // Argv is the command and its args
	KindFlatpak      Kind = "flatpak"       // Target is a Flatpak app ID
	KindDesktopEntry Kind = "desktop_entry" // Target is a desktop file ID on the remote
)

// Exit statuses of the launch script that aren't the app's own.
const (
	ExitMissing  = 3 // a tool the script needs (waypipe, flatpak, ...) isn't on the remote
	ExitNotFound = 4 // the app isn't installed on the remote
	ExitMoved    = 5 // another machine took the app over
)

// App says how to run one app on the remote.
type App struct {
	Kind   Kind
	Target string   // for KindFlatpak and KindDesktopEntry
	Argv   []string // the command and its args for KindCommand; extra args otherwise
	// Key names the instance in the remote's registry: the app's Wayland
	// app_id. Empty lets the script work it out (the Flatpak ID, the
	// desktop entry's StartupWMClass, or the command's name).
	Key         string
	Env         map[string]string
	DBus        string // "isolated" or "session"
	NoPortal    bool   // use the toolkit's own dialogs, not xdg-desktop-portal
	Quit        []string
	QuitTimeout time.Duration
	WaypipeArgs []string // the defaults, then the app's own

	Socket  string // the remote socket forwarded to this machine's client
	Owner   string // this machine's hostname, for the registry
	OwnerID string // this machine's ID (gpg.MachineID)
}

// profileHeader sources the login profile, because a non-interactive ssh
// session has a thin PATH, and keeps the session's own PATH first. A file
// that sh can't parse (a bash-only ~/.profile) is skipped, since a syntax
// error in a sourced file would end the script.
const profileHeader = `tether_path=$PATH
for f in /etc/profile "$HOME/.profile"; do
	[ -r "$f" ] && sh -n "$f" 2>/dev/null && . "$f" </dev/null >&2
done
PATH=$tether_path:$PATH
unset tether_path f
`

// Script is the launch script for a: the login profile, a prelude with a's
// settings, then app.sh.
func (a App) Script() string {
	var b strings.Builder
	b.WriteString(profileHeader)
	set := func(name, value string) { fmt.Fprintf(&b, "%s=%s\n", name, remotesh.Quote(value)) }
	set("kind", string(a.Kind))
	set("target", a.Target)
	set("key", a.Key)
	set("socket", a.Socket)
	set("owner", a.Owner)
	set("owner_id", a.OwnerID)
	dbus := a.DBus
	if dbus == "" {
		dbus = "isolated"
	}
	set("dbus", dbus)
	portal := "auto"
	if a.NoPortal {
		portal = "none"
	}
	set("portal", portal)
	timeout := a.QuitTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	set("quit_timeout", fmt.Sprint(int(math.Ceil(timeout.Seconds()))))
	names := slices.Sorted(maps.Keys(a.Env))
	set("env_names", strings.Join(names, " "))
	set("waypipe_args", words(a.WaypipeArgs))
	set("desktop_awk", desktopAwk)

	b.WriteString("app_env() {\n\t:\n")
	for _, n := range names {
		fmt.Fprintf(&b, "\texport %s=%s\n", n, remotesh.Quote(a.Env[n]))
	}
	b.WriteString("}\n")
	if len(a.Quit) > 0 {
		set("has_quit", "1")
		fmt.Fprintf(&b, "quit_cmd() {\n\t%s\n}\n", words(a.Quit))
	} else {
		set("has_quit", "")
		b.WriteString("quit_cmd() { :; }\n")
	}
	fmt.Fprintf(&b, "set -- %s\n", words(a.Argv))
	b.WriteString(appScript)
	return b.String()
}

// Command is the remote command line that runs the launch script. Its stdin
// must stay open while the app runs: writing StopLine to it stops the app,
// waiting for it as long as it takes, and closing it stops the app with the
// quit timeout.
func (a App) Command() string { return remotesh.Command("tether-app", a.Script()) }

// StopLine, written to the launch script's stdin, asks it to stop the app.
const StopLine = "stop\n"

// words quotes each of args for sh, separated by spaces.
func words(args []string) string {
	q := make([]string, len(args))
	for i, s := range args {
		q[i] = remotesh.Quote(s)
	}
	return strings.Join(q, " ")
}

// Output is what the launch script reported on its standard output.
type Output struct {
	Key     string // the registry key it used
	PID     int    // the app's PID on the remote, once started
	AppExit *int   // the app's exit status, if it exited on its own
	Moved   bool   // another machine took the app over
}

// ParseLine adds one line of the script's output to o. It reports whether
// the line was one of the script's own.
func (o *Output) ParseLine(line string) bool {
	k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
	if !ok {
		return false
	}
	switch k {
	case "key":
		o.Key = v
	case "pid":
		_, err := fmt.Sscan(v, &o.PID)
		return err == nil
	case "app_exit":
		var n int
		if _, err := fmt.Sscan(v, &n); err != nil {
			return false
		}
		o.AppExit = &n
	case "moved":
		o.Moved = v == "1"
	default:
		return false
	}
	return true
}

// SocketScript prints socket=<path>: where this machine's forward goes on
// the remote, in its runtime directory, named for machine ID $1 so that two
// machines using the same remote don't collide. A stale socket there is
// removed, so StreamLocalBindUnlink isn't required on the remote's sshd.
const SocketScript = `: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
[ -d "$XDG_RUNTIME_DIR" ] && [ -w "$XDG_RUNTIME_DIR" ] || {
	echo "no writable XDG_RUNTIME_DIR ($XDG_RUNTIME_DIR) on the remote" >&2
	exit 3
}
s=$XDG_RUNTIME_DIR/tether-waypipe-$1.sock
rm -f "$s"
echo "socket=$s"
`

// SocketCommand runs SocketScript for machine id.
func SocketCommand(id string) string { return remotesh.Command("tether-waypipe", SocketScript, id) }

// ParseSocket reads SocketScript's output.
func ParseSocket(out string) (string, error) {
	for line := range strings.Lines(out) {
		if s, ok := strings.CutPrefix(strings.TrimSpace(line), "socket="); ok && strings.HasPrefix(s, "/") {
			return s, nil
		}
	}
	return "", fmt.Errorf("no socket path in %q", strings.TrimSpace(out))
}
