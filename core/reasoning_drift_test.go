package core

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestTheProtocolLevelNamesMatchTheCore pins the two copies of the
// reasoning level vocabulary to each other: the core refuses levels by
// this list, and the wire carries it, so a copy that drifts is a
// refusal that names levels the other side does not know.
func TestTheProtocolLevelNamesMatchTheCore(t *testing.T) {
	if !slices.Equal(ReasoningLevelNames, protocol.ReasoningLevelNames) {
		t.Errorf("the core's levels are %v, the protocol's are %v",
			ReasoningLevelNames, protocol.ReasoningLevelNames)
	}
}

// TestTheProtocolOffWordsMatchTheCore pins the off words to the same
// rule: the client's cycle reads the protocol's copy, and the wire's
// off paths read the core's, so a spelling added to one copy only
// leaves the other side treating it as a level of thinking.
func TestTheProtocolOffWordsMatchTheCore(t *testing.T) {
	if !slices.Equal(ReasoningOffWords, protocol.ReasoningOffWords) {
		t.Errorf("the core's off words are %v, the protocol's are %v",
			ReasoningOffWords, protocol.ReasoningOffWords)
	}
}

// TestTheSettingsSchemaTakesTheCoreLevels pins the settings schema's
// reasoning pattern to the core's list: every level the core knows the
// schema accepts, and every name the schema accepts is a level the
// core knows — a level added to one copy without the other is a
// setting that loads and is then refused, or the reverse.
func TestTheSettingsSchemaTakesTheCoreLevels(t *testing.T) {
	schema, err := os.ReadFile("../config/schema/settings.umpire.json")
	if err != nil {
		t.Fatalf("reading the schema: %v", err)
	}
	var doc struct {
		Rules []struct {
			Field   string `json:"field"`
			Op      string `json:"op"`
			Pattern string `json:"pattern"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(schema, &doc); err != nil {
		t.Fatalf("parsing the schema: %v", err)
	}
	var re *regexp.Regexp
	for _, rule := range doc.Rules {
		if rule.Field == "reasoning.chat" && rule.Op == "matches" {
			re, err = regexp.Compile(rule.Pattern)
			if err != nil {
				t.Fatalf("the schema's pattern does not compile: %v", err)
			}
			break
		}
	}
	if re == nil {
		t.Fatal("the schema holds no reasoning.chat matches rule")
	}
	for _, level := range ReasoningLevelNames {
		if !re.MatchString(level) {
			t.Errorf("the schema's pattern refuses the level %q", level)
		}
	}
	for _, level := range protocol.ReasoningLevelNames {
		if !re.MatchString(level) {
			t.Errorf("the schema's pattern refuses the wire level %q", level)
		}
	}
	// The persistent mode is the one level a model declares for itself:
	// the schema takes it while ReasoningLevelNames does not list it.
	if slices.Contains(ReasoningLevelNames, ReasoningLevelPersistent) {
		t.Errorf("the persistent level is in ReasoningLevelNames, want it declared per model")
	}
	if !re.MatchString(ReasoningLevelPersistent) {
		t.Errorf("the schema's pattern refuses the persistent level")
	}
	// The pattern has to refuse what the core refuses, not just accept
	// what it accepts: a word that is neither a level nor a budget.
	if re.MatchString("bogus") {
		t.Errorf("the schema's pattern accepts %q, which the core does not know", "bogus")
	}
	// The budget arm takes positive numbers only: ParseReasoning refuses a
	// zero budget, and a pattern that accepted it would load a setting the
	// session then rejects.
	if !re.MatchString("4096") {
		t.Errorf("the schema's pattern refuses a token budget: %s", re.String())
	}
	if re.MatchString("0") {
		t.Errorf("the schema's pattern takes a zero budget: %s", re.String())
	}
}

// TestForcesEffortControlTakesTheLevelsBesideTheSettings pins the
// forcing predicate to the canonical list: every level the core knows
// but "default" and "off" forces the effort control, the two settings
// beside the list never do, and normalization means a word typed in any
// case reads as itself. A level added to ReasoningLevelNames lands here
// for free, and a copy that drifts from the list fails this test.
func TestForcesEffortControlTakesTheLevelsBesideTheSettings(t *testing.T) {
	for _, level := range ReasoningLevelNames {
		want := level != "default" && level != "off"
		if got := ForcesEffortControl(strings.ToUpper(level)); got != want {
			t.Errorf("ForcesEffortControl(%q) is %v, want %v", level, got, want)
		}
	}
	for _, beside := range []string{"", "  ", "4096", "gibberish"} {
		if ForcesEffortControl(beside) {
			t.Errorf("ForcesEffortControl(%q) is true, want false", beside)
		}
	}
}
