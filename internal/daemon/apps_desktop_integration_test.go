package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	for _, want := range []string{"Name=Fake (Dev Box)\n", "Exec=", " app run --notify work/fake\n", "StartupWMClass=org.example.Fake\n",
		"Icon=" + cached + "\n"} {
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
	if !strings.Contains(content, "StartupWMClass="+waypipetest.AppName+"\n") || !strings.Contains(content, " app run --notify dev -- "+waypipetest.AppName+" x\n") {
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

// TestAppImport: the remote's entries, listed and then worked out one at a
// time as a profile's app would be, its icon cached for the app it becomes.
func TestAppImport(t *testing.T) {
	h := startWithApps(t, "")
	h.remoteFile(t, "sys/applications/org.example.Fake.desktop",
		"[Desktop Entry]\nType=Application\nName=Fake\nExec="+waypipetest.AppName+" %U\nIcon=org.example.Fake\n")
	h.remoteFile(t, "sys/icons/hicolor/scalable/apps/org.example.Fake.svg", "<svg>fake</svg>")
	h.remoteFile(t, "sys/applications/org.example.Pak.desktop",
		"[Desktop Entry]\nType=Application\nName=Pak\nExec=flatpak run org.example.Pak\nX-Flatpak=org.example.Pak\n")
	h.remoteFile(t, "data/applications/jetbrains-datagrip-a1b2.desktop",
		"[Desktop Entry]\nType=Application\nName=DataGrip\nExec=\"/opt/JetBrains/Toolbox/apps/datagrip/bin/datagrip.sh\" %u\nStartupWMClass=jetbrains-datagrip\n")
	h.remoteFile(t, "sys/applications/nixed.desktop",
		"[Desktop Entry]\nType=Application\nName=Nixed\nExec=/nix/store/abc-nixed/bin/tether-test-nixed\n")
	h.remoteFile(t, "sys/applications/helper.desktop",
		"[Desktop Entry]\nType=Application\nName=Helper\nExec=helper\nNoDisplay=true\n")

	var res api.AppImportResult
	h.call(t, api.MethodAppImport, api.AppImportParams{Host: "dev"}, &res)
	got := map[string]api.AppEntry{}
	for _, e := range res.Entries {
		got[e.ID] = e
	}
	if _, ok := got["helper"]; ok {
		t.Error("a NoDisplay entry is listed without All")
	}
	if e := got["org.example.Fake"]; e.Name != "Fake" || !slices.Equal(e.Command, []string{waypipetest.AppName}) {
		t.Errorf("fake: %+v", e)
	}
	if e := got["org.example.Pak"]; e.Flatpak != "org.example.Pak" || e.Command != nil {
		t.Errorf("flatpak: %+v", e)
	}
	if e := got["jetbrains-datagrip-a1b2"]; !e.JetBrains || e.DesktopEntry != "jetbrains-datagrip-a1b2" {
		t.Errorf("toolbox: %+v", e)
	}
	h.call(t, api.MethodAppImport, api.AppImportParams{Host: "dev", All: true}, &res)
	if !slices.ContainsFunc(res.Entries, func(e api.AppEntry) bool { return e.ID == "helper" && e.Hidden }) {
		t.Errorf("All doesn't list the hidden entry: %+v", res.Entries)
	}

	one := func(id string) api.AppEntry {
		t.Helper()
		var res api.AppImportResult
		h.call(t, api.MethodAppImport, api.AppImportParams{Host: "dev", ID: id, Profile: "work", Name: "x"}, &res)
		if len(res.Entries) != 1 {
			t.Fatalf("%s: %+v", id, res.Entries)
		}
		return res.Entries[0]
	}
	e := one("org.example.Fake")
	cached := filepath.Join(h.data, "tether", "icons", "dev", "work_x.svg")
	if e.AppID != "org.example.Fake" || e.AppIDFrom != "desktop" || e.Icon != cached || e.Problem != "" {
		t.Errorf("fake: %+v", e)
	}
	if b, _ := os.ReadFile(cached); string(b) != "<svg>fake</svg>" {
		t.Errorf("cached icon = %q", b)
	}
	if e := one("jetbrains-datagrip-a1b2"); e.AppID != "jetbrains-datagrip" || e.DesktopEntry == "" {
		t.Errorf("toolbox: %+v", e)
	}
	// Its command isn't on the remote's PATH: run it through its entry.
	if e := one("nixed"); e.Command != nil || e.DesktopEntry != "nixed" || e.Problem != "" {
		t.Errorf("nix store command: %+v", e)
	}

	err := h.c.Call(context.Background(), api.MethodAppImport, api.AppImportParams{Host: "dev", ID: "nope"}, &res)
	if err == nil || !strings.Contains(err.Error(), "no app nope.desktop") {
		t.Errorf("missing entry: %v", err)
	}
}

// TestAppLauncherEntries: every app in the config has its entry, shown in
// launchers unless desktop = false, whether its profile is up or not. The
// host's first connection fills in the app_id and icon, and they stay
// through a profile going down and a reload.
func TestAppLauncherEntries(t *testing.T) {
	h := startWithApps(t, fakeAppNoIDTOML+`
[[profiles.work.apps]]
name = "quiet"
command = ["`+waypipetest.AppName+`"]
desktop = false
`)
	content := h.waitEntry(t, "tether-work-fake", "Name=")
	for _, want := range []string{"Name=Fake (Dev Box)\n", " app run --notify work/fake\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("entry before any connection lacks %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "NoDisplay") || strings.Contains(content, "StartupWMClass") {
		t.Errorf("entry before any connection:\n%s", content)
	}
	if quiet := h.waitEntry(t, "tether-work-quiet", "NoDisplay"); !strings.Contains(quiet, "NoDisplay=true\n") {
		t.Errorf("a desktop = false app's entry should be hidden (it's still its taskbar icon):\n%s", quiet)
	}

	h.remoteFile(t, "sys/applications/org.example.Fake.desktop",
		"[Desktop Entry]\nName=Fake\nExec="+waypipetest.AppName+" %U\nIcon=org.example.Fake\n")
	h.remoteFile(t, "sys/icons/hicolor/scalable/apps/org.example.Fake.svg", "<svg>one</svg>")
	h.call(t, api.MethodUp, api.TargetParams{Name: "work"}, nil)
	cached := filepath.Join(h.data, "tether", "icons", "dev", "work_fake.svg")
	resolved := func() bool {
		c, _ := h.entry("tether-work-fake")
		return strings.Contains(c, "StartupWMClass=org.example.Fake\n") && strings.Contains(c, "Icon="+cached+"\n")
	}
	deadline := time.Now().Add(15 * time.Second)
	for !resolved() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !resolved() {
		c, _ := h.entry("tether-work-fake")
		t.Fatalf("the connection didn't fill in the entry:\n%s", c)
	}
	if len(h.fake.Of(waypipetest.KindApp)) != 0 {
		t.Error("filling in entries launched an app")
	}

	h.call(t, api.MethodDown, api.TargetParams{Name: "work"}, nil)
	h.call(t, api.MethodReload, nil, nil)
	if !resolved() {
		c, _ := h.entry("tether-work-fake")
		t.Errorf("after the profile went down and a reload:\n%s", c)
	}
	if alias, _ := h.entry("tether-work-fake--" + waypipetest.AppName); alias == "" {
		t.Error("the alias entry went with the reload")
	}
}

// TestAppLauncherEntriesLocal: a local app's entry is named for this
// machine, and leaves the window's app_id to the app's own entry; with
// desktop = false it has none.
func TestAppLauncherEntriesLocal(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("TETHER_TEST_LOCAL_HOST", "1")
	startWith(t, `
[profiles.here]
host = "local"
[[profiles.here.apps]]
name = "fake"
label = "Fake"
command = ["`+waypipetest.AppName+`"]
app_id = "org.example.Fake"
[[profiles.here.apps]]
name = "quiet"
command = ["`+waypipetest.AppName+`"]
desktop = false
`, func(*Options) {})
	h := &appHarness{data: data}
	content := h.waitEntry(t, "tether-here-fake", "Name=")
	if !strings.Contains(content, "Name=Fake (here)\n") || !strings.Contains(content, " app run --notify here/fake\n") ||
		strings.Contains(content, "StartupWMClass") || strings.Contains(content, "NoDisplay") {
		t.Errorf("entry:\n%s", content)
	}
	if quiet, _ := h.entry("tether-here-quiet"); quiet != "" {
		t.Errorf("a local desktop = false app has an entry:\n%s", quiet)
	}
}

// waitEntry waits for entry id to say want, as the config's first load
// may still be writing entries when the daemon answers.
func (h *appHarness) waitEntry(t *testing.T, id, want string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		c, _ := h.entry(id)
		if strings.Contains(c, want) || time.Now().After(deadline) {
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
}
