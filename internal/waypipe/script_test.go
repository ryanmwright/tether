package waypipe

import (
	"bufio"
	"errors"
	"io"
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

func TestScriptPrelude(t *testing.T) {
	s := App{
		Kind:        KindCommand,
		Argv:        []string{"kate", "it's a file"},
		Env:         map[string]string{"B": "two words", "A": "$HOME"},
		DBus:        "session",
		NoPortal:    true,
		Quit:        []string{"qdbus", "org.kde.kate", "/MainApplication", "quit"},
		QuitTimeout: 1500 * time.Millisecond,
		WaypipeArgs: []string{"--compress=lz4", "--video=h264,hw"},
		Socket:      "/run/user/1000/tether-waypipe-x.sock",
		Owner:       "home",
		OwnerID:     "home-abc",
	}.Script()
	for _, want := range []string{
		"kind='command'\n",
		"dbus='session'\n",
		"portal='none'\n",
		"quit_timeout='2'\n", // rounded up
		"env_names='A B'\n",
		`waypipe_args=''"'"'--compress=lz4'"'"' '"'"'--video=h264,hw'"'"''` + "\n",
		"\texport A='$HOME'\n\texport B='two words'\n",
		"has_quit='1'\n",
		"quit_cmd() {\n\t'qdbus' 'org.kde.kate' '/MainApplication' 'quit'\n}\n",
		`set -- 'kate' 'it'"'"'s a file'` + "\n",
		"socket='/run/user/1000/tether-waypipe-x.sock'\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	// The profile comes first, so it can't override the settings.
	if strings.Index(s, ". \"$f\"") > strings.Index(s, "kind=") {
		t.Error("profile is sourced after the prelude")
	}
	d := App{Kind: KindFlatpak, Target: "org.gnome.Meld"}.Script()
	for _, want := range []string{"dbus='isolated'\n", "portal='auto'\n", "quit_timeout='10'\n", "has_quit=''\n", "set -- \n"} {
		if !strings.Contains(d, want) {
			t.Errorf("defaults: script lacks %q", want)
		}
	}
}

func TestParseOutput(t *testing.T) {
	var o Output
	for _, l := range []string{"key=org.kde.kate", "pid=42", "some app output", "app_exit=7", "moved=1", "moved_to=office", "found=other", "found_owner=home", "found_pids=12 34"} {
		o.ParseLine(l)
	}
	if o.Key != "org.kde.kate" || o.PID != 42 || o.AppExit == nil || *o.AppExit != 7 || !o.Moved || o.MovedTo != "office" ||
		o.Found != "other" || o.FoundOwner != "home" || !slices.Equal(o.FoundPIDs, []int{12, 34}) {
		t.Errorf("output = %+v", o)
	}
}

func TestSocketScript(t *testing.T) {
	rt := t.TempDir()
	stale := filepath.Join(rt, "tether-waypipe-me.sock")
	os.WriteFile(stale, nil, 0o600)
	cmd := exec.Command("sh", "-c", SocketCommand("me"))
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+rt)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseSocket(string(out))
	if err != nil || s != stale {
		t.Errorf("socket = %q, %v", s, err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale socket left behind")
	}
}

// --- running the script --------------------------------------------------

// shells are the sh implementations to run the script under: the remote
// may be Debian (dash) or NixOS (bash), or something smaller.
func shells(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	if p, err := exec.LookPath("bash"); err == nil {
		found["bash"] = p
	}
	for name, glob := range map[string]string{"dash": "/nix/store/*-dash-*/bin/dash", "busybox": "/nix/store/*-busybox-*/bin/busybox"} {
		if p, err := exec.LookPath(name); err == nil {
			found[name] = p
		} else if m, _ := filepath.Glob(glob); len(m) > 0 {
			found[name] = m[0]
		}
	}
	return found
}

// env is a fake remote for the launch script.
type env struct {
	t    *testing.T
	dir  string
	bin  string // fakes, first on PATH
	run  string // XDG_RUNTIME_DIR
	log  string // what the fakes did, in order
	path string
}

const fakeWaypipe = `#!/bin/sh
{ printf waypipe; for a; do [ "$a" = -- ] && break; printf " %s" "$a"; done; echo; } >>"$FAKE_LOG"
sat=
while [ $# -gt 0 ] && [ "$1" != -- ]; do
	# --xwls: run xwayland-satellite, from PATH, as the real one does
	[ "$1" = --xwls ] && { xwayland-satellite & sat=$!; }
	shift
done
shift
trap 'echo "waypipe TERM" >>"$FAKE_LOG"; [ -z "$sat" ] || kill $sat; exit 143' TERM
"$@" &
child=$!
while :; do wait $child; kill -0 $child 2>/dev/null || break; done
# Services of the app's bus (the portal) keep connections to the display
# open, and the real waypipe waits for them.
while [ -f "$FAKE_DIR/bus.pid" ] && kill -0 "$(cat "$FAKE_DIR/bus.pid")" 2>/dev/null; do sleep 0.1; done
[ -z "$sat" ] || kill $sat
exit 0
`

// fakeSatellite stands in for xwayland-satellite: it logs that it ran and
// waits, with no processes of its own (they would count as the app's in a
// scope), until it's killed.
const fakeSatellite = `#!/bin/sh
echo "satellite start" >>"$FAKE_LOG"
f=$FAKE_DIR/satellite.$$
mkfifo "$f" && exec 3<>"$f"
rm -f "$f"
read -r x <&3
`

// fakeApp logs its args and environment, quits (slowly) on SIGTERM unless
// FAKE_IGNORE_TERM is set, quits when $FAKE_DIR/quit appears, and exits
// with FAKE_EXIT after FAKE_RUN_FOR tenths of a second if that's set. With
// FAKE_DAEMONIZE set it runs again in the background, in a session of its
// own, and exits 0 at once, as Kate does.
const fakeApp = `#!/bin/sh
if [ -n "$FAKE_DAEMONIZE" ]; then
	echo "app detach" >>"$FAKE_LOG"
	FAKE_DAEMONIZE= setsid "$0" "$@" </dev/null >/dev/null 2>&1 &
	exit 0
fi
echo "app start $*" >>"$FAKE_LOG"
env >"$FAKE_DIR/app.env"
if [ -n "$FAKE_IGNORE_TERM" ]; then trap '' TERM
else trap 'echo "app TERM" >>"$FAKE_LOG"; sleep 0.3; echo "app saved" >>"$FAKE_LOG"; exit 0' TERM
fi
n=0
while :; do
	[ -e "$FAKE_DIR/quit" ] && { echo "app quit" >>"$FAKE_LOG"; exit 0; }
	[ -n "$FAKE_RUN_FOR" ] && [ "$n" -ge "$FAKE_RUN_FOR" ] && exit "${FAKE_EXIT:-0}"
	sleep 0.1
	n=$((n + 1))
done
`

// fakeDBusDaemon "forks" a bus, a sleep, and prints its address and PID as
// dbus-daemon --fork --print-address=1 --print-pid=1 does. The PID also
// goes to $FAKE_DIR/bus.pid.
const fakeDBusDaemon = `#!/bin/sh
sleep 1000 </dev/null >/dev/null 2>&1 &
echo $! >"$FAKE_DIR/bus.pid"
echo unix:path=/fake/private-bus
echo $!
`

const fakeFlatpak = `#!/bin/sh
case $1 in
info) [ "$2" = org.example.App ] ;;
run) echo "flatpak $*" >>"$FAKE_LOG"; exec fake-app "$@" ;;
ps) ;;
*) exit 1 ;;
esac
`

func newEnv(t *testing.T, sh string) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{t: t, dir: dir, bin: filepath.Join(dir, "bin"), run: filepath.Join(dir, "run"), log: filepath.Join(dir, "log")}
	for _, d := range []string{e.bin, e.run, filepath.Join(dir, "home")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.write("waypipe", fakeWaypipe)
	e.write("fake-app", fakeApp)
	e.write("dbus-daemon", fakeDBusDaemon)
	e.write("flatpak", fakeFlatpak)
	// No laptop to keep awake here.
	e.write("systemd-inhibit", "#!/bin/sh\nexit 0\n")
	os.Symlink(sh, filepath.Join(e.bin, "sh")) // busybox picks the applet by name
	e.path = e.bin + ":" + os.Getenv("PATH")
	return e
}

func (e *env) write(name, content string) {
	if err := os.WriteFile(filepath.Join(e.bin, name), []byte(content), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

// started is a launch script running under the fake remote.
type started struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string
	out   Output

	exited chan struct{}
	err    error // from Wait, once exited is closed
}

func (e *env) start(a App, extraEnv ...string) *started {
	e.t.Helper()
	if a.Socket == "" {
		a.Socket = filepath.Join(e.run, "tether-waypipe-test.sock")
	}
	if a.OwnerID == "" {
		a.Owner, a.OwnerID = "home", "home-1234"
	}
	cmd := exec.Command(filepath.Join(e.bin, "sh"), "-c", a.Command())
	cmd.Env = append(withoutEnv(os.Environ(), "DBUS_SESSION_BUS_ADDRESS", "DISPLAY", "WAYLAND_DISPLAY"),
		"PATH="+e.path, "HOME="+filepath.Join(e.dir, "home"), "XDG_RUNTIME_DIR="+e.run,
		"XDG_DATA_HOME="+filepath.Join(e.dir, "data"), "XDG_DATA_DIRS="+filepath.Join(e.dir, "sysdata"),
		"FAKE_LOG="+e.log, "FAKE_DIR="+e.dir)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stderr = testWriter{e.t}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		e.t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		e.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	s := &started{cmd: cmd, stdin: stdin, lines: make(chan string, 100), exited: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, 4<<20) // icon_b64 lines
		for sc.Scan() {
			s.lines <- sc.Text()
		}
		close(s.lines)
		s.err = cmd.Wait()
		close(s.exited)
	}()
	e.t.Cleanup(func() {
		// Let the script stop its app, as it would when the channel closes;
		// a kill would leave the app running.
		stdin.Close()
		go func() {
			for range s.lines {
			}
		}()
		select {
		case <-s.exited:
		case <-time.After(20 * time.Second):
			cmd.Process.Kill()
		}
	})
	return s
}

// waitFor reads the script's output until a line starting with prefix.
func (s *started) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case l, ok := <-s.lines:
			if !ok {
				t.Fatalf("script ended before printing %s", prefix)
			}
			s.out.ParseLine(l)
			if strings.HasPrefix(l, prefix) {
				return l
			}
		case <-timeout:
			t.Fatalf("no %s line", prefix)
		}
	}
}

