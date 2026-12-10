package fileio

import (
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/protect"
)

// Reachable reports whether the resolved path is one the session may open:
// inside the working directory, or inside a root it offers.
//
// Every file tool answers through this one rule, so read and
// codegraph reach the same files.
func Reachable(env core.PrepareEnv, abs string) bool {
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
