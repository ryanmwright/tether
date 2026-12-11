package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/config"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/sshtest"
	"github.com/ryanmwright/tether/internal/waypipe"
	"github.com/ryanmwright/tether/internal/waypipetest"
)

// openNatively starts the fake app on the remote the way its desktop
// would, not through tether. It's killed at the end of the test.
func (h *appHarness) openNatively(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	before := len(h.fake.Of(waypipetest.KindAppConnected))
	cmd := exec.Command(filepath.Join(h.fake.Bin, waypipetest.AppName), args...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "XDG_RUNTIME_DIR=") || strings.HasPrefix(kv, "WAYLAND_DISPLAY=")
	}), "XDG_RUNTIME_DIR="+h.remote, "WAYLAND_DISPLAY="+h.display)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
	})
	h.fake.WaitFor(t, waypipetest.KindAppConnected, before+1, 10*time.Second)
	return cmd
}

// runRaw calls app.run and returns the whole result.
func (h *appHarness) runRaw(t *testing.T, p api.AppRunParams) (api.AppResult, error) {
	t.Helper()
	if p.WaylandDisplay == "" {
		p.WaylandDisplay = h.display
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var res api.AppResult
	err := h.c.Call(ctx, api.MethodAppRun, p, &res)
	return res, err
}

func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	f := strings.Fields(string(stat))
	return len(f) > 2 && f[2] == "Z"
}

