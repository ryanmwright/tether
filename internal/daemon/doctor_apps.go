package daemon

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/config"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/waypipe"
)

// useApps says whether the host has apps to check for: a profile's, or
// one launched by hand.
func (dr *doctor) useApps() bool { return len(dr.apps)+len(dr.adhocApps) > 0 }

// isolated says whether any of the host's apps gets a private D-Bus.
func (dr *doctor) isolated() bool {
	for _, a := range dr.apps {
		if a.app.DBusMode() == config.DBusIsolated {
			return true
		}
	}
	for _, a := range dr.adhocApps {
		if a.DBusMode() == config.DBusIsolated {
			return true
		}
	}
	return false
}

// x11 lists the host's apps that draw with X11 too.
func (dr *doctor) x11() []string {
	var ids []string
	for _, a := range dr.apps {
		if a.app.X11 {
			ids = append(ids, a.id)
		}
	}
	for _, a := range dr.adhocApps {
		if a.X11 {
			ids = append(ids, dr.host+":"+a.Name)
		}
	}
	slices.Sort(ids)
	return ids
}

// checkLocalApps checks what showing the host's apps here needs: waypipe,
// a Wayland display, and a waypipe client that starts.
func (dr *doctor) checkLocalApps(ctx context.Context) {
	if !dr.useApps() {
		return
	}
	bin := cmp.Or(dr.waypipe, "waypipe")
	path, line, err := waypipe.LocalVersion(ctx, dr.waypipe)
	switch {
	case path == "":
		dr.add("local", "waypipe", api.CheckFail, bin+" not found on the daemon's PATH",
			"install waypipe here (home-manager: programs.tether.waypipe.enable; Fedora, Debian, Arch: the waypipe package)")
	case err != nil:
		dr.add("local", "waypipe", api.CheckFail, fmt.Sprintf("%s --version failed: %v", path, err), "")
	default:
		dr.localWaypipe = line
		dr.add("local", "waypipe", api.CheckOK, line+" ("+path+")", "")
	}

	display, err := waypipe.ResolveDisplay(dr.display, dr.runtimeDir)
	if err != nil {
		dr.add("local", "wayland display", api.CheckFail, err.Error(),
			"run tether from your Wayland session: apps from "+dr.host+" show on its display")
		return
	}
	from := "the caller's"
	if dr.display == "" {
		from = "found by the daemon"
	}
	dr.add("local", "wayland display", api.CheckOK, display+" ("+from+")", "")
	if dr.localWaypipe == "" {
		return
	}

	c, err := waypipe.StartClient(ctx, waypipe.ClientOptions{
		Binary: dr.waypipe, Socket: dr.clientSocket, Display: display, RuntimeDir: dr.runtimeDir,
	}, dr.log)
	if err != nil {
		dr.add("local", "waypipe client", api.CheckFail, err.Error(), "")
		return
	}
	c.Stop()
	dr.add("local", "waypipe client", api.CheckOK, "starts, and listens for "+dr.host+"'s apps", "")
}

