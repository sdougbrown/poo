package client

import (
	"slices"
	"strings"

	"github.com/sdougbrown/poo/wire/protocol"
)

// NextReasoningLevel is the level a reasoning cycle moves to: the next of
// the model's declared levels after the current one, wrapping, or — for a
// model that declares none and still cycles — the next of the named levels
// poo knows. The last result is false for a model whose reasoning a cycle
// cannot move: one that takes a token budget, or that does not control its
// reasoning at all. Level names compare without case, the way a catalog's
// names arrive.
func NextReasoningLevel(declared []string, current, mode string) (string, bool) {
	levels := declared
	if len(levels) == 0 {
		switch mode {
		case protocol.ReasoningModeBudget, protocol.ReasoningModeNone:
			return "", false
		}
		levels = protocol.ReasoningLevelNames
	}
	// The two off words are one setting, so a rung matches the current
	// level when the names are equal or when both are off words: a session
	// holding either spelling climbs past the model's declared spelling of
	// off, and the rung it lands on is the list's own word.
	currentIsOff := slices.Contains(protocol.ReasoningOffWords, strings.ToLower(strings.TrimSpace(current)))
	for i, level := range levels {
		name := strings.ToLower(strings.TrimSpace(level))
		if strings.EqualFold(level, current) ||
			(currentIsOff && slices.Contains(protocol.ReasoningOffWords, name)) {
			return levels[(i+1)%len(levels)], true
		}
	}
	return levels[0], true
}
