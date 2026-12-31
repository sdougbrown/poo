package exec

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Scrub describes how a child environment is built.
//
// The environment a command gets is the session's environment minus the
// names the operator asked to keep out of it. The rules are the ones
// the plan names: the variables an endpoint's key is read from, the
// globs the operator listed, and the names the operator wants to pass
// through and nothing else.
type Scrub struct {
	// Names are the exact names of the variables to remove.
	Names []string
	// Globs are the glob patterns of the names to remove. A pattern
	// is matched against the name of the variable, so "AWS_*" removes
	// every variable whose name starts with AWS_.
	Globs []string
	// Passthrough limits the environment to exactly these names when
	// it is not empty. A name that is scrubbed as well is still gone.
	Passthrough []string
	// Set are the literal variables added to the environment, replacing
	// a same-named entry the base held. They are applied after the
	// scrub, so a name that is scrubbed as well still arrives — set,
	// not inherited.
	Set map[string]string
}

// Empty reports whether the rules change nothing.
func (s Scrub) Empty() bool {
	return len(s.Names) == 0 && len(s.Globs) == 0 && len(s.Passthrough) == 0 && len(s.Set) == 0
}

// ChildEnv returns the environment for the child process.
//
// A nil base means the parent's own environment. The scrubbed names are
// removed from whichever base is used, so an API key never reaches the
// shell.
func ChildEnv(base []string, scrub []string) []string {
	if len(scrub) == 0 && base == nil {
		return nil
	}
	return ScrubEnv(base, Scrub{Names: scrub})
}

// ScrubEnv builds a child environment from a base.
//
// The base loses every scrubbed name and every name a scrubbed glob
// matches. With a passthrough list, the inherited environment holds
// exactly the names on it. The set variables pass it and are added
// regardless, in a sorted order that does not depend on the map's
// iteration.
//
// A nil base means the parent's own environment.
func ScrubEnv(base []string, scrub Scrub) []string {
	return scrubEnv(base, scrub, envNamesFold())
}

// envNamesFold reports whether environment variable names compare without
// regard to case. Windows names are case-insensitive; elsewhere they are
// exact.
func envNamesFold() bool {
	return runtime.GOOS == "windows"
}

// envNameKey returns the key a variable name compares under.
func envNameKey(name string, fold bool) string {
	if fold {
		return strings.ToUpper(name)
	}
	return name
}

// scrubEnv builds a child environment from a base with the platform's
// variable-name matching rule.
func scrubEnv(base []string, scrub Scrub, foldNames bool) []string {
	if base == nil {
		base = os.Environ()
	}
	if scrub.Empty() {
		return base
	}

	keep := passthroughSet(scrub.Passthrough, foldNames)
	var setKeys map[string]bool
	if foldNames && len(scrub.Set) > 0 {
		setKeys = make(map[string]bool, len(scrub.Set))
		for name := range scrub.Set {
			setKeys[envNameKey(name, true)] = true
		}
	}
	out := make([]string, 0, len(base)+len(scrub.Set))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if keep != nil && !keep[envNameKey(name, foldNames)] {
			continue
		}
		if scrubbed(name, scrub, foldNames) {
			continue
		}
		if _, set := scrub.Set[name]; set || (setKeys != nil && setKeys[envNameKey(name, true)]) {
			continue
		}
		out = append(out, kv)
	}
	for _, name := range slices.Sorted(maps.Keys(scrub.Set)) {
		out = append(out, name+"="+scrub.Set[name])
	}
	return out
}

// editorDefaults are the variables a tool child gets unless the scrub
// rule names them or a passthrough list claims the name: editors that
// do nothing, so a command never waits on a terminal the child lacks.
var editorDefaults = map[string]string{
	"GIT_EDITOR": ":",
	"EDITOR":     ":",
	"VISUAL":     ":",
}

// ChildEnvironment builds a tool child's environment: the editor
// defaults underneath the operator's set and passthrough rules.
func ChildEnvironment(base []string, scrub Scrub) []string {
	set := make(map[string]string, len(editorDefaults)+len(scrub.Set))
	for name, value := range editorDefaults {
		set[name] = value
	}
	for name, value := range scrub.Set {
		set[name] = value
	}
	for _, name := range scrub.Passthrough {
		delete(set, name)
	}
	rule := scrub
	rule.Set = set
	return ScrubEnv(base, rule)
}

