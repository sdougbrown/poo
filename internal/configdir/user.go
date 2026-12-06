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
