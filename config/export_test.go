package config

import (
	"slices"

	"github.com/sdougbrown/poo/core"

	lspmanifest "github.com/sdougbrown/poo/ext/lsp/manifest"
	"github.com/sdougbrown/poo/safety/exec"
)

// CoreToolNames is the list of the tools the core adds by itself, for the
// tests that check the settings refuse to disable one.
var CoreToolNames = coreToolNames

// MCPServerNames is the servers the build's mcp manifests declare, in name
// order, for the tests that check which manifests a build loaded.
func (r *Runtime) MCPServerNames() []string {
	return r.mcpSet.Names()
}

// LSPServerNames is the servers the build's lsp manifests declare, in name
// order, for the tests that check which manifests a build loaded.
func (r *Runtime) LSPServerNames() []string {
	if r.lspSet == nil {
		return nil
	}
	return r.lspSet.Names()
}

// ProfileHooks is the hook chain a profile resolves to, for the tests that
// check inheritance and opt-out.
func (r *Runtime) ProfileHooks(name string) []string {
	return slices.Clone(r.resolvedProfiles[name].hooks)
}

// CodexReasoning is the reasoning level a Codex request falls back to, for
// the tests that check it never lands on a mode.
func (r *Runtime) CodexReasoning(model core.ModelInfo) string {
	return r.codexReasoning(model)
}

// ModelAPIKey is the key the runtime sends for a model, for the tests that check
// which credential an endpoint resolves to.
//
// The model is resolved the way a transport's is, so the answer includes the
// catalog's own resolution of the provider.
func (r *Runtime) ModelAPIKey(name string) string {
	model, err := r.Catalog.Resolve(name)
	if err != nil {
		return ""
	}
	return r.EndpointKey(model)
}

// RegisterStoreBackendForTest registers a store opener for a test and
// returns the cleanup that restores the previous entry, so a test that
// registers a backend of its own leaves the registry the way it found
// it.
func RegisterStoreBackendForTest(name string, fn StoreOpener) func() {
	return registerStoreBackendForTest(name, storeBackendEntry{opener: fn})
}

// RegisterDirlessStoreBackendForTest registers a dir-less store opener
// for a test and returns the cleanup that restores the previous entry.
func RegisterDirlessStoreBackendForTest(name string, fn StoreOpener) func() {
	return registerStoreBackendForTest(name, storeBackendEntry{opener: fn, dirless: true})
}

func registerStoreBackendForTest(name string, backend storeBackendEntry) func() {
	storeBackendsMu.Lock()
	prev, hadPrev := storeBackends[name]
	storeBackends[name] = backend
	storeBackendsMu.Unlock()
	return func() {
		storeBackendsMu.Lock()
		defer storeBackendsMu.Unlock()
		if hadPrev {
			storeBackends[name] = prev
		} else {
			delete(storeBackends, name)
		}
	}
}

// LaunchChatReasoning is the launch's reasoning forcing, for the tests
// that pin which wire spelling the forcing keeps.
var LaunchChatReasoning = launchChatReasoning

// LSPSetLookup returns one server from the set the build's lsp
// manifests loaded, for the tests that check what the build kept.
func (r *Runtime) LSPSetLookup(name string) (lspmanifest.Server, bool) {
	if r.lspSet == nil {
		return lspmanifest.Server{}, false
	}
	return r.lspSet.Lookup(name)
}

// ToolEnvScrub is the rule the tools' children are scrubbed with, for
// the tests that check what the build kept from the settings' env rules.
func (r *Runtime) ToolEnvScrub() exec.Scrub {
	return r.toolOptions.Scrub
}

// EnvScrub is the rule the session's MCP servers are launched with, for
// the tests that compare it against the tools' rule.
func (r *Runtime) EnvScrub() exec.Scrub {
	return r.envScrub
}