// Lookup returns a lookup over an environment's NAME=value entries.
//
// A feed's or a tool's environment references are resolved through it,
// so a name the environment does not hold is one the reference cannot
// have. A nil environment means the host's own, the way it does for a
// child that inherits one.
func Lookup(environ []string) func(string) (string, bool) {
	if environ == nil {
		environ = os.Environ()
	}
	values := make(map[string]string, len(environ))
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		values[name] = value
	}
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

// The reference scopes a manifest's value may name. The session's own
// values are "session", and a feed instance's subscription values are
// "scope": the two words are cli-registry's, spelled here because this
// package resolves a reference without depending on the library's
// manifest types.
const (
	// sessionReferenceScope names the session's own values.
	sessionReferenceScope = "session"
	// scopeReferenceScope names the values a feed's subscription supplied.
	scopeReferenceScope = "scope"
)

// ValidSessionReference reports whether a session reference names a value
// the session scope carries: nil when it does, and the unknown-reference
// error when it does not. The manifest load's validation and the resolver
// answer through it, so the accepted names live in one place — the scope
// itself is spelled here alone.
// ObserveSocketReference is the session value a feed names to read this
// process's observer socket: `session:observe_socket`. Only a feed may name
// it, and naming it is the feed's opt-in to observation.
const ObserveSocketReference = "observe_socket"

// ValidFeedSessionReference is ValidSessionReference for a feed manifest,
// which may also name the observer socket.
func ValidFeedSessionReference(scope, name string) error {
	if scope == sessionReferenceScope && name == ObserveSocketReference {
		return nil
	}
	return ValidSessionReference(scope, name)
}

func ValidSessionReference(scope, name string) error {
	if scope != sessionReferenceScope {
		return fmt.Errorf("unknown reference scope %q", scope)
	}
	if name != "id" {
		return fmt.Errorf("unknown session reference %q", "session:"+name)
	}
	return nil
}

// SessionScope returns the resolver for a command's session references.
//
// A manifest's `session:id` reference resolves through it at the feed's
// launch or the tool's call, never when the settings load. The value it
// returns is the session's own ID, and a restored session answers with
// the same one. The ID is the caller's, so nothing the command says or
// does can change it. A reference to any other name fails: `id` is the
// only value the session scope carries.
func SessionScope(sessionID string) func(scope, name string) (string, error) {
	return ScopedResolver(sessionID, nil)
}

// ScopedResolver returns the resolver for a command's scoped references:
// the session's own values, and the values a feed's subscription named.
//
// A `session:id` reference resolves to the session's own ID, the way
// SessionScope resolves it. A `scope:NAME` reference resolves to the
// value the subscription supplied for that field, which is the value the
// feed's manifest declared and the model's call passed. A reference
// either scope does not carry fails: a command that runs with a value it
// was never given is worse than an attempt that does not start.
func ScopedResolver(sessionID string, values map[string]string) func(scope, name string) (string, error) {
	return func(scope, name string) (string, error) {
		if scope == scopeReferenceScope {
			value, ok := values[name]
			if !ok {
				return "", fmt.Errorf("unknown scope reference %q", scopeReferenceScope+":"+name)
			}
			return value, nil
		}
		if err := ValidSessionReference(scope, name); err != nil {
			return "", err
		}
		if sessionID == "" {
			return "", fmt.Errorf("no session id for the reference %q", "session:id")
		}
		return sessionID, nil
	}
}

// passthroughSet returns the names a passthrough list holds, or nil
// when the list is empty and everything is kept.
func passthroughSet(names []string, fold bool) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[envNameKey(name, fold)] = true
	}
	return set
}

// scrubbed reports whether a variable name is scrubbed.
func scrubbed(name string, scrub Scrub, fold bool) bool {
	for _, scrubbed := range scrub.Names {
		if envNameKey(name, fold) == envNameKey(scrubbed, fold) {
			return true
		}
	}
	for _, pattern := range scrub.Globs {
		// A pattern that does not compile matches nothing: a name is
		// never a pattern, so a bad pattern cannot remove it by
		// accident.
		if matched, err := filepath.Match(pattern, name); err == nil && matched {
			return true
		}
	}
	return false
}
