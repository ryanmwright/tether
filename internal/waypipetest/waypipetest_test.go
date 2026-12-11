package waypipetest

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/waypipe"
)

func TestMain(m *testing.M) {
	RunHelper()
	os.Exit(m.Run())
}

// display makes a stand-in for the local compositor's socket.
func display(t *testing.T) (runtimeDir string) {
	t.Helper()
	rt, err := os.MkdirTemp("", "tether-wp-rt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rt) })
	l, err := net.Listen("unix", filepath.Join(rt, "wayland-0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return rt
}

func startClient(t *testing.T, f *Fake, rt string) *waypipe.Client {
	t.Helper()
	c, err := waypipe.StartClient(context.Background(), waypipe.ClientOptions{
		Socket: filepath.Join(f.Dir, "client.sock"), Display: "wayland-0", RuntimeDir: rt,
		Args: []string{"--compress=lz4", "--title-prefix", "[dev] "},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Stop() })
	return c
}

func TestServerConnectsWhenAppDoes(t *testing.T) {
	f := Install(t)
	rt := display(t)
	c := startClient(t, f, rt)
	if cl := f.Of(KindClient); len(cl) != 1 || cl[0].Display != "wayland-0" {
		t.Fatalf("client records = %+v", cl)
	}

	cmd := exec.Command("waypipe", "--socket", c.Socket, "server", "--", AppName, "--exit", "3", "--after", "200ms")
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+rt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("server: %v: %s", err, out) // exits 0 although the app exits 3
	}
	for _, kind := range []string{KindServer, KindApp, KindAppConnected, KindServerConnect, KindClientAccepted, KindAppExit} {
		if len(f.Of(kind)) != 1 {
			t.Errorf("want one %s record; have %+v", kind, f.Records())
		}
	}
	if app := f.Of(KindApp)[0]; !strings.HasPrefix(app.Env["WAYLAND_DISPLAY"], filepath.Join(rt, "wayland-fake-")) {
		t.Errorf("app's WAYLAND_DISPLAY = %q", app.Env["WAYLAND_DISPLAY"])
	}
}

func TestAppThatDoesntConnect(t *testing.T) {
	f := Install(t)
	rt := display(t)
	c := startClient(t, f, rt)
	cmd := exec.Command("waypipe", "--socket", c.Socket, "server", "--", AppName, "--no-connect")
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+rt)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if n := len(f.Of(KindServerConnect)) + len(f.Of(KindClientAccepted)); n != 0 {
		t.Errorf("connected without the app: %+v", f.Records())
	}
}

func TestOptions(t *testing.T) {
	Install(t)
	if out, err := exec.Command("waypipe", "--version").Output(); err != nil || !strings.Contains(string(out), Version) {
		t.Errorf("--version: %q, %v", out, err)
	}
	err := exec.Command("waypipe", "--no-such-option", "server", "--", "true").Run()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
		t.Errorf("unknown option: %v", err)
	}
}

// TestLaunchScript runs the real launch script against the fakes: the app
// shows through the client, and closing the channel quits it.
func TestLaunchScript(t *testing.T) {
	f := Install(t)
	rt := display(t)
	c := startClient(t, f, rt)
	remoteRT := t.TempDir()
	a := waypipe.App{
		Kind: waypipe.KindCommand, Argv: []string{AppName}, Key: "org.example.fake", DBus: "session",
		WaypipeArgs: []string{"--compress=lz4"}, Socket: c.Socket, Owner: "home", OwnerID: "home-1",
	}
	cmd := exec.Command("sh", "-c", a.Command())
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+remoteRT, "HOME="+t.TempDir())
	cmd.Stderr = os.Stderr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	var out waypipe.Output
	for out.PID == 0 && sc.Scan() {
		out.ParseLine(sc.Text())
	}
	if out.Key != "org.example.fake" || out.PID == 0 {
		t.Fatalf("output = %+v", out)
	}
	f.WaitFor(t, KindClientAccepted, 1, 5*time.Second)

	stdin.Close()
	go io.Copy(io.Discard, stdout)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		cmd.Process.Kill()
		t.Fatal("script didn't exit after EOF")
	}
	if len(f.Of(KindAppTerm)) != 1 {
		t.Errorf("app wasn't asked to quit: %+v", f.Records())
	}
	if entries, _ := os.ReadDir(filepath.Join(remoteRT, "tether-apps")); len(entries) != 0 {
		t.Errorf("registry not cleaned up: %v", entries)
	}
}
