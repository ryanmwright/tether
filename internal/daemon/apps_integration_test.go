package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/rpc"
	"github.com/ryanmwright/tether/internal/sshtest"
	"github.com/ryanmwright/tether/internal/waypipe"
	"github.com/ryanmwright/tether/internal/waypipetest"
)

// appHarness is a daemon wired to a throwaway sshd whose sessions have the
// fake waypipe, and a fake Wayland display here.
type appHarness struct {
	*sshHarness
	fake    *waypipetest.Fake
	remote  string // the remote's XDG_RUNTIME_DIR
	data    string // this machine's XDG_DATA_HOME
	display string // WAYLAND_DISPLAY here
}

func startWithApps(t *testing.T, extraTOML string) *appHarness {
	t.Helper()
	return startWithAppsOn(t, extraTOML, true)
}

// startWithAppsOn is startWithApps, with the fakes on the remote's PATH or
// not; either way, the remote's bin directory (under h.remote) is first.
func startWithAppsOn(t *testing.T, extraTOML string, remoteFakes bool) *appHarness {
	t.Helper()
	fake := waypipetest.Install(t)
	// Short paths: sockets go in them.
	remote, err := os.MkdirTemp("", "tether-rt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(remote) })
	// The remote gets the fakes, and a runtime directory of its own: no user
	// systemd there, so apps are tracked by process group.
	path := strings.ReplaceAll(os.Getenv("PATH"), "'", "")
	if !remoteFakes {
		var dirs []string
		for _, d := range filepath.SplitList(path) {
			if d != fake.Bin {
				dirs = append(dirs, d)
			}
		}
		path = strings.Join(dirs, ":")
	}
	path = filepath.Join(remote, "bin") + ":" + path
	// Its .desktop files and icons are under remote/data and remote/sys.
	srv := sshtest.StartWithConfig(t, fmt.Sprintf(
		`ForceCommand env -u DBUS_SESSION_BUS_ADDRESS -u WAYLAND_DISPLAY PATH='%s' XDG_RUNTIME_DIR='%s' XDG_DATA_HOME='%s/data' XDG_DATA_DIRS='%s/sys' /bin/sh -c "$SSH_ORIGINAL_COMMAND"`,
		path, remote, remote, remote))
	// This machine's .desktop entries and icon cache.
	localData := t.TempDir()
	t.Setenv("XDG_DATA_HOME", localData)

	local, err := os.MkdirTemp("", "tether-wl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(local) })
	display := filepath.Join(local, "wayland-test")
	l, err := net.Listen("unix", display)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	t.Setenv("WAYLAND_DISPLAY", display) // for apps launched without a caller

	cfg := fmt.Sprintf("[defaults]\nreconnect_backoff = \"100ms..500ms\"\n\n[hosts.dev]\nssh = %q\ndisplay_name = \"Dev Box\"\n%s",
		sshtest.HostAlias, extraTOML)
	h := startWith(t, cfg, func(o *Options) {
		o.SSH = openssh.Options{ConfigFile: srv.ConfigFile}
	})
	return &appHarness{
		sshHarness: &sshHarness{harness: h, srv: srv, c: h.client(t)},
		fake:       fake, remote: remote, display: display, data: localData,
	}
}

func (h *appHarness) run(t *testing.T, r api.AppRunParams) (string, error) {
	t.Helper()
	if r.WaylandDisplay == "" {
		r.WaylandDisplay = h.display
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var res api.AppResult
	err := h.c.Call(ctx, api.MethodAppRun, r, &res)
	return res.ID, err
}

func (h *appHarness) stop(t *testing.T, id string) {
	t.Helper()
	h.call(t, api.MethodAppStop, api.AppStopParams{ID: id}, nil)
}

func app(st api.Status, hostName, id string) api.AppStatus {
	for _, a := range host(st, hostName).Apps {
		if a.ID == id {
			return a
		}
	}
	return api.AppStatus{}
}

func (h *appHarness) waitApp(t *testing.T, id string, state api.AppState) api.AppStatus {
	t.Helper()
	return app(h.waitFor(t, fmt.Sprintf("%s %s", id, state), func(st api.Status) bool {
		return app(st, "dev", id).State == state
	}), "dev", id)
}

// waitGone waits for the processes of records to exit.
func waitGone(t *testing.T, what string, records ...waypipetest.Record) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for _, r := range records {
		for syscall.Kill(r.PID, 0) == nil {
			if time.Now().After(deadline) {
				t.Fatalf("%s (PID %d) is still running", what, r.PID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// registry lists the remote's instance registry.
func (h *appHarness) registry() []string {
	entries, _ := os.ReadDir(filepath.Join(h.remote, "tether-apps"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

const fakeAppTOML = `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "fake"
command = ["` + waypipetest.AppName + `", "--arg"]
app_id = "org.example.Fake"
`

func TestAppRunAndStop(t *testing.T) {
	h := startWithApps(t, fakeAppTOML)
	if got := app(h.status(t), "dev", "work/fake"); got.State != "" {
		t.Errorf("app shown before its profile is up: %+v", got)
	}

	id, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"})
	if err != nil || id != "work/fake" {
		t.Fatalf("run = %q, %v", id, err)
	}
	if !profile(h.status(t), "work").Active {
		t.Error("running the app didn't bring its profile up")
	}
	h.fake.WaitFor(t, waypipetest.KindClientAccepted, 1, 10*time.Second) // the app's window reached here
	client := h.fake.Of(waypipetest.KindClient)[0]
	if client.Display != h.display || !strings.Contains(strings.Join(client.Args, " "), "--title-prefix [Dev Box] ") {
		t.Errorf("client = %+v", client)
	}
	server := h.fake.Of(waypipetest.KindServer)[0]
	if !strings.Contains(strings.Join(server.Args, " "), "--compress=lz4") {
		t.Errorf("server args = %q", server.Args)
	}
	appRec := h.fake.Of(waypipetest.KindApp)[0]
	if strings.Join(appRec.Args, " ") != "--arg" || appRec.Env["QT_QPA_PLATFORM"] != "wayland" ||
		!strings.HasPrefix(appRec.Env["DBUS_SESSION_BUS_ADDRESS"], "unix:") {
		t.Errorf("app = %+v", appRec)
	}
	st := h.waitApp(t, "work/fake", api.AppRunning)
	if st.Name != "fake" || st.Profile != "work" || st.Started == nil || st.LogPath == "" {
		t.Errorf("status = %+v", st)
	}
	if reg := h.registry(); !strings.Contains(strings.Join(reg, " "), "org.example.Fake") {
		t.Errorf("registry = %q", reg)
	}

	// Running it again doesn't start a second copy.
	if id, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil || id != "work/fake" {
		t.Errorf("second run = %q, %v", id, err)
	}
	if n := len(h.fake.Of(waypipetest.KindApp)); n != 1 {
		t.Errorf("%d apps started", n)
	}

	h.stop(t, "work/fake")
	h.fake.WaitFor(t, waypipetest.KindAppTerm, 1, 10*time.Second)
	st = h.waitApp(t, "work/fake", api.AppExited)
	if st.Error != "" {
		t.Errorf("stopped app: %+v", st)
	}
	waitGone(t, "the remote app", appRec)
	waitGone(t, "the remote waypipe server", server)
	waitGone(t, "the waypipe client", client) // no apps left
	if reg := h.registry(); len(reg) != 0 {
		t.Errorf("left in the remote registry: %q", reg)
	}
	if _, err := os.Stat(st.LogPath); err != nil {
		t.Errorf("no log: %v", err)
	}
}

// TestAppConnectionLost: after a dropped connection comes back, on-failure
// and autostart apps run again, and a restart = "never" app stays lost.
func TestAppConnectionLost(t *testing.T) {
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "keep"
command = ["fake-keep", "keep"]
app_id = "org.example.Keep"
restart = "on-failure"
[[profiles.work.apps]]
name = "once"
command = ["fake-once", "once"]
app_id = "org.example.Once"
[[profiles.work.apps]]
name = "auto"
command = ["fake-auto", "auto"]
app_id = "org.example.Auto"
autostart = true
`)
	for _, name := range []string{"keep", "once", "auto"} {
		h.fake.App(t, "fake-"+name)
	}
	h.call(t, api.MethodUp, api.TargetParams{Name: "work"}, nil)
	h.waitApp(t, "work/auto", api.AppRunning)
	for _, name := range []string{"keep", "once"} {
		if _, err := h.run(t, api.AppRunParams{Profile: "work", App: name}); err != nil {
			t.Fatal(err)
		}
		h.waitApp(t, "work/"+name, api.AppRunning)
	}
	first := h.fake.Of(waypipetest.KindApp)

	h.srv.Stop()
	for _, name := range []string{"keep", "once", "auto"} {
		if st := h.waitApp(t, "work/"+name, api.AppLost); st.Error == "" {
			t.Errorf("lost app: %+v", st)
		}
	}
	waitGone(t, "the remote apps", first...)
	waitGone(t, "the waypipe client", h.fake.Of(waypipetest.KindClient)[0])

	h.srv.Restart(t)
	h.fake.WaitFor(t, waypipetest.KindApp, 5, 15*time.Second) // keep and auto again
	h.waitApp(t, "work/keep", api.AppRunning)
	h.waitApp(t, "work/auto", api.AppRunning)
	h.call(t, api.MethodReload, nil, nil) // another sync pass
	time.Sleep(time.Second)
	starts := map[string]int{}
	for _, r := range h.fake.Of(waypipetest.KindApp) {
		starts[r.Args[len(r.Args)-1]]++
	}
	if want := map[string]int{"keep": 2, "once": 1, "auto": 2}; !maps.Equal(starts, want) {
		t.Errorf("starts = %v; want %v", starts, want)
	}
	if st := app(h.status(t), "dev", "work/once"); st.State != api.AppLost {
		t.Errorf("never app = %+v; want lost", st)
	}
}

func TestAppProfileDown(t *testing.T) {
	h := startWithApps(t, fakeAppTOML)
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	h.waitApp(t, "work/fake", api.AppRunning)
	h.call(t, api.MethodDown, api.TargetParams{Name: "work"}, nil)
	h.fake.WaitFor(t, waypipetest.KindAppTerm, 1, 10*time.Second) // quit cleanly
	waitGone(t, "the remote app", h.fake.Of(waypipetest.KindApp)[0])
	waitGone(t, "the waypipe client", h.fake.Of(waypipetest.KindClient)[0])
	if a := app(h.status(t), "dev", "work/fake"); a.ID != "" {
		t.Errorf("app still shown after its profile went down: %+v", a)
	}
}

// TestAppStopsWhenNoLongerOffered: removing an app from the config while
// its host stays up stops it.
func TestAppStopsWhenNoLongerOffered(t *testing.T) {
	h := startWithApps(t, fakeAppTOML)
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	h.waitApp(t, "work/fake", api.AppRunning)
	cfg := fmt.Sprintf("[hosts.dev]\nssh = %q\n\n[profiles.work]\nhost = \"dev\"\n", sshtest.HostAlias)
	h.write(t, cfg)
	h.call(t, api.MethodReload, nil, nil)
	h.fake.WaitFor(t, waypipetest.KindAppTerm, 1, 10*time.Second)
	h.waitFor(t, "the app gone from status", func(st api.Status) bool { return app(st, "dev", "work/fake").ID == "" })
	if host(h.status(t), "dev").State != api.StateUp {
		t.Error("host went down")
	}
}

func TestAppHandoff(t *testing.T) {
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "handoff"
command = ["`+waypipetest.AppName+`", "--no-connect"]
`)
	_, err := h.run(t, api.AppRunParams{Profile: "work", App: "handoff"})
	if err == nil || !strings.Contains(err.Error(), "handed off") {
		t.Errorf("run = %v; want the hand-off message", err)
	}
	if st := h.waitApp(t, "work/handoff", api.AppFailed); st.Error != handoffMsg {
		t.Errorf("status = %+v", st)
	}
	if n := len(h.fake.Of(waypipetest.KindServerConnect)); n != 0 {
		t.Errorf("the app connected %d times", n)
	}
}

func TestAppNotInstalled(t *testing.T) {
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "missing"
command = ["no-such-app"]
restart = "on-failure"
`)
	_, err := h.run(t, api.AppRunParams{Profile: "work", App: "missing"})
	if err == nil || !strings.Contains(err.Error(), "no-such-app not found on the remote") {
		t.Errorf("run = %v", err)
	}
	st := h.waitApp(t, "work/missing", api.AppFailed)
	if st.ExitCode == nil || *st.ExitCode != waypipe.ExitNotFound {
		t.Errorf("status = %+v", st)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(h.fake.Of(waypipetest.KindServer)); n != 0 {
		t.Errorf("%d servers started for an app that isn't installed", n)
	}
}

// TestAppElsewhere: an app moved to another machine (the launch script
// exits 5) isn't relaunched by autostart or on-failure.
func TestAppElsewhere(t *testing.T) {
	h := startWithApps(t, fakeAppTOML+"autostart = true\nrestart = \"on-failure\"\n")
	h.call(t, api.MethodUp, api.TargetParams{Name: "work"}, nil)
	h.fake.WaitFor(t, waypipetest.KindApp, 1, 15*time.Second) // autostarted
	h.waitApp(t, "work/fake", api.AppRunning)

	// Another machine takes the app: it signals the launch script.
	reg, err := os.ReadFile(filepath.Join(h.remote, "tether-apps", "org.example.Fake"))
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	for line := range strings.Lines(string(reg)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "script_pid="); ok {
			pid, _ = strconv.Atoi(v)
		}
	}
	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	if st := h.waitApp(t, "work/fake", api.AppElsewhere); st.ExitCode == nil || *st.ExitCode != waypipe.ExitMoved {
		t.Errorf("status = %+v", st)
	}
	h.call(t, api.MethodReload, nil, nil) // a sync pass
	time.Sleep(time.Second)
	if n := len(h.fake.Of(waypipetest.KindApp)); n != 1 {
		t.Errorf("the moved app was started again (%d starts)", n)
	}

	// Asking for it explicitly takes it back.
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	h.waitApp(t, "work/fake", api.AppRunning)
}

func TestAppAdHoc(t *testing.T) {
	h := startWithApps(t, "")
	id, err := h.run(t, api.AppRunParams{Host: "dev", Command: []string{waypipetest.AppName, "x"}, DBus: "session",
		WaypipeArgs: []string{"--compress=lz4"},
		Env:         map[string]string{"TETHER_TEST_X": "1"}})
	if err != nil || id != "dev:"+waypipetest.AppName {
		t.Fatalf("run = %q, %v", id, err)
	}
	rec := h.fake.WaitFor(t, waypipetest.KindApp, 1, 10*time.Second)[0]
	if srv := h.fake.Of(waypipetest.KindServer); len(srv) != 1 || !slices.Contains(srv[0].Args, "--compress=lz4") {
		t.Errorf("servers = %+v; want the waypipe arg", srv)
	}
	if rec.Env["TETHER_TEST_X"] != "1" || strings.Join(rec.Args, " ") != "x" {
		t.Errorf("app = %+v", rec)
	}
	st := h.waitApp(t, id, api.AppRunning)
	if st.Profile != "" || strings.Join(st.Command, " ") != waypipetest.AppName+" x" {
		t.Errorf("status = %+v", st)
	}
	id2, err := h.run(t, api.AppRunParams{Host: "dev", Command: []string{waypipetest.AppName, "y"}, DBus: "session"})
	if err != nil || id2 != id+"-2" {
		t.Errorf("second run = %q, %v", id2, err)
	}
	h.stop(t, id)
	h.waitApp(t, id, api.AppExited)
	h.waitApp(t, id2, api.AppRunning)
}

// TestAppCrashRestarts: on-failure relaunches a crashed app, and gives up
// after repeated failures.
func TestAppCrashRestarts(t *testing.T) {
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "crash"
command = ["`+waypipetest.AppName+`", "--exit", "3", "--after", "100ms"]
restart = "on-failure"
`)
	h.run(t, api.AppRunParams{Profile: "work", App: "crash"})
	h.fake.WaitFor(t, waypipetest.KindApp, restartLimit, 20*time.Second)
	st := h.waitFor(t, "giving up", func(st api.Status) bool {
		return strings.Contains(app(st, "dev", "work/crash").Error, "gave up")
	})
	if a := app(st, "dev", "work/crash"); a.State != api.AppFailed || a.ExitCode == nil || *a.ExitCode != 3 {
		t.Errorf("status = %+v", a)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(h.fake.Of(waypipetest.KindApp)); n != restartLimit {
		t.Errorf("%d starts; want %d", n, restartLimit)
	}
}

// TestAppRunBadRequests: app.run and app.stop say what's wrong with what
// they're asked for.
func TestAppRunBadRequests(t *testing.T) {
	h := start(t, "[hosts.dev]\nssh = \"dev\"\n"+fakeAppTOML)
	c := h.client(t)
	for _, tc := range []struct {
		name   string
		method string
		params any
		code   int
	}{
		{"neither", api.MethodAppRun, api.AppRunParams{}, rpc.CodeInvalidParams},
		{"both", api.MethodAppRun, api.AppRunParams{Profile: "work", App: "fake", Host: "dev", Command: []string{"x"}}, rpc.CodeInvalidParams},
		{"no app name", api.MethodAppRun, api.AppRunParams{Profile: "work"}, rpc.CodeInvalidParams},
		{"unknown profile", api.MethodAppRun, api.AppRunParams{Profile: "nope", App: "fake"}, api.CodeNotFound},
		{"unknown app", api.MethodAppRun, api.AppRunParams{Profile: "work", App: "nope"}, api.CodeNotFound},
		{"unknown host", api.MethodAppRun, api.AppRunParams{Host: "nope", Command: []string{"x"}}, api.CodeNotFound},
		{"stop unknown", api.MethodAppStop, api.AppStopParams{ID: "nope/x"}, api.CodeNotFound},
	} {
		err := c.Call(context.Background(), tc.method, tc.params, nil)
		if rpcErr, ok := errors.AsType[*rpc.Error](err); !ok || rpcErr.Code != tc.code {
			t.Errorf("%s: err = %v; want code %d", tc.name, err, tc.code)
		}
	}
}

// TestAppX11: x11 = true runs the remote waypipe with --xwls, once
// xwayland-satellite is there.
func TestAppX11(t *testing.T) {
	h := startWithApps(t, fakeAppTOML+"x11 = true\n")
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err == nil || !strings.Contains(err.Error(), "xwayland-satellite not found") {
		t.Fatalf("without xwayland-satellite: %v", err)
	}
	os.Chmod(h.remoteFile(t, "bin/xwayland-satellite", "#!/bin/sh\n"), 0o755)
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	h.waitApp(t, "work/fake", api.AppRunning)
	servers := h.fake.Of(waypipetest.KindServer)
	if len(servers) != 1 || !slices.Contains(servers[0].Args, "--xwls") {
		t.Errorf("waypipe servers: %+v", servers)
	}
}