// wait waits for the script to exit and returns its status.
func (s *started) wait(t *testing.T) int {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case l, ok := <-s.lines:
			if ok {
				s.out.ParseLine(l)
				continue
			}
		case <-timeout:
			t.Fatalf("script didn't exit; output so far %+v", s.out)
		}
		break
	}
	<-s.exited
	var ee *exec.ExitError
	if errors.As(s.err, &ee) {
		return ee.ExitCode()
	}
	if s.err != nil {
		t.Fatal(s.err)
	}
	return 0
}

func (e *env) logLines() []string {
	data, _ := os.ReadFile(e.log)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (e *env) appEnv() map[string]string {
	data, err := os.ReadFile(filepath.Join(e.dir, "app.env"))
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]string{}
	for line := range strings.Lines(string(data)) {
		k, v, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		m[k] = v
	}
	return m
}

// instanceFiles lists what the script left in the registry directory.
func (e *env) instanceFiles() []string {
	entries, _ := os.ReadDir(filepath.Join(e.run, "tether-apps"))
	var names []string
	for _, de := range entries {
		names = append(names, de.Name())
	}
	return names
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("script stderr: %s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func forEachShell(t *testing.T, f func(t *testing.T, e *env)) {
	for name, sh := range shells(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f(t, newEnv(t, sh))
		})
	}
}

