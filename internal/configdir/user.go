// Package configdir locates poo's per-user files without loading settings.
package configdir

import (
	"os"
	"path/filepath"
	"runtime"
)

func User() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "poo"), nil
}

// State returns poo's per-user state directory ($XDG_STATE_HOME/poo when
// XDG_STATE_HOME is absolute, otherwise ~/.local/state/poo).
func State() (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "poo"), nil
}

func DarwinFallback() (string, bool) {
	if runtime.GOOS != "darwin" {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", false
	}
	return filepath.Join(home, ".config", "poo"), true
}
