package daemon

import (
	"os"
	"testing"

	"github.com/ryanmwright/tether/internal/kubetest"
	"github.com/ryanmwright/tether/internal/waypipetest"
)

func TestMain(m *testing.M) {
	kubetest.RunHelper()    // when run as the fake kubectl's port-forward
	waypipetest.RunHelper() // when run as the fake waypipe or Wayland app
	os.Exit(m.Run())
}
