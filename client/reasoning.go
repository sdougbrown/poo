package client

import (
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
	for i, level := range levels {
		if strings.EqualFold(level, current) {
			return levels[(i+1)%len(levels)], true
		}
	}
	return levels[0], true
}
