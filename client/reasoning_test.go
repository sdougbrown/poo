package client

import (
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestTheReasoningCycleClimbsOneRule covers the cycle every surface shares:
// a model's declared levels climb in order and wrap, a model that declares
// none climbs the named levels poo knows, level names compare without case,
// and a model that takes a budget or controls nothing has no next level.
func TestTheReasoningCycleClimbsOneRule(t *testing.T) {
	declared := []string{"off", "low", "high"}
	level, ok := NextReasoningLevel(declared, "low", protocol.ReasoningModeEffort)
	if !ok || level != "high" {
		t.Fatalf("the cycle from low gave %q (ok=%v), want high", level, ok)
	}
	if level, ok = NextReasoningLevel(declared, "HIGH", protocol.ReasoningModeEffort); !ok || level != "off" {
		t.Fatalf("the cycle from high wrapped to %q (ok=%v), want off", level, ok)
	}
	if level, ok = NextReasoningLevel(nil, protocol.ReasoningLevelNames[0], protocol.ReasoningModeToggle); !ok || level != protocol.ReasoningLevelNames[1] {
		t.Fatalf("a toggle model's cycle gave %q (ok=%v), want the named climb", level, ok)
	}
	// A session's level the model does not declare — "off" against a model
	// that names no off — starts the climb from the lowest.
	if level, ok = NextReasoningLevel([]string{"low", "high"}, "off", protocol.ReasoningModeEffort); !ok || level != "low" {
		t.Fatalf("the cycle from an undeclared level gave %q (ok=%v), want low", level, ok)
	}
	if _, ok = NextReasoningLevel(nil, "", protocol.ReasoningModeBudget); ok {
		t.Error("a budget model has a next level")
	}
	if _, ok = NextReasoningLevel(nil, "", protocol.ReasoningModeNone); ok {
		t.Error("a model without reasoning control has a next level")
	}
}

// TestTheReasoningCycleSpellsOffOneWay covers the off words being one
// setting: a session holding one spelling climbs past the list's other
// spelling of it. All four combinations of the session's word and the
// list's retained word land on the rung after the off word.
func TestTheReasoningCycleSpellsOffOneWay(t *testing.T) {
	for _, current := range []string{"off", "none"} {
		declared := []string{"off", "low", "high"}
		if level, ok := NextReasoningLevel(declared, current, protocol.ReasoningModeEffort); !ok || level != "low" {
			t.Errorf("the cycle from %s past off gave %q (ok=%v), want low", current, level, ok)
		}
		declared = []string{"none", "low", "high"}
		if level, ok := NextReasoningLevel(declared, current, protocol.ReasoningModeEffort); !ok || level != "low" {
			t.Errorf("the cycle from %s past none gave %q (ok=%v), want low", current, level, ok)
		}
	}
	// The wrapping climb lands on the list's own spelling, and the rung
	// after it is the first level.
	if level, ok := NextReasoningLevel([]string{"none", "low", "high"}, "high", protocol.ReasoningModeEffort); !ok || level != "none" {
		t.Errorf("the cycle from high wrapped to %q (ok=%v), want none", level, ok)
	}
}
