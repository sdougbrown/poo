package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sdougbrown/poo/internal/configdir"
)

const (
	// EnvSettings is the environment variable a settings file is
	// pointed at by.
	EnvSettings = "POO_SETTINGS"
	// EnvBuiltinModels is the environment variable naming the file that
	// replaces the built-in providers' data. An empty value reads the
	// data the binary carries.
	EnvBuiltinModels = "POO_BUILTIN_MODELS"
	// ProjectDirName is the directory a project's settings live in.
	ProjectDirName = ".poo"
	// SettingsFileName is the name a settings file is discovered by, and
	// the first name settingsFileNames tries.
	SettingsFileName = "settings.json"
)

// settingsFileNames are the names a discovered settings file goes by, in the
// order a command tries them in each directory.
//
// The extension picks the parser, so a YAML or TOML file is discovered under
// its own name. A directory holding several is read through the first name it
// holds, and a JSON file therefore shadows a YAML one beside it.
var settingsFileNames = []string{
	SettingsFileName,
	"settings.yaml",
	"settings.yml",
	"settings.toml",
}

// SettingsFileNames returns the settings filenames discovery checks in each
// directory, in precedence order.
func SettingsFileNames() []string {
	return append([]string(nil), settingsFileNames...)
}

// FindSettings returns the path of the highest-precedence settings file.
// Commands load what FindSettingsFiles returns.
//
// An explicit path — a flag or the environment's — is the file it
// names, and a file that is not there is an error: an explicit name
// is a promise. The project's file is found by walking up from the
// working directory, or from the current directory when the working
// directory is empty. The user's config file is the last resort. An
// empty path means no file was found, and the caller runs on the
// defaults.
func FindSettings(explicit, workingDir string) (string, error) {
	return findSettings(explicit, workingDir, true)
}

// FindSettingsFiles returns the settings files a command loads, from the
// lowest precedence to the highest, for LoadMerged.
//
// An explicit path or the environment's is that one file. Otherwise the
// user's file and the project's are both returned when both exist, the one
// that does when only one does, and nil when neither does.
func FindSettingsFiles(explicit, workingDir string) ([]string, error) {
	if explicit != "" || os.Getenv(EnvSettings) != "" {
		path, err := FindSettings(explicit, workingDir)
		if err != nil {
			return nil, err
		}
		return []string{path}, nil
	}
	return discoveredSettingsFiles(workingDir), nil
}

// discoveredSettingsFiles returns the user's and the project's settings files.
func discoveredSettingsFiles(workingDir string) []string {
	var paths []string
	user, hasUser := userSettings()
	if hasUser {
		paths = append(paths, user)
	}
	if project, ok := findProjectSettings(workingDir); ok {
		// One file reached both ways is loaded once.
		if hasUser && sameSettingsFile(user, project) {
			return []string{project}
		}
		paths = append(paths, project)
	}
	return paths
}

func sameSettingsFile(a, b string) bool {
	one, errA := os.Stat(a)
	two, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(one, two)
}

// FindUserSettings resolves explicit, POO_SETTINGS and user settings without
// consulting the project a long-lived process happened to start in.
func FindUserSettings(explicit string) (string, error) {
	return findSettings(explicit, "", false)
}

func findSettings(explicit, workingDir string, project bool) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", fmt.Errorf("config: reading %s: %w", explicit, err)
		}
		return explicit, nil
	}
	if env := os.Getenv(EnvSettings); env != "" {
		if _, err := os.Stat(env); err != nil {
			return "", fmt.Errorf("config: reading %s: %w", env, err)
		}
		return env, nil
	}
	if project {
		if path, ok := findProjectSettings(workingDir); ok {
			return path, nil
		}
	}
	if path, ok := userSettings(); ok {
		return path, nil
	}
	return "", nil
}

// findProjectSettings walks up from the working directory looking for
// the project's settings file.
func findProjectSettings(workingDir string) (string, bool) {
	dir := workingDir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	for {
		if path, ok := settingsFileIn(filepath.Join(dir, ProjectDirName)); ok {
			return path, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// UserConfigDir returns poo's directory under the platform's user config
// directory. It holds the default instructions and is searched first for
// user settings and credentials.
func UserConfigDir() (string, error) { return configdir.User() }

// UIDir is where the person's UI plugins live: ui under poo's user config
// directory, or the macOS fallback when that is where poo lives — a person
// whose poo lives under ~/.config keeps their plugins beside their
// settings, or the feature is dead for them with nothing said. When
// neither exists yet, the canonical directory is where a plugin goes.
func UIDir() (string, error) {
	if dir, err := UserConfigDir(); err == nil {
		path := filepath.Join(dir, "ui")
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return path, nil
		}
	}
	if fallback, ok := userConfigFallbackDir(); ok {
		path := filepath.Join(fallback, "ui")
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return path, nil
		}
	}
	dir, err := UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ui"), nil
}

// userConfigFallbackDir finds the macOS fallback without using a relative home.
func userConfigFallbackDir() (string, bool) { return configdir.DarwinFallback() }

// userSettings searches the native user directory before the macOS fallback.
func userSettings() (string, bool) {
	if dir, err := UserConfigDir(); err == nil {
		if path, ok := settingsFileIn(dir); ok {
			return path, true
		}
	}
	if dir, ok := userConfigFallbackDir(); ok {
		return settingsFileIn(dir)
	}
	return "", false
}

// settingsFileIn returns the settings file in dir, or false when dir holds
// none of the names.
func settingsFileIn(dir string) (string, bool) {
	for _, name := range settingsFileNames {
		path := filepath.Join(dir, name)
		if fileExists(path) {
			return path, true
		}
	}
	return "", false
}

// fileExists reports whether a regular file is at the path.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
