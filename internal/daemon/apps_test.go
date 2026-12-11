package daemon

import (
	"testing"
	"time"

	"github.com/ryanmwright/tether/internal/api"
)

// TestClassifyExitStopped: an app tether stopped exited, even if the
// SIGTERM that a stop ends with (for apps with no clean quit) ended it.
func TestClassifyExitStopped(t *testing.T) {
	for _, tc := range []struct {
		code, want int
	}{{0, 0}, {143, 0}, {1, 1}} {
		p := &appProc{start: time.Now().Add(-time.Minute), stopping: true, exitCode: tc.code}
		if state, code, msg, restart := classifyExit(p); state != api.AppExited || code != tc.want || msg != "" || restart {
			t.Errorf("status %d: %v, %d, %q, %v", tc.code, state, code, msg, restart)
		}
	}
	p := &appProc{start: time.Now().Add(-time.Minute), exitCode: 143}
	if state, code, _, _ := classifyExit(p); state != api.AppFailed || code != 143 {
		t.Errorf("killed by someone else: %v, %d", state, code)
	}
}
