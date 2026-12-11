package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// App is a program on a profile's host that tether runs there and shows here
// as local windows (see docs/design/waypipe-apps.md). Exactly one of Command,
// Flatpak or DesktopEntry says what to run.
type App struct {
	Name         string   `toml:"name"`          // unique within the profile; [a-z0-9-]
	Command      []string `toml:"command"`       // run as given
	Flatpak      string   `toml:"flatpak"`       // a Flatpak app ID, run with flatpak run
	DesktopEntry string   `toml:"desktop_entry"` // a .desktop file ID on the remote, without ".desktop"
	Args         []string `toml:"args"`          // appended to what the above resolves to

	Label string `toml:"label"`  // shown in launchers and the tray; defaults to Name
	Icon  string `toml:"icon"`   // overrides the icon fetched from the remote
	AppID string `toml:"app_id"` // the window's Wayland app_id, normally detected

	Autostart bool  `toml:"autostart"` // launch when the profile comes up
	Desktop   *bool `toml:"desktop"`   // show it in launchers; default true (a remote app keeps a hidden entry for its taskbar icon)

	// X11 lets the app draw with X11 too: waypipe runs xwayland-satellite on
	// the remote and sets DISPLAY (for JetBrains IDEs without WLToolkit and
	// X11-only apps). Apps on the local host ignore it.
	X11 bool `toml:"x11"`

	DBus        DBusMode          `toml:"dbus"`   // default DBusIsolated
	Portal      PortalMode        `toml:"portal"` // default PortalAuto
	Env         map[string]string `toml:"env"`
	WaypipeArgs []string          `toml:"waypipe_args"` // after defaults.waypipe_args
	Restart     RestartPolicy     `toml:"restart"`      // default RestartNever
	// Move is what launching the app does when it's open elsewhere already:
	// on the remote itself, or shown on another machine. Default MoveAsk.
	Move MoveMode `toml:"move"`

	// Quit is a command, run on the remote, that asks the app to quit
	// cleanly, in place of the usual strategy for its kind.
	Quit []string `toml:"quit"`
	// QuitTimeout is how long a clean quit may take before tether stops the
	// app's display; default DefaultQuitTimeout.
	QuitTimeout Duration `toml:"quit_timeout"`
}

// DBusMode is which D-Bus session an app talks to.
type DBusMode string

const (
	// DBusIsolated gives the app a private bus (dbus-run-session), so it
	// can't hand off to a copy running on the remote's own desktop.
	DBusIsolated DBusMode = "isolated"
	// DBusSession uses the remote desktop's session bus: wallets work, but
	// portal dialogs and notifications show up on the remote's screen.
	DBusSession DBusMode = "session"
)

// PortalMode is how an app opens file dialogs and the like.
type PortalMode string

const (
	PortalAuto PortalMode = "auto" // whatever the app does by default
	PortalNone PortalMode = "none" // the toolkit's own dialogs, no xdg-desktop-portal
)

// RestartPolicy says whether tether launches an app again after it stops on
// its own.
type RestartPolicy string

const (
	RestartNever     RestartPolicy = "never"
	RestartOnFailure RestartPolicy = "on-failure" // after a crash or a lost connection
)

// MoveMode says what launching an app does when it's open elsewhere.
type MoveMode string

const (
	MoveAsk   MoveMode = "ask"   // offer to close it there and open it here
	MoveAuto  MoveMode = "auto"  // do that without asking
	MoveNever MoveMode = "never" // open another copy
)

// MoveMode is the app's move mode, with the default filled in.
func (a App) MoveMode() MoveMode {
	if a.Move == "" {
		return MoveAsk
	}
	return a.Move
}

// DefaultQuitTimeout is how long an app gets to quit cleanly by default.
const DefaultQuitTimeout = 10 * time.Second

// DefaultWaypipeArgs are defaults.waypipe_args when the config doesn't set
// them.
var DefaultWaypipeArgs = []string{"--compress=lz4"}

// ID names the app among all apps: "<profile>/<name>".
func (a App) ID(profile string) string { return profile + "/" + a.Name }

// DisplayLabel is the app's name for people: Label, or Name without one.
func (a App) DisplayLabel() string {
	if a.Label != "" {
		return a.Label
	}
	return a.Name
}

// ShowInLauncher says whether the app gets a visible launcher entry.
func (a App) ShowInLauncher() bool { return a.Desktop == nil || *a.Desktop }

// DBusMode is the app's D-Bus mode, with the default filled in.
func (a App) DBusMode() DBusMode {
	if a.DBus == "" {
		return DBusIsolated
	}
	return a.DBus
}

// PortalMode is the app's portal mode, with the default filled in.
func (a App) PortalMode() PortalMode {
	if a.Portal == "" {
		return PortalAuto
	}
	return a.Portal
}

