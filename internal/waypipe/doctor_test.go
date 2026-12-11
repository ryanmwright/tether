package waypipe

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCompatible(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"waypipe 0.11.0", "waypipe 0.11.2", true},
		{"waypipe 0.11.0", "waypipe 0.10.2", false},
		{"waypipe 1.0.0", "waypipe 0.11.0", false},
		{"waypipe 0.11.0", "", true}, // unknown
		{"waypipe-c 0.9", "waypipe 0.9.1", true},
	} {
		if got := Compatible(c.a, c.b); got != c.want {
			t.Errorf("Compatible(%q, %q) = %v", c.a, c.b, got)
		}
	}
	if v := Version("waypipe 0.11.0"); v != "0.11.0" {
		t.Errorf("Version = %q", v)
	}
}

// TestDoctorScript runs the doctor script here, with a waypipe of its own
// and an unwritable runtime directory.
func TestDoctorScript(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "waypipe"), []byte("#!/bin/sh\necho 'waypipe 0.11.0'\necho features\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "xwayland-satellite"), []byte("#!/bin/sh\n"), 0o755)
	cmd := exec.Command("sh", "-c", findTool+doctorScript)
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=/nonexistent/run"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	f := ParseFacts(string(out))
	if f.Waypipe != filepath.Join(bin, "waypipe") || f.WaypipeVersion != "waypipe 0.11.0" {
		t.Errorf("waypipe: %+v", f)
	}
	if f.RuntimeDir != "/nonexistent/run" || f.RuntimeDirOK {
		t.Errorf("runtime dir: %+v", f)
	}
	if f.XwaylandSatellite != filepath.Join(bin, "xwayland-satellite") {
		t.Errorf("xwayland-satellite: %+v", f)
	}
}