func waitPIDGone(t *testing.T, what string, pid int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !gone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (PID %d) is still running", what, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAppMoveNative: an app opened on the remote by hand is offered to be
// moved; once confirmed, it's asked to quit and the app starts here.
func TestAppMoveNative(t *testing.T) {
	h := startWithApps(t, fakeAppTOML)
	native := h.openNatively(t)

	res, err := h.runRaw(t, api.AppRunParams{Profile: "work", App: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if c := res.Confirm; c == nil || c.Where != "native" || !slices.Contains(c.PIDs, native.Process.Pid) || !strings.Contains(c.Message, "Dev Box") {
		t.Fatalf("result = %+v; want a question about PID %d on Dev Box", res, native.Process.Pid)
	}
	if n := len(h.fake.Of(waypipetest.KindServer)); n != 0 {
		t.Errorf("%d servers started before confirming", n)
	}
	if gone(native.Process.Pid) {
		t.Fatal("the copy opened by hand was closed without confirmation")
	}
	h.waitApp(t, "work/fake", api.AppElsewhere)

	res, err = h.runRaw(t, api.AppRunParams{Profile: "work", App: "fake", Confirm: true})
	if err != nil || res.Confirm != nil {
		t.Fatalf("confirmed run = %+v, %v", res, err)
	}
	waitPIDGone(t, "the copy opened by hand", native.Process.Pid)
	if terms := h.fake.Of(waypipetest.KindAppTerm); len(terms) != 1 || terms[0].PID != native.Process.Pid {
		t.Errorf("SIGTERMs = %+v; want the native copy's", terms)
	}
	h.waitApp(t, "work/fake", api.AppRunning)
	h.fake.WaitFor(t, waypipetest.KindServerConnect, 1, 10*time.Second)
}

// TestAppMoveNativeBusy: a copy that doesn't quit in time is left alone,
// unless forced.
func TestAppMoveNativeBusy(t *testing.T) {
	h := startWithApps(t, fakeAppTOML+"quit_timeout = \"1s\"\n")
	native := h.openNatively(t, "--ignore-term")

	_, err := h.runRaw(t, api.AppRunParams{Profile: "work", App: "fake", Confirm: true})
	if err == nil || !strings.Contains(err.Error(), "didn't quit within 1s") || !strings.Contains(err.Error(), "force") {
		t.Fatalf("run = %v; want it to say the copy didn't quit", err)
	}
	if gone(native.Process.Pid) {
		t.Fatal("the copy was killed without force")
	}
	if n := len(h.fake.Of(waypipetest.KindServer)); n != 0 {
		t.Errorf("%d servers started", n)
	}

	if res, err := h.runRaw(t, api.AppRunParams{Profile: "work", App: "fake", Confirm: true, Force: true}); err != nil || res.Confirm != nil {
		t.Fatalf("forced run = %+v, %v", res, err)
	}
	waitPIDGone(t, "the copy", native.Process.Pid)
	h.waitApp(t, "work/fake", api.AppRunning)
}

// TestAppMoveNever: with move = "never", a copy open on the remote doesn't
// matter: another one starts.
func TestAppMoveNever(t *testing.T) {
	h := startWithApps(t, fakeAppTOML+"move = \"never\"\n")
	native := h.openNatively(t)
	if res, err := h.runRaw(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil || res.Confirm != nil {
		t.Fatalf("run = %+v, %v", res, err)
	}
	h.waitApp(t, "work/fake", api.AppRunning)
	if gone(native.Process.Pid) {
		t.Error("the copy opened by hand was closed")
	}
}

// startOther runs another daemon on this machine, with its own machine ID,
// connecting to the same remote: a second home machine.
func (h *appHarness) startOther(t *testing.T, machineID, extraTOML string) *appHarness {
	t.Helper()
	cfg := fmt.Sprintf("[defaults]\nreconnect_backoff = \"100ms..500ms\"\n\n[hosts.dev]\nssh = %q\ndisplay_name = \"Dev Box\"\n%s",
		sshtest.HostAlias, extraTOML)
	other := startWith(t, cfg, func(o *Options) {
		o.SSH = openssh.Options{ConfigFile: h.srv.ConfigFile}
		o.GPGMachine = machineID
	})
	return &appHarness{
		sshHarness: &sshHarness{harness: other, srv: h.srv, c: other.client(t)},
		fake:       h.fake, remote: h.remote, display: h.display,
	}
}

// TestAppMoveBetweenMachines: two machines using one remote. Running the
// app on the second offers to move it; once moved, the first shows it as
// elsewhere and doesn't relaunch it, even with restart = "on-failure".
func TestAppMoveBetweenMachines(t *testing.T) {
	toml := fakeAppTOML + "restart = \"on-failure\"\n"
	a := startWithApps(t, toml)
	if _, err := a.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	a.waitApp(t, "work/fake", api.AppRunning)
	first := a.fake.WaitFor(t, waypipetest.KindApp, 1, 10*time.Second)[0]

	b := a.startOther(t, "machine-b", toml)
	res, err := b.runRaw(t, api.AppRunParams{Profile: "work", App: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if c := res.Confirm; c == nil || c.Where != "other" || c.Owner != hostname() || !slices.Contains(c.PIDs, first.PID) {
		t.Fatalf("result = %+v; want a question about %s's copy (PID %d)", res, hostname(), first.PID)
	}
	if st := app(a.status(t), "dev", "work/fake"); st.State != api.AppRunning {
		t.Errorf("first machine's app = %+v before confirming", st)
	}

	if res, err := b.runRaw(t, api.AppRunParams{Profile: "work", App: "fake", Confirm: true}); err != nil || res.Confirm != nil {
		t.Fatalf("confirmed run = %+v, %v", res, err)
	}
	st := a.waitApp(t, "work/fake", api.AppElsewhere)
	if st.Error != "moved to "+hostname() {
		t.Errorf("first machine's app = %+v", st)
	}
	b.waitApp(t, "work/fake", api.AppRunning)
	waitPIDGone(t, "the first machine's copy", first.PID)

	time.Sleep(2 * time.Second) // time enough for a relaunch, if there were one
	if n := len(a.fake.Of(waypipetest.KindApp)); n != 2 {
		t.Errorf("%d app starts; want 2 (no relaunch on the first machine)", n)
	}
	if st := app(a.status(t), "dev", "work/fake"); st.State != api.AppElsewhere {
		t.Errorf("first machine's app = %+v", st)
	}
}

// TestAppMoveToLocal: the laptop's own tether, with the app in a profile on
// its local host, takes the app from a machine showing it through waypipe
// and opens it natively: no waypipe, on the laptop's display.
func TestAppMoveToLocal(t *testing.T) {
	home := startWithApps(t, fakeAppTOML)
	if _, err := home.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	home.waitApp(t, "work/fake", api.AppRunning)
	servers := len(home.fake.Of(waypipetest.KindServer))

	// The laptop is this machine, and the remote's runtime directory its
	// own.
	t.Setenv("XDG_RUNTIME_DIR", home.remote)
	t.Setenv("TETHER_TEST_LOCAL_HOST", "1")
	lh := startWith(t, `
[profiles.here]
host = "local"
[[profiles.here.apps]]
name = "fake"
command = ["`+waypipetest.AppName+`", "--arg"]
app_id = "org.example.Fake"
move = "auto"
`, func(o *Options) { o.GPGMachine = "laptop" })
	laptop := &appHarness{sshHarness: &sshHarness{harness: lh, c: lh.client(t)}, fake: home.fake, remote: home.remote, display: home.display}
	// A native app outlives tether: don't leave one behind if this fails.
	t.Cleanup(func() {
		for _, r := range home.fake.Of(waypipetest.KindApp) {
			syscall.Kill(r.PID, syscall.SIGKILL)
		}
	})

	if res, err := laptop.runRaw(t, api.AppRunParams{Profile: "here", App: "fake"}); err != nil || res.Confirm != nil {
		t.Fatalf("run on the laptop = %+v, %v", res, err)
	}
	if st := home.waitApp(t, "work/fake", api.AppElsewhere); st.Error != "moved to "+hostname() {
		t.Errorf("home's app = %+v", st)
	}
	st := app(laptop.waitFor(t, "here/fake running", func(st api.Status) bool {
		return app(st, config.LocalHost, "here/fake").State == api.AppRunning
	}), config.LocalHost, "here/fake")
	if st.State != api.AppRunning {
		t.Fatalf("laptop's app = %+v", st)
	}
	if n := len(home.fake.Of(waypipetest.KindServer)); n != servers {
		t.Errorf("waypipe servers: %d, then %d; the laptop's copy should run without one", servers, n)
	}
	apps := home.fake.WaitFor(t, waypipetest.KindApp, 2, 10*time.Second)
	if local := apps[len(apps)-1]; local.Env["WAYLAND_DISPLAY"] != home.display {
		t.Errorf("the laptop's copy has WAYLAND_DISPLAY=%q; want %q", local.Env["WAYLAND_DISPLAY"], home.display)
	}

	// Running it from home again takes it back from the laptop's tether.
	res, err := home.runRaw(t, api.AppRunParams{Profile: "work", App: "fake"})
	if err != nil || res.Confirm == nil || res.Confirm.Where != "native" || res.Confirm.Owner != hostname() {
		t.Fatalf("run at home = %+v, %v; want a question about the laptop's copy", res, err)
	}
	if res, err := home.runRaw(t, api.AppRunParams{Profile: "work", App: "fake", Confirm: true}); err != nil || res.Confirm != nil {
		t.Fatalf("confirmed run at home = %+v, %v", res, err)
	}
	home.waitApp(t, "work/fake", api.AppRunning)
	laptop.waitFor(t, "here/fake elsewhere", func(st api.Status) bool {
		a := app(st, config.LocalHost, "here/fake")
		return a.State == api.AppElsewhere && a.Error == "moved to "+hostname()
	})
}

func TestMoveQuestion(t *testing.T) {
	kate := config.App{Name: "kate", Label: "Kate"}
	for _, tc := range []struct {
		out       waypipe.Output
		hostTitle string
		want      string
	}{
		{waypipe.Output{Found: "other", FoundOwner: "home-pc"}, "Office", "Kate is open on home-pc (from Office). "},
		{waypipe.Output{Found: "other", FoundOwner: "home-pc"}, "", "Kate is open on home-pc, shown there through tether. "},
		{waypipe.Output{Found: "native"}, "Office", "Kate is open on Office. "},
		{waypipe.Output{Found: "native", FoundOwner: "laptop"}, "Office", "Kate is open on laptop. "},
	} {
		if got := moveQuestion(kate, tc.out, tc.hostTitle).Message; !strings.HasPrefix(got, tc.want) {
			t.Errorf("%+v, %q: %q", tc.out, tc.hostTitle, got)
		}
	}
}
