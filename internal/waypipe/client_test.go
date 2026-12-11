package waypipe

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// listen makes a Unix socket at path, standing in for a Wayland display.
func listen(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
}

func TestResolveDisplay(t *testing.T) {
	rt := t.TempDir()
	listen(t, filepath.Join(rt, "wayland-1"))
	listen(t, filepath.Join(rt, "wayland-0"))
	os.WriteFile(filepath.Join(rt, "wayland-0.lock"), nil, 0o600)
	abs := filepath.Join(t.TempDir(), "my-display")
	listen(t, abs)

	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	for _, tc := range []struct {
		name, caller, own, want, err string
	}{
		{"caller's first", "wayland-0", "wayland-1", "wayland-0", ""},
		{"absolute path", abs, "", abs, ""},
		{"caller's missing", "wayland-9", "wayland-1", "", "wayland-9 not found"},
		{"daemon's own", "", "wayland-1", "wayland-1", ""},
		{"daemon's stale, scan", "", "wayland-9", "wayland-0", ""},
		{"scan", "", "", "wayland-0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WAYLAND_DISPLAY", tc.own)
			got, err := ResolveDisplay(tc.caller, rt)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	t.Setenv("WAYLAND_DISPLAY", "")
	if _, err := ResolveDisplay("", t.TempDir()); err == nil {
		t.Error("found a display in an empty runtime dir")
	}
}

func contains(s, sub string) bool { return len(sub) == 0 || (len(s) >= len(sub) && index(s, sub) >= 0) }

func index(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// realWaypipe finds a waypipe to test the client with.
func realWaypipe(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("waypipe"); err == nil {
		return p
	}
	if m, _ := filepath.Glob("/nix/store/*-waypipe-*/bin/waypipe"); len(m) > 0 {
		return m[0]
	}
	t.Skip("waypipe not found")
	return ""
}

func TestClient(t *testing.T) {
	bin := realWaypipe(t)
	rt := t.TempDir()
	listen(t, filepath.Join(rt, "wayland-0"))
	sock := filepath.Join(t.TempDir(), "tether", "waypipe-host.sock")
	os.MkdirAll(filepath.Dir(sock), 0o700)
	listen(t, sock) // left over from a crash: StartClient replaces it
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	c, err := StartClient(context.Background(), ClientOptions{
		Binary: bin, Socket: sock, Display: "wayland-0", RuntimeDir: rt,
		Args: []string{"--compress=lz4", "--title-prefix", "[host] "},
	}, log)
	if err != nil {
		t.Fatal(err)
	}
	if !isSocket(sock) {
		t.Fatal("client isn't listening")
	}
	// A server can connect.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := c.Stop(); err != nil {
		t.Error(err)
	}
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("Done not closed after Stop")
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Error("socket left behind")
	}
}

func TestClientErrors(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sock := filepath.Join(t.TempDir(), "w.sock")
	if _, err := StartClient(context.Background(), ClientOptions{Binary: "no-such-waypipe", Socket: sock, Display: "wayland-0"}, log); err == nil ||
		!strings.Contains(err.Error(), "not found locally") {
		t.Errorf("missing binary: %v", err)
	}
	bin := realWaypipe(t)
	if _, err := StartClient(context.Background(), ClientOptions{Binary: bin, Socket: sock}, log); err == nil {
		t.Error("started without a display")
	}
	os.WriteFile(sock, []byte("not a socket"), 0o600)
	if _, err := StartClient(context.Background(), ClientOptions{Binary: bin, Socket: sock, Display: "wayland-0"}, log); err == nil ||
		!strings.Contains(err.Error(), "isn't a socket") {
		t.Errorf("file in the way: %v", err)
	}
	// A client that exits at once reports why.
	if _, err := StartClient(context.Background(), ClientOptions{Binary: bin, Socket: filepath.Join(t.TempDir(), "s.sock"),
		Display: "wayland-0", Args: []string{"--no-such-option"}}, log); err == nil {
		t.Error("bad option: no error")
	}
}
