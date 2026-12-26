package fileio

import (
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/protect"
)

// CallGate compiles the protected-path globs and builds the Call-time
// verifier a file tool applies to opened or written paths. Compiling here
// keeps every caller from bypassing protection with a nil set. When
// restrict is set, readRoots selects the read tools' boundary (the working
// directory plus ReadRoots); otherwise the boundary is the working directory
// alone.
func CallGate(env core.PrepareEnv, protectedPaths []string, restrict, readRoots bool) (protect.Gate, error) {
	protected, err := protect.Compile(protectedPaths)
	if err != nil {
		return protect.Gate{}, err
	}
	g := protect.Gate{Protected: protected}
	if !restrict {
		return g, nil
	}
	if readRoots {
		g.Reachable = func(resolved string) bool {
			return Reachable(env, resolved)
		}
		return g, nil
	}
	g.Reachable = func(resolved string) bool {
		if env.WorkingDir == "" {
			return true
		}
		return protect.Within(protect.Resolve(env.WorkingDir), resolved)
	}
	return g, nil
}