func TestScriptEOFQuitsAppBeforeWaypipe(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app", "a b"}, Key: "org.example.fake",
			Env: map[string]string{"MY_VAR": "it's"}, NoPortal: true, WaypipeArgs: []string{"--compress=lz4"}})
		if l := s.waitFor(t, "key="); l != "key=org.example.fake" {
			t.Errorf("key line = %q", l)
		}
		s.waitFor(t, "pid=")
		reg, err := os.ReadFile(filepath.Join(e.run, "tether-apps", "org.example.fake"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"app_pid=" + strconv.Itoa(s.out.PID), "owner=home\n", "owner_id=home-1234\n", "backend=waypipe\n"} {
			if !strings.Contains(string(reg), want) {
				t.Errorf("registry entry lacks %q:\n%s", want, reg)
			}
		}

		env := e.appEnv()
		for k, want := range map[string]string{
			"QT_QPA_PLATFORM": "wayland", "GDK_BACKEND": "wayland", "ELECTRON_OZONE_PLATFORM_HINT": "wayland",
			"MY_VAR": "it's", "GTK_USE_PORTAL": "0", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/fake/private-bus",
		} {
			if env[k] != want {
				t.Errorf("app env %s = %q, want %q", k, env[k], want)
			}
		}
		if _, ok := env["DISPLAY"]; ok {
			t.Error("DISPLAY is set for the app")
		}

		s.stdin.Close() // the channel closes
		s.wait(t)
		got := e.logLines()
		want := []string{"app start a b", "app TERM", "app saved"} // waypipe then exits by itself, with the app
		if want := "waypipe --compress=lz4 --socket " + filepath.Join(e.run, "tether-waypipe-test.sock") + " server"; got[0] != want {
			t.Errorf("waypipe args = %q", got[0])
		}
		if !slices.Equal(got[1:4], want) || (len(got) > 4 && got[4] != "waypipe TERM") {
			t.Errorf("log = %q, want %q (and maybe waypipe TERM after)", got[1:], want)
		}
		if f := e.instanceFiles(); len(f) != 0 {
			t.Errorf("left in the registry: %q", f)
		}
		e.busGone(t)
	})
}

