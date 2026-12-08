package config

import (
	"slices"

	"github.com/sdougbrown/poo/lsp"
	lspmanifest "github.com/sdougbrown/poo/lsp/manifest"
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

// LSPLocator is the locator the codegraph tool resolves through. The
// build builds none — the session's attach does — so a build-time read
// is always nil; the accessor exists for the tests that check that.
func (r *Runtime) LSPLocator() *lsp.Locator {
	return nil
}

// ProfileHooks is the hook chain a profile resolves to, for the tests that
// check inheritance and opt-out.
func (r *Runtime) ProfileHooks(name string) []string {
	return slices.Clone(r.resolvedProfiles[name].hooks)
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
	storeBackendsMu.Lock()
	prev, hadPrev := storeBackends[name]
	storeBackends[name] = fn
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
