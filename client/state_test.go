package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
	"github.com/umpire-tools/umpire-go"
)

// stateFixture is one snapshot a client renders from, with what the derivation
// must answer for it.
//
// The file is the contract a port in another language is held to: the state is
// the document a client holds, the conditions are client.Conditions' answer,
// and the expectation is what the derived values come to. Every value divides
// exactly, so a port compares them without a tolerance.
type stateFixture struct {
	// About says what the snapshot is a snapshot of.
	About string `json:"about"`
	// State is the document: the wire's fields and the client's own alike.
	State State `json:"state"`
	// Expect is what the derived values come to.
	Expect struct {
		CacheHitRate   float64 `json:"cache_hit_rate"`
		ContextPercent float64 `json:"context_percent"`
	} `json:"expect"`
	// Conditions is the map Conditions derives from the state.
	Conditions map[string]any `json:"conditions"`
}

// loadFixtures reads every state fixture, in file-name order.
func loadFixtures(t *testing.T) map[string]stateFixture {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "state", "*.json"))
	if err != nil {
		t.Fatalf("listing the state fixtures: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no state fixtures")
	}
	out := make(map[string]stateFixture, len(paths))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		var fixture stateFixture
		if err := json.Unmarshal(raw, &fixture); err != nil {
			t.Fatalf("decoding %s: %v", path, err)
		}
		if fixture.About == "" || len(fixture.Conditions) == 0 {
			t.Fatalf("%s does not say what it is or what it derives", path)
		}
		out[filepath.Base(path)] = fixture
	}
	return out
}

// TestTheDerivedValuesMatchTheirFixtures holds the values the wire's live state
// does not carry, but a client draws, to the snapshots a client is expected to
// render.
func TestTheDerivedValuesMatchTheirFixtures(t *testing.T) {
	for name, fixture := range loadFixtures(t) {
		t.Run(name, func(t *testing.T) {
			if got, want := fixture.State.CacheHitRate(), fixture.Expect.CacheHitRate; got != want {
				t.Errorf("the cache hit rate is %v, want %v", got, want)
			}
			if got, want := fixture.State.ContextPercent(), fixture.Expect.ContextPercent; got != want {
				t.Errorf("the context percent is %v, want %v", got, want)
			}
		})
	}
}