func TestScriptQuitTimeout(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, DBus: "session", QuitTimeout: time.Second},
			"FAKE_IGNORE_TERM=1")
		s.waitFor(t, "pid=")
		start := time.Now()
		s.stdin.Close()
		s.wait(t)
		if d := time.Since(start); d < time.Second {
			t.Errorf("waypipe stopped after %v, before the quit timeout", d)
		}
		if got := e.logLines(); got[len(got)-1] != "waypipe TERM" {
			t.Errorf("log = %q", got)
		}
		if f := e.instanceFiles(); len(f) != 0 {
			t.Errorf("left in the registry: %q", f)
		}
	})
}

func TestScriptQuitOverride(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"},
			Quit: []string{"sh", "-c", `echo "quit $DBUS_SESSION_BUS_ADDRESS" >>"$FAKE_LOG"; touch "$FAKE_DIR/quit"`}})
		s.waitFor(t, "pid=")
		s.stdin.Close()
		s.wait(t)
		got := e.logLines()
		if want := []string{"app start ", "quit unix:path=/fake/private-bus", "app quit"}; !slices.Equal(got[1:4], want) {
			t.Errorf("log = %q, want %q after waypipe", got, want)
		}
	})
}

// busGone checks that the isolated app's bus was stopped.
func (e *env) busGone(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.dir, "bus.pid"))
	if err != nil {
		t.Fatal("no bus was started:", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if !waitGone(pid, 3*time.Second) {
		t.Errorf("the app's bus (PID %d) is still running", pid)
	}
}

func waitGone(pid int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
	}
	return false
}

func TestScriptStopWaitsForApp(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		// The app takes longer than its quit timeout, as when it asks
		// whether to save.
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, QuitTimeout: time.Second}, "FAKE_IGNORE_TERM=1")
		s.waitFor(t, "pid=")
		io.WriteString(s.stdin, StopLine)
		select {
		case <-s.exited:
			t.Fatal("the script stopped waypipe before the app quit")
		case <-time.After(2 * time.Second):
		}
		os.WriteFile(filepath.Join(e.dir, "quit"), nil, 0o644) // the user answers
		if code := s.wait(t); code != 0 {
			t.Errorf("exit = %d", code)
		}
		if got := e.logLines(); !slices.Contains(got, "app quit") || slices.Contains(got, "waypipe TERM") && slices.Index(got, "waypipe TERM") < slices.Index(got, "app quit") {
			t.Errorf("log = %q; want the app to quit before waypipe is stopped", got)
		}
		e.busGone(t)
	})
}

