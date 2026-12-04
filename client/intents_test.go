package client

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestEveryIntentInTheBaseTableHasARoute covers the table's one rule: an
// intent the base table names, but the protected ones, has a route here —
// and a route names an intent the table has. A gap either way fails here
// instead of eating a key on one surface while the other works.
func TestEveryIntentInTheBaseTableHasARoute(t *testing.T) {
	var schema struct {
		Fields map[string]json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(base.Intents, &schema); err != nil {
		t.Fatalf("the base intent table does not read: %v", err)
	}
	for intent := range schema.Fields {
		switch intent {
		case "ask.allow", "ask.deny":
			// Consent is the person's at the client's own ask UI; no
			// route answers them.
			continue
		case "form.open":
			// The forms are a surface still to come: the table names
			// the intent, and the routing lands with the form surface.
			continue
		}
		if _, ok := intentRoutes[intent]; !ok {
			t.Errorf("the base table names %s, which the client does not route", intent)
		}
	}
	for intent := range intentRoutes {
		if _, ok := schema.Fields[intent]; !ok {
			t.Errorf("the client routes %s, which the base table does not name", intent)
		}
	}
}

// TestReasoningReadsTheCatalogTheAvailabilityReads covers the level list a
// reasoning intent judges by: the catalog's for the chat model when it
// lists it, even when the snapshot's own model row carries none — the
// fitted summaries drop the row, and the check must not no-op with it.
func TestReasoningReadsTheCatalogTheAvailabilityReads(t *testing.T) {
	state := State{LiveState: protocol.LiveState{
		Session:   protocol.LiveSession{ID: "s1"},
		Admission: "open",
		Model:     protocol.LiveModel{Chat: "flash", Reasoning: "low"},
	}}
	state.ApplyCatalog(protocol.ModelsResult{Models: []protocol.ModelInfo{{
		Name:            "flash",
		Ops:             []string{"chat"},
		ReasoningMode:   "effort",
		ReasoningLevels: []string{"low", "high"},
	}}})
	r := Router{SessionID: "s1", State: state}

	method, params, rerr := RouteIntent(r, "reasoning.set", []byte(`{"level":"high"}`))
	if rerr != nil {
		t.Fatalf("reasoning.set of a catalog level: %v", rerr)
	}
	if method != protocol.MethodSessionConfigure {
		t.Errorf("reasoning.set routed %s", method)
	}
	configured := params.(protocol.ConfigureParams)
	if configured.Reasoning != "high" {
		t.Errorf("reasoning.set routed the level %q, want high", configured.Reasoning)
	}

	if _, _, rerr = RouteIntent(r, "reasoning.set", []byte(`{"level":"maximal"}`)); rerr == nil {
		t.Error("reasoning.set of a level the catalog does not declare routed")
	}

	if _, params, rerr = RouteIntent(r, "reasoning.cycle", []byte(`{}`)); rerr != nil {
		t.Fatalf("reasoning.cycle: %v", rerr)
	}
	if got := params.(protocol.ConfigureParams).Reasoning; got != "high" {
		t.Errorf("reasoning.cycle climbed to %q, want high", got)
	}
}
