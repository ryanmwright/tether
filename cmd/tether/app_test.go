package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/api"
)

// TestAppRunArgs: what `app run` sends for its arguments, with the
// command's own flags left to it.
func TestAppRunArgs(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	parse := func(args ...string) (api.AppRunParams, error) {
		var got api.AppRunParams
		cmd := newAppRunCmd(&globalFlags{})
		if err := cmd.ParseFlags(args); err != nil {
			return got, err
		}
		dbus, _ := cmd.Flags().GetString("dbus")
		env, _ := cmd.Flags().GetStringArray("env")
		wa, _ := cmd.Flags().GetStringArray("waypipe-arg")
		x11, _ := cmd.Flags().GetBool("x11")
		return appRunParams(cmd.Flags().Args(), dbus, x11, env, wa)
	}

	p, err := parse("office/kate")
	if err != nil || p.Profile != "office" || p.App != "kate" || p.Host != "" || p.WaylandDisplay != "wayland-1" || p.RuntimeDir != "/run/user/1000" {
		t.Errorf("catalog = %+v, %v", p, err)
	}
	for _, args := range [][]string{
		{"--dbus=session", "--env", "A=1", "--waypipe-arg=--video=hw", "devbox", "gedit", "--new-window", "x"},
		{"--dbus=session", "--env", "A=1", "--waypipe-arg=--video=hw", "devbox", "--", "gedit", "--new-window", "x"},
	} {
		p, err := parse(args...)
		if err != nil || p.Host != "devbox" || !slices.Equal(p.Command, []string{"gedit", "--new-window", "x"}) ||
			p.DBus != "session" || p.Env["A"] != "1" || !slices.Equal(p.WaypipeArgs, []string{"--video=hw"}) {
			t.Errorf("%q = %+v, %v", args, p, err)
		}
	}
	if p, err := parse("--x11", "devbox", "xeyes"); err != nil || !p.X11 {
		t.Errorf("--x11 = %+v, %v", p, err)
	}
	for _, args := range [][]string{{"kate"}, {"office/"}, {"--x11", "office/kate"}, {"--env=A=1", "office/kate"}, {"--env=A", "devbox", "x"}, {"devbox", "--"}, {"office/kate", "--env=A=1"}} {
		if _, err := parse(args...); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}

func TestStatusApps(t *testing.T) {
	started := time.Date(2026, 12, 11, 9, 30, 0, 0, time.Local)
	exit := 1
	st := api.Status{Hosts: []api.HostStatus{{Name: "dev", DisplayName: "Office", SSH: "dev", State: api.StateUp, Apps: []api.AppStatus{
		{ID: "work/kate", Name: "kate", Profile: "work", State: api.AppRunning, Started: &started},
		{ID: "dev:gedit", Name: "gedit", State: api.AppFailed, ExitCode: &exit},
	}}}}
	var b strings.Builder
	printStatus(&b, &st)
	var got []string
	for l := range strings.SplitSeq(b.String(), "\n") {
		if f := strings.Fields(l); len(f) > 0 && (f[0] == "APP" || strings.Contains(f[0], "kate") || strings.Contains(f[0], "gedit")) {
			got = append(got, strings.Join(f, " "))
		}
	}
	want := []string{
		"APP HOST FROM STATE DETAIL",
		"work/kate Office work running since 09:30:00",
		"dev:gedit Office ad-hoc failed exited with status 1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("apps table:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