func TestScriptStopThenEOF(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, QuitTimeout: time.Second}, "FAKE_IGNORE_TERM=1")
		s.waitFor(t, "pid=")
		io.WriteString(s.stdin, StopLine)
		time.Sleep(1500 * time.Millisecond)
		start := time.Now()
		s.stdin.Close() // the connection goes while the app is still quitting
		s.wait(t)
		if d := time.Since(start); d < time.Second || d > 8*time.Second {
			t.Errorf("the script ended %v after EOF; want the quit timeout (1s) plus waypipe's stop", d)
		}
		if got := e.logLines(); got[len(got)-1] != "waypipe TERM" {
			t.Errorf("log = %q", got)
		}
		if f := e.instanceFiles(); len(f) != 0 {
			t.Errorf("left in the registry: %q", f)
		}
	})
}

// TestScriptUserSystemd runs apps in scope units of the real user systemd,
// in the real runtime directory, so set TETHER_TEST_USER_SYSTEMD=1 only
// where that's fine (a test VM).
func TestScriptUserSystemd(t *testing.T) {
	if os.Getenv("TETHER_TEST_USER_SYSTEMD") == "" {
		t.Skip("set TETHER_TEST_USER_SYSTEMD=1 to run apps in user systemd scopes")
	}
	rt := "/run/user/" + strconv.Itoa(os.Getuid())
	for name, sh := range shells(t) {
		newSDEnv := func(t *testing.T) *env {
			e := newEnv(t, sh)
			e.run = rt // where systemctl --user finds the manager
			return e
		}
		app := App{Kind: KindCommand, Argv: []string{"fake-app"}, Key: "tether-test-" + name}
		t.Run(name+"/detached app is tracked", func(t *testing.T) {
			e := newSDEnv(t)
			s := e.start(app, "FAKE_DAEMONIZE=1")
			s.waitFor(t, "pid=")
			select {
			case <-s.exited:
				t.Fatal("the script ended when the app detached")
			case <-time.After(1500 * time.Millisecond):
			}
			if got := e.logLines(); !slices.ContainsFunc(got, func(l string) bool { return strings.HasPrefix(l, "app start") }) {
				t.Fatalf("the detached app didn't start: %q", got)
			}
			s.stdin.Close()
			s.wait(t)
			if got := e.logLines(); !slices.Contains(got, "app saved") {
				t.Errorf("the detached app wasn't quit cleanly: %q", got)
			}
			e.busGone(t)
			for _, f := range e.instanceFiles() {
				if strings.HasPrefix(f, app.Key) {
					t.Errorf("left in the registry: %q", f)
				}
			}
		})
		t.Run(name+"/detached app quits", func(t *testing.T) {
			e := newSDEnv(t)
			s := e.start(app, "FAKE_DAEMONIZE=1")
			s.waitFor(t, "pid=")
			time.Sleep(time.Second)
			os.WriteFile(filepath.Join(e.dir, "quit"), nil, 0o644)
			if code := s.wait(t); code != 0 {
				t.Errorf("exit = %d", code)
			}
			if got := e.logLines(); !slices.Contains(got, "app quit") {
				t.Errorf("log = %q", got)
			}
			e.busGone(t)
		})
		// xwayland-satellite runs in the app's scope, under waypipe, until
		// waypipe ends: it mustn't count as the app still running.
		t.Run(name+"/x11 app ends", func(t *testing.T) {
			e := newSDEnv(t)
			e.write("xwayland-satellite", fakeSatellite)
			x11 := app
			x11.X11 = true
			s := e.start(x11, "FAKE_RUN_FOR=10")
			s.waitFor(t, "pid=")
			begin := time.Now()
			if code := s.wait(t); code != 0 {
				t.Errorf("exit = %d", code)
			}
			if d := time.Since(begin); d > 8*time.Second {
				t.Errorf("the script took %v to end with the app", d)
			}
			if got := e.logLines(); !slices.Contains(got, "satellite start") {
				t.Errorf("no satellite: %q", got)
			}
		})
	}
}

