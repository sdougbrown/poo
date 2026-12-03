// Package scopeschema holds the rules a feed's declaration answers to —
// the names and types a scope schema may use, the kinds and targets a feed
// may declare, and the options only a feed reaching the model may set —
// beside the two validators that check it: the manifest loader, which
// refuses a declaration it cannot read, and the session's declaration
// check, which refuses one it cannot honour.
//
// The two validators sit on either side of a boundary neither may cross:
// the core does not import the manifest loader, and the loader does not
// import the core. A rule both of them apply lives here, in one copy, so a
// feed the loader accepts is a feed the session can build.
package scopeschema

import (
	"slices"
	"strings"
)

// ScopeNamePattern is the expression a scope field's name must match. The
// name is what an `scope:NAME` binding and a subscription both spell, and
// the prompt prints it, so it stays a word.
const ScopeNamePattern = `^[a-z][a-z0-9_]*$`

// ScopeStringType is the only scope field type a scope schema may
// declare.
//
// A scope value reaches the feed as an environment variable's value, so it
// is a string: a field of another type would have no way to arrive.
const ScopeStringType = "string"

// MaxStateValueBytes is the maximum encoded byte size of a state feed's
// JSON value, shared between the feed runner and the session's live state.
const MaxStateValueBytes = 64 << 10

// The kinds a feed may produce, and the targets its output may reach.
// Both validators spell them from here, so a manifest and the spec it
// becomes name the same thing.
const (
	// KindMessages is a feed that emits discrete messages. It is the default.
	KindMessages = "messages"
	// KindState is a feed that publishes a current JSON value.
	KindState = "state"
	// TargetModel directs a feed's output to the model. It is the default.
	TargetModel = "model"
	// TargetView directs a feed's output to the view's live state.
	TargetView = "view"
)

// SupportedFeedTargets reports whether a feed that produces kind for the
// resolved targets is one the session runs.
//
// Support is one kind to one target: a messages feed reaches the model, and
// a state feed reaches the view. Every other pairing — a state feed to the
// model, a messages feed to the view, either kind to both — is not supported
// yet. Both validators refuse an unsupported pairing from this one rule, so
// a manifest the loader lets through is never one the build rejects.
func SupportedFeedTargets(kind string, targets []string) bool {
	return (kind == KindMessages && slices.Equal(targets, []string{TargetModel})) ||
		IsStateView(kind, targets)
}

// IsStateView reports whether kind and targets describe a state feed whose
// only target is the view's live state. The build asks this to know which
// feeds answer to the view's own rules: the model-only keys they refuse, and
// the fault one may carry in place of a runner.
func IsStateView(kind string, targets []string) bool {
	return kind == KindState && slices.Equal(targets, []string{TargetView})
}

// ModelOnlyKeys names the manifest keys only a feed reaching the model may
// set. A state feed targeting the view refuses every one of them, even at a
// zero value: nothing in its path reads the option, so a declaration that
// sets one has the wrong idea of where its output goes.
var ModelOnlyKeys = []string{"optional", "scope", "filter", "on_idle", "max_pending"}

// FirstModelOnlyKey reports which of names spells a model-only key, ignoring
// case, as a manifest's keys are read. It walks ModelOnlyKeys in their own
// order, so a declaration that sets two of them is named by the same one
// however the keys arrived.
func FirstModelOnlyKey(names []string) (string, bool) {
	for _, key := range ModelOnlyKeys {
		for _, name := range names {
			if strings.EqualFold(name, key) {
				return name, true
			}
		}
	}
	return "", false
}
