// Package paths resolves tether's default file locations following the XDG
// base directory spec.
package paths

import (
	"fmt"
	"os"
	"path/filepath"
)

const app = "tether"

// ConfigFile is $XDG_CONFIG_HOME/tether/config.toml.
func ConfigFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, app, "config.toml")
}

// RuntimeDir is $XDG_RUNTIME_DIR/tether, falling back to a per-user
// directory under the system temp dir.
func RuntimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, app)
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("%s-%d", app, os.Getuid()))
}

// StateDir is $XDG_STATE_HOME/tether, by default ~/.local/state/tether.
func StateDir() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, app)
}

func SocketPath() string {
	return filepath.Join(RuntimeDir(), app+".sock")
}

// DataHome is $XDG_DATA_HOME, by default ~/.local/share: where .desktop
// entries go, and tether's icon cache.
func DataHome() string {
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}
