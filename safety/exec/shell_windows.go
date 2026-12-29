//go:build windows

package exec

import (
	"os"
	"os/exec"
	"path/filepath"
)

// BashPath returns the bash executable poo runs commands with.
//
// Windows ships a bash.exe in System32 that launches WSL and fails when no
// distribution is installed. A Git for Windows bash is preferred when one
// is installed at its standard locations; otherwise the PATH lookup decides.
func BashPath() string {
	for _, candidate := range gitBashCandidates() {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	if path, err := exec.LookPath("bash"); err == nil {
		return path
	}
	return "bash.exe"
}

// gitBashCandidates lists the standard Git for Windows bash locations.
func gitBashCandidates() []string {
	var roots []string
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"} {
		if dir := os.Getenv(env); dir != "" {
			roots = append(roots, dir)
		}
	}
	if dir := os.Getenv("LocalAppData"); dir != "" {
		roots = append(roots, filepath.Join(dir, "Programs"))
	}
	var paths []string
	seen := make(map[string]bool)
	for _, root := range roots {
		for _, rel := range []string{
			filepath.Join("Git", "bin", "bash.exe"),
			filepath.Join("Git", "usr", "bin", "bash.exe"),
		} {
			path := filepath.Join(root, rel)
			if seen[path] {
				continue
			}
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}
