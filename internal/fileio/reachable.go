package fileio

import (
	"path/filepath"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/protect"
)

// WorkingDirReachable reports whether abs is inside the session's working
// directory (or unrestricted when WorkingDir is empty). A remote workspace
// compares the paths lexically against the host root.
func WorkingDirReachable(env core.PrepareEnv, abs string) bool {
	return workingDirReachable(env, abs)
}

// workingDirReachable reports whether the resolved path is inside the
// session's working directory (or unrestricted when WorkingDir is empty).
func workingDirReachable(env core.PrepareEnv, abs string) bool {
	if env.WorkingDir == "" {
		return true
	}
	if env.Remote {
		return lexicalWithin(env.WorkingDir, abs)
	}
	return protect.Within(protect.Resolve(env.WorkingDir), abs)
}

// lexicalWithin reports whether path is at or under dir, comparing both
// lexically. A remote comparison has no local working directory to make a
// relative path absolute against, so a non-absolute side matches nothing.
func lexicalWithin(dir, path string) bool {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(path) {
		return false
	}
	return protect.Within(dir, path)
}

// Reachable reports whether the resolved path is one the session may open:
// inside the working directory, or inside a root it offers.
//
// Every file tool answers through this one rule, so read and
// codegraph reach the same files. A remote workspace compares the paths
// lexically, with no local symlink resolution.
func Reachable(env core.PrepareEnv, abs string) bool {
	if workingDirReachable(env, abs) {
		return true
	}
	for _, root := range env.ReadRoots {
		if env.Remote {
			if lexicalWithin(root, abs) {
				return true
			}
			continue
		}
		if protect.Within(protect.Resolve(root), abs) {
			return true
		}
	}
	return false
}

// ReachableSpelling reports whether the cleaned spelling of a path is
// inside the session's working directory, or inside a root it offers. It
// is the lexical half of a host's dual containment; an environment that
// does not set LexicalBoundary accepts every spelling.
func ReachableSpelling(env core.PrepareEnv, spelling string) bool {
	if !env.LexicalBoundary || env.WorkingDir == "" {
		return true
	}
	if lexicalWithin(env.WorkingDir, spelling) {
		return true
	}
	for _, root := range env.ReadRoots {
		if lexicalWithin(root, spelling) {
			return true
		}
	}
	return false
}

// WorkingDirSpellingReachable is ReachableSpelling for a tool confined
// to the working directory alone.
func WorkingDirSpellingReachable(env core.PrepareEnv, spelling string) bool {
	if !env.LexicalBoundary || env.WorkingDir == "" {
		return true
	}
	return lexicalWithin(env.WorkingDir, spelling)
}

// readPolicy is the read decision a permission policy exposes.
type readPolicy interface {
	ReadAllowed(path, workingDir string) bool
}

// ExposeSource reports whether a file tool may include source text from
// path in a result. Protected paths are refused before this runs, so the
// gates mirror read's reachability (RestrictRead) and the policy's read
// decision. It does not mirror read's binary-file (NUL-byte) refusal.
func ExposeSource(env core.ToolEnv, path, abs string) bool {
	if env.RestrictRead && !Reachable(env.PrepareEnv, abs) {
		return false
	}
	if policy, ok := env.Policy.(readPolicy); ok {
		if !policy.ReadAllowed(path, env.WorkingDir) {
			return false
		}
	}
	return true
}