func TestScriptMovedByUSR1(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}})
		if l := s.waitFor(t, "key="); l != "key=fake-app" {
			t.Errorf("key line = %q", l)
		}
		s.waitFor(t, "pid=")
		reg, err := os.ReadFile(filepath.Join(e.run, "tether-apps", "fake-app"))
		if err != nil {
			t.Fatal(err)
		}
		var scriptPID int
		for line := range strings.Lines(string(reg)) {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "script_pid="); ok {
				scriptPID, _ = strconv.Atoi(v)
			}
		}
		if err := syscall.Kill(scriptPID, syscall.SIGUSR1); err != nil {
			t.Fatal(err)
		}
		if code := s.wait(t); code != ExitMoved || !s.out.Moved {
			t.Errorf("exit = %d, output %+v; want %d and moved", code, s.out, ExitMoved)
		}
		if got := e.logLines(); !slices.Contains(got, "app saved") {
			t.Errorf("app didn't quit cleanly: %q", got)
		}
		if f := e.instanceFiles(); len(f) != 0 {
			t.Errorf("left in the registry: %q", f)
		}
	})
}

func TestScriptAppExitStatus(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}}, "FAKE_RUN_FOR=2", "FAKE_EXIT=7")
		if code := s.wait(t); code != 7 || s.out.AppExit == nil || *s.out.AppExit != 7 {
			t.Errorf("exit = %d, output %+v; want 7", code, s.out)
		}
		if f := e.instanceFiles(); len(f) != 0 {
			t.Errorf("left in the registry: %q", f)
		}
	})
}

func TestScriptErrors(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		for _, tc := range []struct {
			name string
			app  App
			want int
		}{
			{"missing command", App{Kind: KindCommand, Argv: []string{"no-such-app"}}, ExitNotFound},
			{"missing desktop entry", App{Kind: KindDesktopEntry, Target: "nope"}, ExitNotFound},
			{"missing flatpak", App{Kind: KindFlatpak, Target: "org.example.Missing"}, ExitNotFound},
		} {
			if code := e.start(tc.app).wait(t); code != tc.want {
				t.Errorf("%s: exit = %d, want %d", tc.name, code, tc.want)
			}
		}
		if _, err := exec.LookPath("waypipe"); err == nil {
			t.Log("skipping missing waypipe: a real one is on PATH")
			return
		}
		os.Remove(filepath.Join(e.bin, "waypipe"))
		if code := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}}).wait(t); code != ExitMissing {
			t.Errorf("missing waypipe: exit = %d, want %d", code, ExitMissing)
		}
	})
}

func TestScriptDesktopEntry(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		// Toolbox puts the IDE under a path with spaces on some setups.
		ide := filepath.Join(e.dir, "Tool box", "datagrip.sh")
		os.MkdirAll(filepath.Dir(ide), 0o755)
		os.Symlink(filepath.Join(e.bin, "fake-app"), ide)
		apps := filepath.Join(e.dir, "sysdata", "applications")
		os.MkdirAll(apps, 0o755)
		os.WriteFile(filepath.Join(apps, "jetbrains-datagrip-abc.desktop"), []byte(
			"[Desktop Entry]\nName=DataGrip\nExec=\""+ide+"\" --flag %u\nStartupWMClass=jetbrains-datagrip\n"), 0o644)
		s := e.start(App{Kind: KindDesktopEntry, Target: "jetbrains-datagrip-abc", Argv: []string{"~/proj"}})
		if l := s.waitFor(t, "key="); l != "key=jetbrains-datagrip" {
			t.Errorf("key line = %q", l)
		}
		s.waitFor(t, "pid=")
		s.stdin.Close()
		s.wait(t)
		if got := e.logLines(); got[1] != "app start --flag ~/proj" {
			t.Errorf("log = %q", got)
		}
	})
}