// checkRemoteApps checks what running apps needs on the remote.
func (dr *doctor) checkRemoteApps(ctx context.Context, m *openssh.Master) {
	if !dr.useApps() {
		return
	}
	out, err := m.Run(ctx, "", waypipe.DoctorCommand())
	if err != nil {
		dr.add("remote", "remote waypipe", api.CheckFail, "inspecting the remote failed: "+err.Error(), "")
		return
	}
	f := waypipe.ParseFacts(string(out))

	switch remote := cmp.Or(f.WaypipeVersion, f.Waypipe); {
	case f.Waypipe == "":
		dr.add("remote", "remote waypipe", api.CheckFail, "waypipe not found on "+dr.host,
			"install waypipe there (NixOS: tether.remote.waypipe.enable; Fedora, Debian, Arch: the waypipe package)")
	case !waypipe.Compatible(dr.localWaypipe, f.WaypipeVersion):
		dr.add("remote", "remote waypipe", api.CheckWarn,
			fmt.Sprintf("%s on %s, %s here: waypipe only promises to work between the same major and minor version",
				waypipe.Version(f.WaypipeVersion), dr.host, waypipe.Version(dr.localWaypipe)),
			"install the same waypipe version on both")
	default:
		dr.add("remote", "remote waypipe", api.CheckOK, remote, "")
	}

	if f.RuntimeDirOK {
		dr.add("remote", "runtime dir", api.CheckOK, f.RuntimeDir, "")
	} else {
		dr.add("remote", "runtime dir", api.CheckFail, "no writable XDG_RUNTIME_DIR ("+f.RuntimeDir+") on "+dr.host,
			fmt.Sprintf("log in there once, or let your user manager run without a login: ssh %s loginctl enable-linger", dr.dest))
	}

	switch {
	case !dr.isolated():
		dr.add("remote", "dbus-daemon", api.CheckSkip, "no app has a private bus", "")
	case f.DBusDaemon == "":
		dr.add("remote", "dbus-daemon", api.CheckFail, "dbus-daemon not found on "+dr.host+"; apps with dbus = \"isolated\" (the default) need it",
			"install dbus there (NixOS: tether.remote.waypipe.enable), or set dbus = \"session\" on the apps")
	default:
		dr.add("remote", "dbus-daemon", api.CheckOK, f.DBusDaemon+", for apps' private buses", "")
	}

	switch x11 := dr.x11(); {
	case len(x11) == 0:
		dr.add("remote", "xwayland-satellite", api.CheckSkip, "no app has x11 = true", "")
	case f.XwaylandSatellite == "":
		dr.add("remote", "xwayland-satellite", api.CheckFail,
			"xwayland-satellite not found on "+dr.host+"; "+strings.Join(x11, ", ")+" set x11 = true and need it",
			"install it there (NixOS: tether.remote.waypipe.x11; Fedora, Arch: the xwayland-satellite package)")
	default:
		dr.add("remote", "xwayland-satellite", api.CheckOK, f.XwaylandSatellite+", for X11 apps", "")
	}

	if f.UserSystemd == "" {
		dr.add("remote", "user systemd", api.CheckWarn,
			"no user systemd reachable on "+dr.host+": an app that detaches (Kate does) isn't tracked, and is only stopped with its display",
			fmt.Sprintf("let your user manager run without a login: ssh %s loginctl enable-linger", dr.dest))
	} else {
		dr.add("remote", "user systemd", api.CheckOK, "systemd "+f.UserSystemd+": each app runs in a scope of its own", "")
	}

	// Keeping the remote awake is opt-in (T0): either way is fine, so this
	// only says which applies.
	switch {
	case f.InhibitOK:
		dr.add("remote", "sleep", api.CheckOK, dr.host+" stays awake while its apps show here", "")
	case f.Inhibit == "":
		dr.add("remote", "sleep", api.CheckOK, "no systemd-inhibit: "+dr.host+" sleeps as it's set to, apps or not", "")
	default:
		dr.add("remote", "sleep", api.CheckOK, dr.host+" sleeps as it's set to, even while its apps show here",
			"to keep it awake while they do: tether.remote.waypipe.keepAwake (NixOS), or a polkit rule letting you hold "+
				"org.freedesktop.login1.inhibit-block-sleep and inhibit-block-idle")
	}
}

// checkApps reports, for each of the host's apps, what the remote resolves
// it to: whether it's there, and whether its app_id (for its taskbar icon)
// is known or a guess.
func (dr *doctor) checkApps(ctx context.Context, m *openssh.Master) {
	for _, a := range dr.apps {
		wa := appScript(a.app, want{})
		wa.Resolve, wa.KnownIconStamp, wa.Move = true, waypipe.NoIconData, string(config.MoveNever)
		wa.Native = dr.local
		out, code, msg := resolveApp(ctx, m, wa)
		name := a.id
		switch {
		case code != 0:
			dr.add("apps", name, api.CheckFail, msg, appFix(code))
		case dr.local:
			// Installed here: its own .desktop file gives it its icon.
			dr.add("apps", name, api.CheckOK, "installed", "")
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
		if code == 0 && !dr.local && out.JetBrains != "" && !out.Wayland && !a.app.X11 {
			dr.add("apps", name+" on Wayland", api.CheckWarn,
				"the JetBrains IDE in "+out.JetBrains+" draws with X11, which waypipe doesn't carry: it won't open",
				"on "+dr.host+", add -Dawt.toolkit.name=WLToolkit in the IDE's Help → Edit Custom VM Options (it lasts through Toolbox updates), or set x11 = true on the app")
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
