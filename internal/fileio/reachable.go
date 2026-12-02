package fileio

import (
	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/protect"
)

// Reachable reports whether the resolved path is one the session may open:
// inside the working directory, or inside a root it offers.
//
// Every file tool answers through this one rule, so read, outline, and
// codegraph reach the same files.
func Reachable(env poo.PrepareEnv, abs string) bool {
	if env.WorkingDir == "" {
		return true
	}
	if protect.Within(protect.Resolve(env.WorkingDir), abs) {
		return true
	}
	for _, root := range env.ReadRoots {
		if protect.Within(protect.Resolve(root), abs) {
			return true
		}
	}
	return false
}
