package config

import (
	"path/filepath"
)

// LSPManifestPaths resolves the lsp.json paths a session loads, in the
// order the session loads them: poo's default lsp directory when the
// word on the defaults keeps it on, then the settings' paths, then the
// extras a flag or the environment adds. Each path is resolved against
// the working directory the way the session resolves the settings'
// own. It reports whether the default directory was the only source,
// the way the mcp manifest paths report it.
//
// The word is the caller's own resolution — for a session the profile
// word its build chose, for a command the one LSPDefaultsOn resolves
// from the profile's word — so the paths and the word a command reads
// are the session's own.
func LSPManifestPaths(settings *Settings, workingDir string, extra []string, on bool) ([]string, bool, error) {
	paths, fromDefaultsOnly := manifestPaths(
		append(append([]string{}, settings.LSP.Paths...), extra...), "lsp", on)
	if len(paths) == 0 {
		return nil, fromDefaultsOnly, nil
	}
	resolved, err := againstDir(paths, workingDir)
	if err != nil {
		return nil, fromDefaultsOnly, err
	}
	return resolved, fromDefaultsOnly, nil
}

// LSPManifestDir returns the default lsp manifest directory the
// session's defaults load: poo's own directory under the platform's
// user config directory, or the macOS fallback when that is where poo
// lives. When neither exists yet, the canonical directory is where a
// write goes, and the session's defaults pick it up once it holds a
// manifest.
func LSPManifestDir() (string, error) {
	if dir, ok := defaultManifestDir("lsp"); ok {
		return dir, nil
	}
	dir, err := UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "lsp"), nil
}

// LSPDefaultsOn applies the defaults word the way a session does: the
// profile's word wins, the settings' word stands when the profile
// names none, and the defaults load when neither says off. The lsp
// settings carry no profile word of their own yet, so the settings'
// word stands; the function exists to keep the call site reading the
// same shape the mcp one does.
func LSPDefaultsOn(settingsDefault *bool) bool {
	return defaultsOn(settingsDefault, nil)
}

