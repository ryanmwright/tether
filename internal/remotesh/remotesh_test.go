package remotesh

import (
	"os/exec"
	"strings"
	"testing"
)

func TestCommand(t *testing.T) {
	cmd := Command("tether-x", `printf '%s|' "$0" "$@"`, "it's ~/x", "", "$HOME", "a\nb")
	if !strings.HasPrefix(cmd, `sh -c 'printf '"'"'%s|'"'"' "$0" "$@"' 'tether-x' `) {
		t.Errorf("command = %s", cmd)
	}
	out, err := exec.Command("sh", "-c", cmd).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), "tether-x|it's ~/x||$HOME|a\nb|"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}
