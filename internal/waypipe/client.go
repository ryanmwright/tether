// Package waypipe runs remote Wayland apps as local windows: a local
// `waypipe client` per host, and a launch script that runs each app under
// `waypipe server` on the remote, over a socket forwarded on the host's
// ControlMaster. See docs/design/waypipe-apps.md.
package waypipe

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ryanmwright/tether/internal/linelog"
)

const (
	readyTimeout = 5 * time.Second
	stopTimeout  = 3 * time.Second
)

// ClientOptions say how to run the local client.
type ClientOptions struct {
	Binary     string   // default "waypipe"
	Socket     string   // where to listen: the local end of the forward
	Display    string   // WAYLAND_DISPLAY to show windows on (see ResolveDisplay)
	RuntimeDir string   // XDG_RUNTIME_DIR for a relative Display
	Args       []string // waypipe options, e.g. --compress and --title-prefix
}

// Client is a running `waypipe client`. One client serves every app on a
// host.
type Client struct {
	Socket  string
	Display string

	cmd  *exec.Cmd
	done chan struct{}
	once sync.Once
	err  error
}

// StartClient starts the client and returns once it listens on its socket.
func StartClient(ctx context.Context, o ClientOptions, log *slog.Logger) (*Client, error) {
	bin := o.Binary
	if bin == "" {
		bin = "waypipe"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("%s not found locally; install waypipe", bin)
	}
	if o.Display == "" {
		return nil, errors.New("no Wayland display to show apps on")
	}
	if err := os.MkdirAll(filepath.Dir(o.Socket), 0o700); err != nil {
		return nil, err
	}
	if err := removeSocket(o.Socket); err != nil {
		return nil, err
	}
	args := append(slices.Clone(o.Args), "--socket", o.Socket, "client")
	cmd := exec.Command(path, args...)
	cmd.Env = append(withoutEnv(os.Environ(), "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "XDG_RUNTIME_DIR"),
		"WAYLAND_DISPLAY="+o.Display)
	if o.RuntimeDir != "" {
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+o.RuntimeDir)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	out := linelog.New(log, "waypipe client output")
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Client{Socket: o.Socket, Display: o.Display, cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		removeSocket(o.Socket)
		switch {
		case out.Last() != "":
			err = errors.New(out.Last())
		case err != nil:
			err = fmt.Errorf("waypipe client exited: %w", err)
		default:
			err = errors.New("waypipe client exited")
		}
		c.finish(err)
	}()
	if err := c.waitReady(ctx); err != nil {
		c.Stop()
		return nil, err
	}
	return c, nil
}

func (c *Client) finish(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
	})
}

func (c *Client) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if fi, err := os.Stat(c.Socket); err == nil && fi.Mode().Type() == fs.ModeSocket {
			return nil
		}
		select {
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return fmt.Errorf("waypipe client not ready: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// Done is closed when the client exits, whether stopped or failed.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err says why the client exited. Only valid after Done is closed.
func (c *Client) Err() error { return c.err }

// Stop ends the client, killing it if it doesn't exit in time, and removes
// its socket. Windows of apps still running close.
func (c *Client) Stop() error {
	c.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-c.done:
		return nil
	case <-time.After(stopTimeout):
	}
	c.cmd.Process.Kill()
	<-c.done
	return errors.New("waypipe client didn't exit; killed it")
}

// removeSocket removes a socket left at path, and nothing else.
func removeSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s exists and isn't a socket", path)
	}
	return os.Remove(path)
}

func withoutEnv(env []string, names ...string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(names, name)
	})
}

// ResolveDisplay picks the Wayland display to show apps on: the caller's
// (passed in the RPC), then the daemon's own WAYLAND_DISPLAY, then the first
// wayland-* socket in runtimeDir. It returns the display as given and
// checks that its socket exists.
func ResolveDisplay(fromCaller, runtimeDir string) (string, error) {
	if runtimeDir == "" {
		runtimeDir = os.Getenv("XDG_RUNTIME_DIR")
	}
	if fromCaller != "" {
		// The caller asked for this display: don't show apps on another.
		if !isSocket(displayPath(fromCaller, runtimeDir)) {
			return "", fmt.Errorf("Wayland display %s not found", displayPath(fromCaller, runtimeDir))
		}
		return fromCaller, nil
	}
	// The daemon's own may be left over from an earlier login.
	if d := os.Getenv("WAYLAND_DISPLAY"); d != "" && isSocket(displayPath(d, runtimeDir)) {
		return d, nil
	}
	if runtimeDir != "" {
		matches, _ := filepath.Glob(filepath.Join(runtimeDir, "wayland-*"))
		slices.Sort(matches)
		for _, m := range matches {
			if !strings.HasSuffix(m, ".lock") && isSocket(m) {
				return filepath.Base(m), nil
			}
		}
	}
	return "", errors.New("no Wayland display found; remote apps need a Wayland session here")
}

// displayPath is the socket path of WAYLAND_DISPLAY d.
func displayPath(d, runtimeDir string) string {
	if filepath.IsAbs(d) {
		return d
	}
	return filepath.Join(runtimeDir, d)
}

func isSocket(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().Type() == fs.ModeSocket
}
