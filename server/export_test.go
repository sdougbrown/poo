package server

import "github.com/sdougbrown/poo/config"

// OpeningRuntimeForTest returns the runtime an opening was bound to, for
// tests that inspect the environment and scrub rules its session runs with.
func (f *Server) OpeningRuntimeForTest(id string) *config.Runtime {
	return f.openingRuntime(id)
}
