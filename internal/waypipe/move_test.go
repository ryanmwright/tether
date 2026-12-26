package waypipe

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// openNatively starts fake-app the way a desktop would: not through
// tether. It's stopped at the end of the test if it's still running.
func (e *env) openNatively(extraEnv ...string) *exec.Cmd {
	e.t.Helper()
	cmd := exec.Command(filepath.Join(e.bin, "fake-app"), "native")
	cmd.Env = append(withoutEnv(os.Environ(), "TETHER_APP_KEY"), "PATH="+e.path, "FAKE_LOG="+e.log, "FAKE_DIR="+e.dir,
		"XDG_RUNTIME_DIR="+e.run)
	cmd.Env = append(cmd.Env, extraEnv...)
	// Parallel tests writing executables can make exec fail with ETXTBSY
	// for a moment.
	err := cmd.Start()
	for i := 0; errors.Is(err, syscall.ETXTBSY) && i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
		cmd = exec.Command(cmd.Path, cmd.Args[1:]...)
		cmd.Env = append(withoutEnv(os.Environ(), "TETHER_APP_KEY"), "PATH="+e.path, "FAKE_LOG="+e.log, "FAKE_DIR="+e.dir, "XDG_RUNTIME_DIR="+e.run)
		cmd.Env = append(cmd.Env, extraEnv...)
		err = cmd.Start()
	}
	if err != nil {
		e.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	e.t.Cleanup(func() {
		cmd.Process.Kill()
		<-done
	})
	// Wait until it runs as fake-app, not as the shell starting it.
	e.waitLog("app start native")
	return cmd
}

func (e *env) waitLog(line string) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(e.logLines(), line) {
		if time.Now().After(deadline) {
			e.t.Fatalf("no %q in the log: %q", line, e.logLines())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func running(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	// A zombie hasn't been reaped yet, but it's gone.
	stat, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	fields := strings.Fields(string(stat))
	return len(fields) < 3 || fields[2] != "Z"
}

// TestScriptMoveNative: a copy opened by hand on the remote is reported,
// and with confirmation quit cleanly before the app starts through tether.
func TestScriptMoveNative(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		native := e.openNatively()
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if code := s.wait(t); code != ExitFound || s.out.Found != "native" || !slices.Contains(s.out.FoundPIDs, native.Process.Pid) {
			t.Fatalf("exit = %d, output %+v; want %d, found native PID %d", code, s.out, ExitFound, native.Process.Pid)
		}
		if !running(native.Process.Pid) {
			t.Fatal("the copy was closed without confirmation")
		}

		s = e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, Confirmed: true})
		s.waitFor(t, "pid=")
		if running(native.Process.Pid) {
			t.Error("the copy opened by hand is still running")
		}
		got := e.logLines()
		if i, j := slices.Index(got, "app saved"), slices.Index(got, "app start"); i < 0 || j < i {
			t.Errorf("the copy didn't quit cleanly before the app started: %q", got)
		}
	})
}

// TestScriptMoveBusy: a copy that won't quit is left alone, unless forced.
func TestScriptMoveBusy(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		native := e.openNatively("FAKE_IGNORE_TERM=1")
		a := App{Kind: KindCommand, Argv: []string{"fake-app"}, Confirmed: true, QuitTimeout: time.Second}
		s := e.start(a)
		if code := s.wait(t); code != ExitBusy {
			t.Fatalf("exit = %d; want %d", code, ExitBusy)
		}
		if !running(native.Process.Pid) {
			t.Fatal("the copy was killed without force")
		}
		a.Force = true
		s = e.start(a)
		s.waitFor(t, "pid=")
		if running(native.Process.Pid) {
			t.Error("force didn't kill the copy")
		}
	})
}

// TestScriptMoveNever: move = "never" starts another copy.
func TestScriptMoveNever(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		native := e.openNatively()
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, Move: "never"})
		s.waitFor(t, "pid=")
		if !running(native.Process.Pid) {
			t.Error("the copy opened by hand was closed")
		}
	})
}

// TestScriptMoveFromOtherMachine: an app shown on another machine through
// tether is reported with that machine's name; moving it makes its launch
// script quit it and exit ExitMoved, naming the new owner.
func TestScriptMoveFromOtherMachine(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		first := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, Key: "org.example.App"})
		first.waitFor(t, "pid=")

		other := App{Kind: KindCommand, Argv: []string{"fake-app"}, Key: "org.example.App", Owner: "office", OwnerID: "office-1"}
		s := e.start(other)
		if code := s.wait(t); code != ExitFound || s.out.Found != "other" || s.out.FoundOwner != "home" || len(s.out.FoundPIDs) != 1 {
			t.Fatalf("exit = %d, output %+v; want %d, found other on home", code, s.out, ExitFound)
		}

		other.Confirmed = true
		s = e.start(other)
		s.waitFor(t, "pid=")
		if code := first.wait(t); code != ExitMoved || !first.out.Moved || first.out.MovedTo != "office" {
			t.Errorf("first: exit = %d, output %+v; want %d, moved to office", code, first.out, ExitMoved)
		}
		if !slices.Contains(e.logLines(), "app saved") {
			t.Errorf("the first copy didn't quit cleanly: %q", e.logLines())
		}
		reg, _ := os.ReadFile(filepath.Join(e.run, "tether-apps", "org.example.App"))
		if !strings.Contains(string(reg), "owner=office\n") {
			t.Errorf("registry = %q; want office's entry", reg)
		}
	})
}

