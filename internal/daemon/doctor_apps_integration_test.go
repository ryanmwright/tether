package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/waypipetest"
)

func (h *appHarness) doctor(t *testing.T) api.DoctorResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var res api.DoctorResult
	if err := h.c.Call(ctx, api.MethodDoctor, api.DoctorParams{Host: "dev", WaylandDisplay: h.display}, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func wantCheck(t *testing.T, res api.DoctorResult, name string, status api.CheckStatus, detail ...string) api.Check {
	t.Helper()
	c := findCheck(res, name)
	if c.Status != status {
		t.Errorf("%s: %s (%q, fix %q), want %s", name, c.Status, c.Detail, c.Fix, status)
	}
	for _, d := range detail {
		if !strings.Contains(c.Detail, d) {
			t.Errorf("%s: detail %q lacks %q", name, c.Detail, d)
		}
	}
	return c
}

// TestDoctorAppSetup: with apps on the host, doctor checks waypipe on both
// sides (and that their versions go together), the display here, a client
// that starts, and what the remote needs.
func TestDoctorAppSetup(t *testing.T) {
	h := startWithApps(t, fakeAppTOML)
	res := h.doctor(t)
	wantCheck(t, res, "waypipe", api.CheckOK, waypipetest.Version)
	wantCheck(t, res, "wayland display", api.CheckOK, h.display, "the caller's")
	wantCheck(t, res, "waypipe client", api.CheckOK)
	wantCheck(t, res, "remote waypipe", api.CheckOK, waypipetest.Version)
	wantCheck(t, res, "runtime dir", api.CheckOK, h.remote)
	if c := findCheck(res, "dbus-daemon"); c.Status == "missing" {
		t.Error("no dbus-daemon check, with an isolated app")
	}
	for _, name := range []string{"user systemd", "sleep"} {
		if c := findCheck(res, name); c.Status == "missing" {
			t.Errorf("no %s check", name)
		}
	}
	// It only says which applies: never a warning.
	if c := findCheck(res, "sleep"); c.Status != api.CheckOK {
		t.Errorf("sleep: %+v", c)
	}

	// An older waypipe on the remote.
	h.remoteFile(t, "bin/waypipe", "#!/bin/sh\necho 'waypipe 0.10.2'\n")
	os.Chmod(filepath.Join(h.remote, "bin", "waypipe"), 0o755)
	c := wantCheck(t, h.doctor(t), "remote waypipe", api.CheckWarn, "0.10.2", waypipetest.Version)
	if !strings.Contains(c.Fix, "same waypipe version") {
		t.Errorf("fix: %q", c.Fix)
	}
}

// TestDoctorAppsMissing: waypipe missing on each side fails, and so does
// each app, which can't run without it; a host with no apps gets no app
// checks.
func TestDoctorAppsMissing(t *testing.T) {
	h := startWithAppsOn(t, fakeAppTOML, false)
	var path []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if d != h.fake.Bin {
			path = append(path, d)
		}
	}
	t.Setenv("PATH", strings.Join(path, ":"))
	res := h.doctor(t)
	if c := wantCheck(t, res, "waypipe", api.CheckFail, "not found"); !strings.Contains(c.Fix, "programs.tether.waypipe.enable") {
		t.Errorf("local fix: %q", c.Fix)
	}
	if c := findCheck(res, "waypipe client"); c.Status != "missing" {
		t.Errorf("client checked without waypipe: %+v", c)
	}
	if c := wantCheck(t, res, "remote waypipe", api.CheckFail, "not found on dev"); !strings.Contains(c.Fix, "tether.remote.waypipe.enable") {
		t.Errorf("remote fix: %q", c.Fix)
	}
	wantCheck(t, res, "work/fake", api.CheckFail, "waypipe not found")

	h2 := startWithApps(t, "")
	for _, c := range h2.doctor(t).Checks {
		switch c.Name {
		case "waypipe", "remote waypipe", "wayland display", "user systemd":
			t.Errorf("app check without apps: %+v", c)
		}
	}
}

// TestDoctorJetBrains: a JetBrains IDE that would draw with X11 gets a
// warning, until WLToolkit is in its VM options.
func TestDoctorJetBrains(t *testing.T) {
	ide := t.TempDir()
	launcher := filepath.Join(ide, "bin", "idea.sh")
	os.MkdirAll(filepath.Dir(launcher), 0o755)
	os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	os.WriteFile(filepath.Join(ide, "product-info.json"), []byte(`{"name": "IntelliJ IDEA", "dataDirectoryName": "IntelliJIdea2026.3"}`), 0o644)
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "idea"
command = ["`+launcher+`"]
app_id = "jetbrains-idea"
`)
	c := wantCheck(t, h.doctor(t), "work/idea on Wayland", api.CheckWarn, ide)
	if !strings.Contains(c.Fix, "WLToolkit") {
		t.Errorf("fix: %q", c.Fix)
	}
	os.WriteFile(filepath.Join(ide, "bin", "idea64.vmoptions"), []byte("-Xmx2g\n-Dawt.toolkit.name=WLToolkit\n"), 0o644)
	if c := findCheck(h.doctor(t), "work/idea on Wayland"); c.Status != "missing" {
		t.Errorf("with WLToolkit set: %+v", c)
	}
}

// TestDoctorX11: an app with x11 = true needs xwayland-satellite on the
// remote, and a JetBrains IDE with it isn't warned about drawing with X11.
func TestDoctorX11(t *testing.T) {
	if c := findCheck(startWithApps(t, fakeAppTOML).doctor(t), "xwayland-satellite"); c.Status != api.CheckSkip {
		t.Errorf("without x11 apps: %+v", c)
	}

	ide := t.TempDir()
	launcher := filepath.Join(ide, "bin", "idea.sh")
	os.MkdirAll(filepath.Dir(launcher), 0o755)
	os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	os.WriteFile(filepath.Join(ide, "product-info.json"), []byte(`{"name": "IntelliJ IDEA", "dataDirectoryName": "IntelliJIdea2026.3"}`), 0o644)
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "idea"
command = ["`+launcher+`"]
app_id = "jetbrains-idea"
x11 = true
`)
	res := h.doctor(t)
	if c := wantCheck(t, res, "xwayland-satellite", api.CheckFail, "not found on dev", "work/idea"); !strings.Contains(c.Fix, "tether.remote.waypipe.x11") {
		t.Errorf("fix: %q", c.Fix)
	}
	// Resolving the app doesn't need it.
	wantCheck(t, res, "work/idea", api.CheckOK)
	if c := findCheck(res, "work/idea on Wayland"); c.Status != "missing" {
		t.Errorf("an x11 IDE warned about X11: %+v", c)
	}

	sat := h.remoteFile(t, "bin/xwayland-satellite", "#!/bin/sh\n")
	os.Chmod(sat, 0o755)
	wantCheck(t, h.doctor(t), "xwayland-satellite", api.CheckOK, sat)
}