// RestartPolicy is the app's restart policy, with the default filled in.
func (a App) RestartPolicy() RestartPolicy {
	if a.Restart == "" {
		return RestartNever
	}
	return a.Restart
}

// QuitTimeoutOrDefault is how long the app gets to quit cleanly.
func (a App) QuitTimeoutOrDefault() time.Duration {
	if a.QuitTimeout == 0 {
		return DefaultQuitTimeout
	}
	return time.Duration(a.QuitTimeout)
}

var (
	appNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// flatpakPattern is a Flatpak app ID: reverse DNS, at least three parts.
	flatpakPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z_][A-Za-z0-9_-]*){2,}$`)
)

func (a App) validate() error {
	var errs []error
	if !appNamePattern.MatchString(a.Name) {
		errs = append(errs, fmt.Errorf("name must match %s", appNamePattern))
	}
	n := 0
	for _, set := range []bool{a.Command != nil, a.Flatpak != "", a.DesktopEntry != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		errs = append(errs, errors.New("needs exactly one of command, flatpak or desktop_entry"))
	}
	if a.Command != nil && (len(a.Command) == 0 || a.Command[0] == "") {
		errs = append(errs, errors.New("command: must not be empty"))
	}
	if a.Flatpak != "" && !flatpakPattern.MatchString(a.Flatpak) {
		errs = append(errs, fmt.Errorf("flatpak: invalid app ID %q", a.Flatpak))
	}
	if d := a.DesktopEntry; d != "" {
		switch {
		case strings.HasSuffix(d, ".desktop"):
			errs = append(errs, fmt.Errorf("desktop_entry: leave out .desktop (%q)", strings.TrimSuffix(d, ".desktop")))
		case strings.HasPrefix(d, "-") || strings.HasPrefix(d, ".") || strings.ContainsFunc(d, func(r rune) bool {
			return r == '/' || unicode.IsSpace(r) || unicode.IsControl(r)
		}):
			errs = append(errs, fmt.Errorf("desktop_entry: invalid ID %q", d))
		}
	}
	// These end up in .desktop files, which are line-based.
	for key, v := range map[string]string{"label": a.Label, "icon": a.Icon, "app_id": a.AppID} {
		if strings.ContainsFunc(v, unicode.IsControl) {
			errs = append(errs, fmt.Errorf("%s: no control characters or line breaks", key))
		}
	}
	switch a.DBus {
	case "", DBusIsolated, DBusSession:
	default:
		errs = append(errs, fmt.Errorf("dbus: must be %q or %q, not %q", DBusIsolated, DBusSession, a.DBus))
	}
	switch a.Portal {
	case "", PortalAuto, PortalNone:
	default:
		errs = append(errs, fmt.Errorf("portal: must be %q or %q, not %q", PortalAuto, PortalNone, a.Portal))
	}
	switch a.Restart {
	case "", RestartNever, RestartOnFailure:
	default:
		errs = append(errs, fmt.Errorf("restart: must be %q or %q, not %q", RestartNever, RestartOnFailure, a.Restart))
	}
	switch a.Move {
	case "", MoveAsk, MoveAuto, MoveNever:
	default:
		errs = append(errs, fmt.Errorf("move: must be %q, %q or %q, not %q", MoveAsk, MoveAuto, MoveNever, a.Move))
	}
	for k, v := range a.Env {
		if !envNamePattern.MatchString(k) {
			errs = append(errs, fmt.Errorf("env: invalid variable name %q", k))
		}
		if strings.ContainsRune(v, 0) {
			errs = append(errs, fmt.Errorf("env.%s: no NUL characters", k))
		}
	}
	if a.Quit != nil && (len(a.Quit) == 0 || a.Quit[0] == "") {
		errs = append(errs, errors.New("quit: must not be empty"))
	}
	if err := validateArgs(a.Command, a.Args, a.WaypipeArgs, a.Quit); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// validateArgs rejects NUL characters, which can't be passed in a command
// line.
func validateArgs(lists ...[]string) error {
	for _, l := range lists {
		for _, s := range l {
			if strings.ContainsRune(s, 0) {
				return errors.New("arguments can't contain NUL characters")
			}
		}
	}
	return nil
}

// validateApps checks a profile's apps, and that their names are unique.
func validateApps(profile string, apps []App) []error {
	var errs []error
	seen := map[string]bool{}
	for i, a := range apps {
		if err := a.validate(); err != nil {
			errs = append(errs, fmt.Errorf("profiles.%s.apps[%d]: %w", profile, i, err))
		}
		if a.Name != "" && seen[a.Name] {
			errs = append(errs, fmt.Errorf("profiles.%s.apps[%d]: duplicate name %q", profile, i, a.Name))
		}
		seen[a.Name] = true
	}
	return errs
}