// TestScriptMoveOwnLeftover: an instance this machine launched earlier
// (left from an old connection) is taken back without asking.
func TestScriptMoveOwnLeftover(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		first := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		first.waitFor(t, "pid=")
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		s.waitFor(t, "pid=")
		if code := first.wait(t); code != ExitMoved {
			t.Errorf("first: exit = %d; want %d", code, ExitMoved)
		}
	})
}

// TestScriptNative: a native launch runs the app here without waypipe,
// registers it as native, leaves it running when the channel closes, and
// quits it on "stop".
func TestScriptNative(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		a := App{Kind: KindCommand, Argv: []string{"fake-app"}, Native: true, Display: "wayland-9"}
		s := e.start(a)
		s.waitFor(t, "pid=")
		for _, l := range e.logLines() {
			if strings.HasPrefix(l, "waypipe") {
				t.Errorf("waypipe ran: %q", e.logLines())
			}
		}
		e.waitLog("app start")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, _ := os.ReadFile(filepath.Join(e.dir, "app.env")); strings.Contains(string(b), "TETHER_APP_KEY=") {
				break
			}
			time.Sleep(20 * time.Millisecond) // being written
		}
		if env := e.appEnv(); env["WAYLAND_DISPLAY"] != "wayland-9" || env["TETHER_APP_KEY"] != "fake-app" {
			t.Errorf("app env: WAYLAND_DISPLAY=%q TETHER_APP_KEY=%q", env["WAYLAND_DISPLAY"], env["TETHER_APP_KEY"])
		}
		reg, _ := os.ReadFile(filepath.Join(e.run, "tether-apps", "fake-app"))
		if !strings.Contains(string(reg), "backend=native\n") {
			t.Errorf("registry = %q", reg)
		}
		pid := s.out.PID

		// Opening it again here finds it.
		again := e.start(a)
		if code := again.wait(t); code != ExitFound || again.out.Found != "here" {
			t.Errorf("again: exit = %d, output %+v; want found here", code, again.out)
		}

		// Losing the channel leaves it running.
		s.stdin.Close()
		if code := s.wait(t); code != 0 {
			t.Errorf("exit = %d", code)
		}
		time.Sleep(300 * time.Millisecond)
		if !running(pid) {
			t.Fatal("the app ended with the channel")
		}

		// Now it's a copy tether doesn't track: still found, then taken
		// over by a launch from another machine.
		other := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, Owner: "home2", OwnerID: "home-2"})
		if code := other.wait(t); code != ExitFound || other.out.Found != "native" {
			t.Errorf("from another machine: exit = %d, output %+v; want found native", code, other.out)
		}
		syscall.Kill(pid, syscall.SIGTERM)
	})
}

// TestScriptNativeStopAndMove: "stop" quits a native app; another machine
// taking it over makes the script quit it and exit ExitMoved.
func TestScriptNativeStopAndMove(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		a := App{Kind: KindCommand, Argv: []string{"fake-app"}, Native: true}
		s := e.start(a)
		s.waitFor(t, "pid=")
		e.waitLog("app start")
		time.Sleep(300 * time.Millisecond) // its TERM trap is set
		if _, err := s.stdin.Write([]byte(StopLine)); err != nil {
			t.Fatal(err)
		}
		if code := s.wait(t); code != 0 || !slices.Contains(e.logLines(), "app saved") {
			t.Errorf("stop: exit = %d, log %q", code, e.logLines())
		}

		s = e.start(a)
		s.waitFor(t, "pid=")
		other := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, Owner: "home2", OwnerID: "home-2", Confirmed: true})
		other.waitFor(t, "pid=")
		if code := s.wait(t); code != ExitMoved || s.out.MovedTo != "home2" {
			t.Errorf("native: exit = %d, output %+v; want moved to home2", code, s.out)
		}
	})
}

// TestScriptNativeSameMachineID: a native copy registered under this
// machine's own ID (one machine using itself as a remote) is still asked
// about, not taken as a leftover.
func TestScriptNativeSameMachineID(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, Native: true})
		s.waitFor(t, "pid=")
		other := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if code := other.wait(t); code != ExitFound || other.out.Found != "native" {
			t.Errorf("exit = %d, output %+v; want found native", code, other.out)
		}
	})
}

// TestScriptMoveMultilineArgs: without ps, a line within another process's
// argument isn't taken for a process of its own.
func TestScriptMoveMultilineArgs(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		var dirs []string
		for _, d := range filepath.SplitList(e.path) {
			if _, err := os.Stat(filepath.Join(d, "ps")); err != nil {
				dirs = append(dirs, d)
			}
		}
		e.path = strings.Join(dirs, ":")
		run := func(args ...string) *exec.Cmd {
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+e.run)
			if _, err := cmd.StdinPipe(); err != nil { // keeps read waiting
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
			return cmd
		}
		other := run("sleep", "60")
		run("sh", "-c", "read -r x\n"+strconv.Itoa(other.Process.Pid)+" fake-app\n")
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		s.waitFor(t, "pid=")
	})
}
