package fileio

import (
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/protect"
)

// CallGate builds the Call-time verifier a file tool applies to opened or
// written paths. protected is the compiled protected-path set. When restrict
// is set, readRoots selects the read tools' boundary (the working directory
// plus ReadRoots); otherwise the boundary is the working directory alone.
func CallGate(env core.PrepareEnv, protected *protect.Set, restrict, readRoots bool) protect.Gate {
	g := protect.Gate{Protected: protected}
	if !restrict {
		return g
	}
	if readRoots {
		g.Reachable = func(resolved string) bool {
			return Reachable(env, resolved)
		}
		return g
	}
	g.Reachable = func(resolved string) bool {
		if env.WorkingDir == "" {
			return true
		}
		return protect.Within(protect.Resolve(env.WorkingDir), resolved)
	}
	return g
}
