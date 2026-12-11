package waypipe

import (
	"context"
	"os/exec"
	"regexp"
	"strings"

	"github.com/ryanmwright/tether/internal/remotesh"
)

// doctorScript reports, as key=value lines, what running apps needs on the
// remote, without changing anything there: waypipe and its version, the
// runtime directory, dbus-daemon (for apps with a private bus),
// xwayland-satellite (for apps with x11 = true), user systemd (which tracks
// apps that detach), and whether an SSH session may keep the machine awake (the inhibitor is taken and let go at once).
const doctorScript = `: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
if wp=$(find_tool waypipe); then
	echo "waypipe=$wp"
	echo "waypipe_version=$("$wp" --version 2>/dev/null </dev/null | sed -n 1p)"
fi
echo "runtime_dir=$XDG_RUNTIME_DIR"
[ -d "$XDG_RUNTIME_DIR" ] && [ -w "$XDG_RUNTIME_DIR" ] && echo "runtime_dir_ok=yes"
echo "dbus_daemon=$(find_tool dbus-daemon)"
echo "xwayland_satellite=$(find_tool xwayland-satellite)"
if find_tool systemd-run >/dev/null && sc=$(find_tool systemctl); then
	echo "user_systemd=$("$sc" --user show --property=Version --value 2>/dev/null </dev/null)"
fi
if inhibit=$(find_tool systemd-inhibit); then
	echo "inhibit=$inhibit"
	"$inhibit" --no-ask-password --what=sleep:idle --who=tether --why="tether doctor" --mode=block true \
		</dev/null >/dev/null 2>&1 && echo "inhibit_ok=yes"
fi
exit 0
`

// DoctorCommand runs the doctor script on the remote.
func DoctorCommand() string {
	return remotesh.Command("tether-doctor", profileHeader+findTool+doctorScript)
}

// Facts is what the doctor script found on the remote.
type Facts struct {
	Waypipe, WaypipeVersion string // the binary, and its --version line
	RuntimeDir              string
	RuntimeDirOK            bool // it exists and is writable
	DBusDaemon              string
	XwaylandSatellite       string // for X11 apps
	UserSystemd             string // its version, if user systemd is reachable
	Inhibit                 string // systemd-inhibit
	InhibitOK               bool   // ... and this session may hold the machine awake
}

// ParseFacts reads the doctor script's output.
func ParseFacts(out string) Facts {
	var f Facts
	for line := range strings.Lines(out) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "waypipe":
			f.Waypipe = v
		case "waypipe_version":
			f.WaypipeVersion = v
		case "runtime_dir":
			f.RuntimeDir = v
		case "runtime_dir_ok":
			f.RuntimeDirOK = v == "yes"
		case "dbus_daemon":
			f.DBusDaemon = v
		case "xwayland_satellite":
			f.XwaylandSatellite = v
		case "user_systemd":
			f.UserSystemd = v
		case "inhibit":
			f.Inhibit = v
		case "inhibit_ok":
			f.InhibitOK = v == "yes"
		}
	}
	return f
}

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)(\.\d+)?`)

// Version is the version number in a `waypipe --version` line ("waypipe
// 0.11.0": "0.11.0"), or "".
func Version(line string) string { return versionPattern.FindString(line) }

// Compatible says whether waypipe versions a and b can talk to each other:
// waypipe only promises that within a major and minor version. Unknown
// versions count as compatible.
func Compatible(a, b string) bool {
	ma, mb := versionPattern.FindStringSubmatch(a), versionPattern.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return true
	}
	return ma[1] == mb[1] && ma[2] == mb[2]
}

// LocalVersion runs bin --version here: its path and first line.
func LocalVersion(ctx context.Context, bin string) (path, version string, err error) {
	if bin == "" {
		bin = "waypipe"
	}
	if path, err = exec.LookPath(bin); err != nil {
		return "", "", err
	}
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return path, "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return path, line, nil
}
