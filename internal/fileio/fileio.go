// Package fileio holds the writing and path machinery poo's file tools share.
//
// A tool reserves a path before it writes and releases it after, so two
// calls in one process cannot hold the same file. Every write goes through a
// Target, which pins the target's parent directory and builds the file in a
// temporary file there before renaming it into place, so a crash or a full
// disk leaves the old file in place rather than a partial one and a symlink
// swapped in before the write cannot redirect it.
package fileio

import (
	"fmt"
	"path/filepath"
	"sync"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/protect"
)

// Defaults for the tools that write files.
const (
	// FileMode is the mode a created file gets.
	FileMode = 0o644
	// DirMode is the mode a created directory gets.
	DirMode = 0o755
)

// reservations holds each path a call is writing, from its reserve to
// its release. It covers this process's file tools, not writes by other
// programs.
var reservations sync.Map

// Reserve marks a path as held, and reports whether the call may go on:
// a false return means another call holds the path.
func Reserve(path string) bool {
	_, busy := reservations.LoadOrStore(path, struct{}{})
	return !busy
}

// Release frees a path a Reserve held.
func Release(path string) {
	reservations.Delete(path)
}

// Resolve returns the path a call works on. A leading "~" or "~/" is expanded
// to the user's home directory, and a relative path is taken from the working
// directory of the run.
func Resolve(path, workingDir string) (string, error) {
	expanded, err := protect.ExpandHome(path)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(expanded) {
		return filepath.Clean(expanded), nil
	}
	return filepath.Join(workingDir, expanded), nil
}

// ResolveFor returns the path a call works on in the environment's workspace.
//
// A remote workspace joins and cleans lexically against the host's effective
// root. An absolute path is cleaned and a leading "~" stays literal; nothing
// reads the local filesystem or follows a local symlink. The working
// directory must be the nonempty absolute handshake root. A local workspace
// resolves as Resolve does.
func ResolveFor(env core.PrepareEnv, path string) (string, error) {
	if !env.Remote {
		return Resolve(path, env.WorkingDir)
	}
	if !filepath.IsAbs(env.WorkingDir) {
		return "", fmt.Errorf("remote working directory %q must be an absolute path", env.WorkingDir)
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	return filepath.Join(env.WorkingDir, path), nil
}
