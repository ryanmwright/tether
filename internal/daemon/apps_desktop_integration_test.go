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

// remoteFile writes a file on the fake remote (under its runtime directory,
// where its data dirs are).
func (h *appHarness) remoteFile(t *testing.T, rel, content string) string {
	t.Helper()
	p := filepath.Join(h.remote, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (h *appHarness) entry(id string) (string, os.FileInfo) {
	p := filepath.Join(h.data, "applications", id+".desktop")
	b, err := os.ReadFile(p)
	if err != nil {
		return "", nil
	}
	fi, _ := os.Stat(p)
	return string(b), fi
}

const fakeAppNoIDTOML = `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "fake"
label = "Fake"
command = ["` + waypipetest.AppName + `", "--arg"]
`

// TestAppDesktopEntry: before a profile's app starts, its .desktop entry is
// written, matching the app_id the remote's .desktop file gives it, with
// the remote's icon cached here; a changed icon is fetched again.
func TestAppDesktopEntry(t *testing.T) {
	h := startWithApps(t, fakeAppNoIDTOML)
	h.remoteFile(t, "sys/applications/org.example.Fake.desktop",
		"[Desktop Entry]\nName=Fake\nExec="+waypipetest.AppName+" %U\nIcon=org.example.Fake\n")
	icon := h.remoteFile(t, "sys/icons/hicolor/scalable/apps/org.example.Fake.svg", "<svg>one</svg>")

	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	content, fi := h.entry("tether-work-fake")
	cached := filepath.Join(h.data, "tether", "icons", "dev", "work_fake.svg")
	for _, want := range []string{"Name=Fake (Dev Box)\n", "Exec=", " app run work/fake\n", "StartupWMClass=org.example.Fake\n",
		"Icon=" + cached + "\n", "NoDisplay=true\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("entry lacks %q:\n%s", want, content)
		}
	}
	if b, _ := os.ReadFile(cached); string(b) != "<svg>one</svg>" {
		t.Errorf("cached icon = %q", b)
	}
	// GTK 3 would name the window after the program: that matches too.
	if alias, _ := h.entry("tether-work-fake--" + waypipetest.AppName); !strings.Contains(alias, "StartupWMClass="+waypipetest.AppName+"\n") {
		t.Errorf("alias entry:\n%s", alias)
	}
	app := h.fake.WaitFor(t, waypipetest.KindApp, 1, 10*time.Second)[0]
	if fi == nil || fi.ModTime().After(app.Time) {
		t.Errorf("the entry was written after the app started")
	}
	if app.Env["TETHER_APP_KEY"] != "org.example.Fake" {
		t.Errorf("the app was registered as %q; want its app_id", app.Env["TETHER_APP_KEY"])
	}

	// The remote's icon changes (an update): the next launch fetches it.
	h.stop(t, "work/fake")
	h.waitApp(t, "work/fake", api.AppExited)
	os.WriteFile(icon, []byte("<svg>two</svg>"), 0o644)
	later := time.Now().Add(time.Minute)
	os.Chtimes(icon, later, later)
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cached); string(b) != "<svg>two</svg>" {
		t.Errorf("cached icon after the update = %q", b)
	}
}

// TestAppDesktopEntryAdhoc: an ad-hoc app's entry goes when the app does.
func TestAppDesktopEntryAdhoc(t *testing.T) {
	h := startWithApps(t, "")
	id, err := h.run(t, api.AppRunParams{Host: "dev", Command: []string{waypipetest.AppName, "x"}})
	if err != nil {
		t.Fatal(err)
	}
	content, _ := h.entry("tether-adhoc-dev-" + waypipetest.AppName)
	if !strings.Contains(content, "StartupWMClass="+waypipetest.AppName+"\n") || !strings.Contains(content, " app run dev -- "+waypipetest.AppName+" x\n") {
		t.Errorf("entry:\n%s", content)
	}
	h.stop(t, id)
	h.waitApp(t, id, api.AppExited)
	if content, _ := h.entry("tether-adhoc-dev-" + waypipetest.AppName); content != "" {
		t.Errorf("entry left after the app ended:\n%s", content)
	}
}

// TestAppDesktopEntriesSweep: entries for apps no longer in the config go
// at start; with entries turned off, all of tether's go and none are
// written.
func TestAppDesktopEntriesSweep(t *testing.T) {
	h := startWithApps(t, fakeAppNoIDTOML)
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.entry("tether-work-fake"); c == "" {
		t.Fatal("no entry")
	}
	apps := filepath.Join(h.data, "applications")
	os.WriteFile(filepath.Join(apps, "tether-old-gone.desktop"), []byte("[Desktop Entry]\n"), 0o644)
	os.WriteFile(filepath.Join(apps, "org.example.Other.desktop"), []byte("[Desktop Entry]\n"), 0o644)

	h.write(t, "[defaults]\nreconnect_backoff = \"100ms..500ms\"\n\n[hosts.dev]\nssh = \"testhost\"\n"+fakeAppNoIDTOML)
	h.call(t, api.MethodReload, nil, nil)
	if c, _ := h.entry("tether-old-gone"); c != "" {
		t.Error("an entry for an app that's gone was kept")
	}
	if c, _ := h.entry("tether-work-fake"); c == "" {
		t.Error("the configured app's entry was removed")
	}

	h.write(t, "[defaults]\nreconnect_backoff = \"100ms..500ms\"\ndesktop_entries = false\n\n[hosts.dev]\nssh = \"testhost\"\n"+fakeAppNoIDTOML)
	h.call(t, api.MethodReload, nil, nil)
	if c, _ := h.entry("tether-work-fake"); c != "" {
		t.Error("entries are off, but the app's entry is still there")
	}
	if _, err := os.Stat(filepath.Join(apps, "org.example.Other.desktop")); err != nil {
		t.Error("removed an entry that isn't tether's")
	}
	h.stop(t, "work/fake")
	h.waitApp(t, "work/fake", api.AppExited)
	if _, err := h.run(t, api.AppRunParams{Profile: "work", App: "fake"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.entry("tether-work-fake"); c != "" {
		t.Error("entries are off, but one was written")
	}
}

// TestDoctorApps: doctor says what each app resolves to on the remote.
func TestDoctorApps(t *testing.T) {
	h := startWithApps(t, `
[profiles.work]
host = "dev"
[[profiles.work.apps]]
name = "guess"
command = ["`+waypipetest.AppName+`"]
[[profiles.work.apps]]
name = "known"
command = ["`+waypipetest.AppName+`"]
app_id = "org.example.Fake"
[[profiles.work.apps]]
name = "missing"
command = ["no-such-app"]
`)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var res api.DoctorResult
	if err := h.c.Call(ctx, api.MethodDoctor, api.DoctorParams{Host: "dev"}, &res); err != nil {
		t.Fatal(err)
	}
	got := map[string]api.Check{}
	for _, c := range res.Checks {
		if c.Section == "apps" {
			got[c.Name] = c
		}
	}
	if c := got["work/guess"]; c.Status != api.CheckWarn || !strings.Contains(c.Detail, "is a guess") || !strings.Contains(c.Fix, "app_id") {
		t.Errorf("guess = %+v", c)
	}
	if c := got["work/known"]; c.Status != api.CheckOK || !strings.Contains(c.Detail, "app_id org.example.Fake") {
		t.Errorf("known = %+v", c)
	}
	if c := got["work/missing"]; c.Status != api.CheckFail || !strings.Contains(c.Detail, "no-such-app not found") || c.Fix == "" {
		t.Errorf("missing = %+v", c)
	}
}
