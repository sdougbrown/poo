package client

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/client/base"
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
