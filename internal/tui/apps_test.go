package tui

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/api"
)

// withApps is the sample status with apps on dev.
func withApps(t *testing.T, m Model) Model {
	t.Helper()
	st := sampleStatus
	st.Hosts = slices.Clone(st.Hosts)
	started := time.Now()
	st.Hosts[0].Apps = []api.AppStatus{
		{ID: "work/kate", Name: "kate", Label: "Kate", Profile: "work", Command: []string{"kate"}, State: api.AppRunning, Started: &started, LogPath: "/run/apps/dev-work-kate-1.log"},
		{ID: "work/meld", Name: "meld", Profile: "work", State: api.AppAvailable},
		{ID: "work/gimp", Name: "gimp", Profile: "work", State: api.AppFailed, Error: "gimp isn't installed on dev"},
		{ID: "dev:htop", Name: "htop", Command: []string{"htop"}, State: api.AppExited},
	}
	return update(t, m, statusMsg(st))
}

func TestAppRows(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	m, fc := newModel(t)
	m = withApps(t, m)
	s := screen(m)
	for _, want := range []string{"app Kate", "running", "app meld", "available", "app gimp", "gimp isn't installed on dev", "app htop", "ad-hoc"} {
		if !strings.Contains(s, want) {
			t.Errorf("screen missing %q:\n%s", want, s)
		}
	}

	// enter runs a profile's app on this display.
	m = moveTo(t, m, "work/meld")
	if h := m.enterHint(); h != "enter run" {
		t.Errorf("hint = %q", h)
	}
	m = press(t, m, "enter")
	want := call{api.MethodAppRun, api.AppRunParams{Profile: "work", App: "meld", WaylandDisplay: "wayland-1", RuntimeDir: "/run/user/1000"}}
	if got := fc.last(); !reflect.DeepEqual(got, want) {
		t.Errorf("run: got %+v, want %+v", got, want)
	}
	if m.flash != "meld is running" {
		t.Errorf("flash = %q", m.flash)
	}

	// x asks a running app to quit; enter on it doesn't.
	m = moveTo(t, m, "work/kate")
	if s := screen(m); !strings.Contains(s, "log: /run/apps/dev-work-kate-1.log") {
		t.Errorf("detail missing the log:\n%s", s)
	}
	n := len(fc.calls)
	if m = press(t, m, "enter"); len(fc.calls) != n || !strings.Contains(m.flash, "x asks it to quit") {
		t.Errorf("enter on a running app: %d calls, flash %q", len(fc.calls)-n, m.flash)
	}
	m = press(t, m, "x")
	if got := fc.last(); got != (call{api.MethodAppStop, api.AppStopParams{ID: "work/kate"}}) {
		t.Errorf("stop: %+v", got)
	}

	// A profile's app that isn't running can't be removed here.
	m = press(t, moveTo(t, m, "work/gimp"), "x")
	if !m.flashErr || !strings.Contains(m.flash, "comes from profile work") {
		t.Errorf("x on a profile app: %q", m.flash)
	}
	if s := screen(m); !strings.Contains(s, "gimp: gimp isn't installed on dev") {
		t.Errorf("detail missing the error:\n%s", s)
	}
	// An ad-hoc app that ended isn't run again from its row.
	n = len(fc.calls)
	if m = press(t, moveTo(t, m, "dev:htop"), "enter"); len(fc.calls) != n || !m.flashErr {
		t.Errorf("enter on an ended ad-hoc app: %d calls, flash %q", len(fc.calls)-n, m.flash)
	}
}

func TestAppConfirm(t *testing.T) {
	m, fc := newModel(t)
	m = withApps(t, m)
	fc.confirm = &api.AppConfirm{Where: "other", Owner: "laptop", Message: "meld is open on laptop. Close it there and open it here?"}

	m = press(t, moveTo(t, m, "work/meld"), "enter")
	if m.mode != modeConfirm {
		t.Fatalf("mode = %v; want the confirm box", m.mode)
	}
	if s := screen(m); !strings.Contains(s, "meld is open on laptop.") || !strings.Contains(s, "y  move it here") {
		t.Errorf("confirm box:\n%s", s)
	}
	m = press(t, m, "n")
	if m.mode != modeNormal || !strings.Contains(m.flash, "left where it is") {
		t.Errorf("after n: mode %v, flash %q", m.mode, m.flash)
	}

	n := len(fc.calls)
	m = press(t, m, "enter")
	m = press(t, m, "f")
	if len(fc.calls) != n+2 {
		t.Fatalf("%d calls; want the question and the move", len(fc.calls)-n)
	}
	if p := fc.last().params.(api.AppRunParams); !p.Confirm || !p.Force || p.App != "meld" {
		t.Errorf("move: %+v", p)
	}
	if m.mode != modeNormal || m.flash != "meld is running" {
		t.Errorf("after the move: mode %v, flash %q", m.mode, m.flash)
	}
}

func TestAppForm(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	m, fc := newModel(t)
	m = press(t, press(t, moveTo(t, m, "dev"), "a"), "w")
	if m.mode != modeForm || !strings.Contains(screen(m), "enter the command to run") {
		t.Fatalf("form: mode %v\n%s", m.mode, screen(m))
	}
	m = typeText(t, m, `kate --new '/tmp/a b'`)
	if s := screen(m); !strings.Contains(s, "→ kate --new /tmp/a b on dev, windows here, its own D-Bus") {
		t.Errorf("preview:\n%s", s)
	}
	m = press(t, m, "enter")
	m = press(t, m, "right") // the host's session bus
	m = press(t, m, "enter")
	m = typeText(t, m, "QT_SCALE_FACTOR=2")
	m = press(t, m, "enter")
	want := call{api.MethodAppRun, api.AppRunParams{Host: "dev", Command: []string{"kate", "--new", "/tmp/a b"}, DBus: "session",
		Env: map[string]string{"QT_SCALE_FACTOR": "2"}, WaylandDisplay: "wayland-1", RuntimeDir: "/run/user/1000"}}
	if got := fc.last(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if m.mode != modeNormal {
		t.Errorf("mode after running = %v", m.mode)
	}
}

func TestAppFormNotOnLocalHost(t *testing.T) {
	m, _ := newModel(t)
	st := sampleStatus
	st.Hosts = append([]api.HostStatus{{Name: "local", Local: true, State: api.StateDown}}, st.Hosts...)
	m = update(t, m, statusMsg(st))
	if s := screen(press(t, moveTo(t, m, "local"), "a")); strings.Contains(s, "Run an app") {
		t.Errorf("ad-hoc apps offered on the local host:\n%s", s)
	}
}

func TestSplitCommand(t *testing.T) {
	for in, want := range map[string][]string{
		"kate":                    {"kate"},
		"  kate   --new  ":        {"kate", "--new"},
		`sh -c 'echo "hi there"'`: {"sh", "-c", `echo "hi there"`},
		`a "b c" d\ e ""`:         {"a", "b c", "d e", ""},
		`say "a \"quoted\" word"`: {"say", `a "quoted" word`},
		"":                        nil,
	} {
		got, err := splitCommand(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("splitCommand(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{`a 'b`, `a "b`, `a\`} {
		if _, err := splitCommand(in); err == nil {
			t.Errorf("splitCommand(%q): no error", in)
		}
	}
}