func TestScriptFlatpak(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		s := e.start(App{Kind: KindFlatpak, Target: "org.example.App", Argv: []string{"--new"},
			Env: map[string]string{"MY_VAR": "1"}})
		if l := s.waitFor(t, "key="); l != "key=org.example.App" {
			t.Errorf("key line = %q", l)
		}
		s.waitFor(t, "pid=")
		s.stdin.Close()
		s.wait(t)
		var run string
		for _, l := range e.logLines() {
			if strings.HasPrefix(l, "flatpak ") {
				run = l
			}
		}
		for _, want := range []string{"flatpak run --socket=wayland ", "--env=MY_VAR=1 ", "--env=QT_QPA_PLATFORM=wayland ", " org.example.App --new"} {
			if !strings.Contains(run, want) {
				t.Errorf("flatpak call %q lacks %q", run, want)
			}
		}
	})
}

// TestScriptX11: x11 runs waypipe with --xwls, with xwayland-satellite on
// PATH even where only find_tool finds it, and gives a Flatpak the X11
// socket. Without xwayland-satellite, the launch fails as a missing tool.
func TestScriptX11(t *testing.T) {
	forEachShell(t, func(t *testing.T, e *env) {
		if code := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, X11: true}).wait(t); code != ExitMissing {
			t.Errorf("no xwayland-satellite: exit = %d, want %d", code, ExitMissing)
		}

		// In the Nix profile, which a non-interactive session may not
		// have on PATH.
		nixBin := filepath.Join(e.dir, "home", ".nix-profile", "bin")
		os.MkdirAll(nixBin, 0o755)
		os.WriteFile(filepath.Join(nixBin, "xwayland-satellite"), []byte(fakeSatellite), 0o755)
		os.Remove(e.log)
		s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app"}, X11: true, WaypipeArgs: []string{"--compress=lz4"}})
		s.waitFor(t, "pid=")
		s.stdin.Close()
		s.wait(t)
		got := e.logLines()
		if !slices.Contains(got, "waypipe --compress=lz4 --xwls --socket "+filepath.Join(e.run, "tether-waypipe-test.sock")+" server") {
			t.Errorf("waypipe wasn't run with --xwls: %q", got)
		}
		if !slices.Contains(got, "satellite start") {
			t.Errorf("waypipe couldn't run xwayland-satellite from PATH: %q", got)
		}

		os.Remove(e.log)
		s = e.start(App{Kind: KindFlatpak, Target: "org.example.App", X11: true})
		s.waitFor(t, "pid=")
		s.stdin.Close()
		s.wait(t)
		if got := e.logLines(); !slices.ContainsFunc(got, func(l string) bool { return strings.HasPrefix(l, "flatpak run --socket=wayland --socket=x11 ") }) {
			t.Errorf("flatpak without the X11 socket: %q", got)
		}

		// Native apps use this machine's own X server, if any.
		if strings.Contains(App{Kind: KindCommand, Argv: []string{"x"}, X11: true, Native: true}.Script(), "x11='1'") {
			t.Error("x11 set for a native app")
		}
	})
}

// TestScriptRealWaypipe runs the script with the real waypipe server, to
// check that it takes the options the script gives it. The fake app never
// connects to Wayland, so no client or compositor is needed.
func TestScriptRealWaypipe(t *testing.T) {
	bin := realWaypipe(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	e := newEnv(t, sh)
	os.Remove(filepath.Join(e.bin, "waypipe"))
	os.Symlink(bin, filepath.Join(e.bin, "waypipe"))
	s := e.start(App{Kind: KindCommand, Argv: []string{"fake-app", "x"}, Key: "org.example.fake",
		WaypipeArgs: []string{"--compress=lz4", "--title-prefix", "[host] "}})
	s.waitFor(t, "pid=")
	if env := e.appEnv(); env["WAYLAND_DISPLAY"] == "" {
		t.Error("waypipe server didn't set WAYLAND_DISPLAY for the app")
	}
	s.stdin.Close()
	s.wait(t)
	if got := e.logLines(); !slices.Equal(got, []string{"app start x", "app TERM", "app saved"}) {
		t.Errorf("log = %q", got)
	}
	if f := e.instanceFiles(); len(f) != 0 {
		t.Errorf("left in the registry: %q", f)
	}
}