// TestConditionsMatchTheirFixtures pins the conditions each snapshot answers,
// so the same state reads the same in every language that renders it.
func TestConditionsMatchTheirFixtures(t *testing.T) {
	for name, fixture := range loadFixtures(t) {
		t.Run(name, func(t *testing.T) {
			got, err := json.Marshal(Conditions(fixture.State))
			if err != nil {
				t.Fatalf("encoding the derived conditions: %v", err)
			}
			want, err := json.Marshal(fixture.Conditions)
			if err != nil {
				t.Fatalf("encoding the fixture's conditions: %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("the conditions are\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// intentTable returns the base intent table as an engine.
func intentTable(t *testing.T) *umpire.Umpire {
	t.Helper()
	schema, err := umpire.ParseSchema(base.Intents)
	if err != nil {
		t.Fatalf("the base intent table is not an umpire schema: %v", err)
	}
	engine, err := umpire.NewFromSchema(schema)
	if err != nil {
		t.Fatalf("the base intent table does not build: %v", err)
	}
	return engine
}

// TestTheIntentTableFollowsTheDerivedConditions reads the table the way the
// host does: the conditions a snapshot derives, plus the outstanding ask the
// client supplies, decide each intent, and an unavailable intent says why.
//
// The table is data, so nothing in Go ties an intent to a condition; this is
// what notices when one side moves and the other does not.
func TestTheIntentTableFollowsTheDerivedConditions(t *testing.T) {
	engine := intentTable(t)
	for name, fixture := range loadFixtures(t) {
		t.Run(name, func(t *testing.T) {
			derived := Conditions(fixture.State)
			conditions := map[string]any{}
			for condition, value := range derived {
				conditions[condition] = value
			}
			conditions[ConditionAskOutstanding] = false

			prompt, steer := derived["prompt_available"].(bool), derived["steer_available"].(bool)
			want := map[string]bool{
				"prompt.submit":   prompt,
				"run.steer":       steer,
				"run.cancel":      derived["run_active"].(bool),
				"run.background":  derived["call_backgroundable"].(bool),
				"job.cancel":      derived["jobs_running"].(bool),
				"model.select":    prompt,
				"reasoning.set":   prompt && derived["reasoning_settable"].(bool),
				"reasoning.cycle": prompt && derived["reasoning_cyclable"].(bool),
				"form.open":       true,
				"ask.allow":       false,
				"ask.deny":        false,
			}

			held, err := engine.Check(map[string]any{}, conditions, nil)
			if err != nil {
				t.Fatalf("checking the intent table: %v", err)
			}
			for intent, enabled := range want {
				got, ok := held[intent]
				if !ok {
					t.Fatalf("the table has no %q", intent)
				}
				if got.Enabled != enabled {
					t.Errorf("%s is enabled=%v, want %v", intent, got.Enabled, enabled)
				}
				if !got.Enabled && got.Reason == "" {
					t.Errorf("%s is unavailable and says nothing about why", intent)
				}
			}

			// The ask is the one condition the client adds, and holding one
			// moves the protected intents and nothing else.
			conditions[ConditionAskOutstanding] = true
			answered, err := engine.Check(map[string]any{}, conditions, nil)
			if err != nil {
				t.Fatalf("checking the intent table with an ask held: %v", err)
			}
			for intent, enabled := range want {
				if intent == "ask.allow" || intent == "ask.deny" {
					enabled = true
				}
				if got := answered[intent].Enabled; got != enabled {
					t.Errorf("with an ask held %s is enabled=%v, want %v", intent, got, enabled)
				}
			}
		})
	}
}

// TestAStateEncodesTheWireDocumentAndTheClientFields covers the shape a host
// hands on: the snapshot encodes as the server wrote it, and the fields only
// the client knows are beside it rather than lost to the snapshot's own
// encoder.
func TestAStateEncodesTheWireDocumentAndTheClientFields(t *testing.T) {
	state := State{
		LiveState: protocol.LiveState{
			Session:   protocol.LiveSession{ID: "sess-1", WorkingDir: "/work"},
			Admission: "open",
			Asks:      map[string]protocol.LiveAsk{},
			Calls:     map[string]protocol.LiveCall{"call-1": {Tool: "bash", Eligible: true}},
			Jobs:      map[string]protocol.LiveJob{},
			Results:   map[string]protocol.LiveResult{},
			Feeds:     map[string]protocol.LiveFeed{},
			Rev:       3,
		},
	}
	roles := protocol.ModelRoles{Chat: "chat-model", Decider: "decider-model"}
	state.Roles = roles
	git := Git{Branch: "main", Ahead: 2, Untracked: 1}
	state.ApplyGit(git)
	state.ApplyCatalog(protocol.ModelsResult{Models: []protocol.ModelInfo{
		{Name: "chat-model", ReasoningMode: "effort", ReasoningLevels: []string{"low", "high"}, InputLimit: 24000, ContextLimit: 200000},
		{Name: "budget-model", ReasoningMode: "budget"},
	}})

	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("encoding the state: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decoding the state's document: %v", err)
	}
	for _, field := range []string{"session", "admission", "calls", "rev", "roles", "git", "catalog"} {
		if _, ok := document[field]; !ok {
			t.Errorf("the state's document has no %q:\n%s", field, encoded)
		}
	}

	var back State
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("decoding the state: %v", err)
	}
	if back.Session.WorkingDir != "/work" {
		t.Errorf("the working directory came back as %q, want the snapshot's own", back.Session.WorkingDir)
	}
	if back.Git == nil || *back.Git != git {
		t.Errorf("the repository came back as %+v, want %+v", back.Git, git)
	}
	if got := back.Catalog["chat-model"]; got.ReasoningMode != "effort" ||
		len(got.ReasoningLevels) != 2 || got.InputLimit != 24000 || got.ContextLimit != 200000 {
		t.Errorf("the chat model's catalog entry came back as %+v", got)
	}
	if got := back.Catalog["budget-model"]; got.ReasoningMode != "budget" || len(got.ReasoningLevels) != 0 {
		t.Errorf("the budget model's catalog entry came back as %+v", got)
	}
	if back.Roles != roles {
		t.Errorf("the roles came back as %+v, want %+v", back.Roles, roles)
	}
}
