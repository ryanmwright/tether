// Package waypipetest installs a fake waypipe for tests, and a fake Wayland
// app to run under it. Both are the test binary itself, run again through
// small wrapper scripts; call RunHelper first thing in TestMain.
//
// The fake behaves like waypipe 0.11 where tether depends on it:
//
//   - `waypipe [opts] --socket S client` listens on S and accepts
//     connections. It needs WAYLAND_DISPLAY set, but never uses it.
//   - `waypipe [opts] --socket S server -- cmd...` makes its own display
//     socket, runs cmd with WAYLAND_DISPLAY pointing at it, and connects to S
//     only when the app connects to that display. It exits 0 when cmd exits,
//     whatever cmd's status, as the real one does.
//   - Unknown options are an error.
//
// Everything they do is appended to a record file, read with Records.
package waypipetest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// AppName is the fake Wayland app's command name on PATH. Its options:
//
//	--no-connect     exit without connecting to the display (a hand-off)
//	--exit N         exit with status N ...
//	--after DUR      ... after DUR (default: run until signalled)
//	--ignore-term    don't quit on SIGTERM
const AppName = "fake-wayland-app"

// Version is what the fake reports for --version.
const Version = "0.11.0"

type Fake struct {
	Dir string // state: records.jsonl
	Bin string // holds waypipe and AppName; first on PATH

	helper string // the test binary the scripts run
}

// Record is one thing a fake did.
type Record struct {
	Kind    string            `json:"kind"` // see the Kind* constants
	PID     int               `json:"pid"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"` // selected variables; see recordedEnv
	Display string            `json:"display,omitempty"`
	Time    time.Time         `json:"time"`
}

const (
	KindClient         = "client"          // a client started (Args, Display)
	KindClientAccepted = "client-accepted" // a server connected to a client
	KindServer         = "server"          // a server started (Args, Env)
	KindServerConnect  = "server-connect"  // a server's app connected, so it connected to the client
	KindServerTerm     = "server-term"     // a server got SIGTERM
	KindApp            = "app"             // the fake app started (Args, Env)
	KindAppConnected   = "app-connected"   // it connected to its display
	KindAppTerm        = "app-term"        // it got SIGTERM
	KindAppExit        = "app-exit"        // it exited on its own (Args[0] is the status)
)

// Install puts the fakes first on PATH for the rest of the test.
func Install(t *testing.T) *Fake {
	t.Helper()
	// Short: the fake's sockets go here, and socket paths are limited.
	dir, err := os.MkdirTemp("", "tether-wp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &Fake{Dir: dir, Bin: filepath.Join(dir, "bin")}
	if err := os.MkdirAll(f.Bin, 0o755); err != nil {
		t.Fatal(err)
	}
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f.helper = helper
	for name, mode := range map[string]string{"waypipe": "waypipe", AppName: "app"} {
		f.write(t, name, mode)
	}
	t.Setenv("PATH", f.Bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

// App adds another command to f.Bin that runs the fake app, showing as name
// among running processes. Apps with different names don't match each
// other in tether's move check, which goes by command name. It returns name.
func (f *Fake) App(t *testing.T, name string) string {
	t.Helper()
	f.write(t, name, "app")
	return name
}

func (f *Fake) write(t *testing.T, name, mode string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nTETHER_WAYPIPETEST=%s TETHER_WAYPIPETEST_DIR=%s TETHER_WAYPIPETEST_NAME=%s exec %s \"$@\"\n",
		mode, shellQuote(f.Dir), shellQuote(name), shellQuote(f.helper))
	if err := os.WriteFile(filepath.Join(f.Bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }

// Records is everything the fakes have done so far, in order.
func (f *Fake) Records() []Record {
	data, err := os.ReadFile(filepath.Join(f.Dir, "records.jsonl"))
	if err != nil {
		return nil
	}
	var out []Record
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r Record
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// Of is the records of kind.
func (f *Fake) Of(kind string) []Record {
	return slices.DeleteFunc(f.Records(), func(r Record) bool { return r.Kind != kind })
}

// WaitFor polls until n records of kind exist, failing the test after
// timeout.
func (f *Fake) WaitFor(t *testing.T, kind string, n int, timeout time.Duration) []Record {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if rs := f.Of(kind); len(rs) >= n {
			return rs
		}
		if time.Now().After(deadline) {
			t.Fatalf("waited %v for %d %s records; have %+v", timeout, n, kind, f.Records())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *Fake) String() string { return "fake waypipe in " + f.Dir }
