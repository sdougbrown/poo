package genschema

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestThePublishedSchemaMatchesTheTypes regenerates the schema and
// compares it with the checked-in file: a protocol type that changed
// without the schema being regenerated fails here, and the fix is
// `go run ./cmd/poo-schema` in the same change.
func TestThePublishedSchemaMatchesTheTypes(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	path := filepath.Join("..", "..", SchemaPath)
	checked, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the published schema: %v — run `go run ./cmd/poo-schema` and check the file in", err)
	}
	if !bytes.Equal(generated, checked) {
		t.Errorf("the published schema drifted from the protocol types: run `go run ./cmd/poo-schema` and check %s in", SchemaPath)
	}
}

func TestAttachmentSourcesMatchTheWire(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	var schema any
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		images string
		valid  bool
	}{
		{`[{"data":"iVBORw0KGgo="}]`, true},
		{`[{"blob_id":"photo"}]`, true},
		{`[{"media_type":"image/png","data":"iVBORw0KGgo="},{"media_type":"image/png","blob_id":"photo"}]`, true},
		{`[{"media_type":"image/png"}]`, false},
		{`[{"data":"iVBORw0KGgo=","blob_id":"photo"}]`, false},
		{`[{"blob_id":"photo"},{}]`, false},
		{`[{"data":[1,2]}]`, false},
		{`[{"data":null}]`, false},
		{`[{"blob_id":42}]`, false},
		{`[{"blob_id":""}]`, false},
		{`[{"blob_id":" \t\n\u2003"}]`, false},
		{`[{"blob_id":"\u0085"}]`, false},
		{`[{"blob_id":"\ufeff"}]`, true},
		{`[{"blob_id":" photo "}]`, true},
		{`[{"blob_id":"photo","extra":true}]`, false},
	} {
		params := json.RawMessage(`{"session_id":"s1","text":"look","attachments":` + tc.images + `}`)
		var value any
		if err := json.Unmarshal(params, &value); err != nil {
			t.Fatal(err)
		}
		for method, dst := range map[string]any{
			protocol.MethodRunPrompt:  &protocol.PromptParams{},
			protocol.MethodRunMessage: &protocol.MessageParams{},
		} {
			req := map[string]any{"jsonrpc": "2.0", "method": method, "id": "c1", "params": value}
			schemaErr := Validate(schema, req)
			wireErr := protocol.DecodeParams(params, dst)
			if (schemaErr == nil) != tc.valid || (wireErr == nil) != tc.valid {
				t.Errorf("%s %s: want valid=%t, schema: %v, decoder: %v", method, tc.images, tc.valid, schemaErr, wireErr)
			}
		}
	}
}

// TestTheSchemaAcceptsEveryLiveStateForm fits a state into its three
// forms and validates each against the generated schema: the state's
// definition is the one of the three the wire carries, and a form the
// schema refuses is a drift the fitted traffic may not exercise.
func TestTheSchemaAcceptsEveryLiveStateForm(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	var schema any
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	liveState := schema.(map[string]any)["$defs"].(map[string]any)["LiveState"]

	// A state with every collection a full one carries, large enough
	// that a budget one byte under its encoding forces the summary, and
	// a budget of one byte forces the minimal.
	state := protocol.LiveState{
		Session: protocol.LiveSession{
			ID: "s1", Mode: "logged", WorkingDir: "/tmp/work", RecordsDir: "/tmp/records",
		},
		Admission: "open",
		Run:       &protocol.LiveRun{ID: "r1", Phase: "active"},
		Asks: map[string]protocol.LiveAsk{
			"a1": {Tool: "bash", Summary: "the summary", Class: "side_effecting", Deadline: "2026-01-01T00:00:00Z"},
		},
		Calls:   map[string]protocol.LiveCall{"h1": {Tool: "bash", Eligible: true, Live: true}},
		Jobs:    map[string]protocol.LiveJob{"j1": {Tool: "bash", Handle: "h1", RunID: "r1", Status: "running"}},
		Results: map[string]protocol.LiveResult{"i1": {OriginKind: "job", Origin: "j1", State: "delivered"}},
		Feeds: map[string]protocol.LiveFeed{
			"f1": {Name: "feed", Scope: map[string]string{"k": "v"}, Kind: "messages", Status: "running", Attempt: 1},
		},
		Model:   protocol.LiveModel{Chat: "the-model", ReasoningLevels: []string{"low", "high"}, ContextLimit: 32768},
		Context: protocol.LiveContext{Limit: 32768},
		Usage:   protocol.LiveUsage{Input: 10, Output: 20, CacheRead: 30},
		Asides:  []protocol.LiveAside{},
		Rev:     1,
	}
	fullEncoded, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("encoding the full state: %v", err)
	}
	summary, _ := state.Fit(len(fullEncoded) - 1)
	minimal, _ := state.Fit(1)
	for name, form := range map[string]protocol.LiveState{
		"full": state, "summary": summary, "minimal": minimal,
	} {
		encoded, err := json.Marshal(form)
		if err != nil {
			t.Fatalf("encoding the %s form: %v", name, err)
		}
		var document any
		if err := json.Unmarshal(encoded, &document); err != nil {
			t.Fatalf("decoding the %s form: %v", name, err)
		}
		if err := validate(liveState, schema, document, ""); err != nil {
			t.Errorf("the schema refuses the %s live-state form: %v", name, err)
		}
	}
}

// TestTheValidatorJudgesANullByItsMark covers the null rule on
// references: a required field's bare reference refuses a null, the
// exact drift between what the contract requires and what the wire
// carried that the validator exists to fail.
func TestTheValidatorJudgesANullByItsMark(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	var schema any
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	// run.settled's detail is a required struct field the schema gives
	// a bare reference to.
	required := map[string]any{
		"jsonrpc": "2.0", "method": "event",
		"params": map[string]any{
			"session_id": "s1", "seq": float64(1), "type": "run.settled", "run_id": "r1", "detail": nil,
		},
	}
	if err := Validate(schema, required); err == nil {
		t.Error("the validator accepted a null where the contract requires an object")
	}
}

// TestTheValidatorRefusesAKeywordItDoesNotKnow covers the guard the
// package promises: a keyword the generator starts emitting without
// the validator following fails loudly rather than passing silently.
func TestTheValidatorRefusesAKeywordItDoesNotKnow(t *testing.T) {
	err := Validate(map[string]any{"type": "string", "pattern": "^a"}, "a")
	if err == nil || !strings.Contains(err.Error(), "does not know") {
		t.Errorf("validating against an unknown keyword: %v, want a failure naming it", err)
	}
}

// TestEveryMethodHasAShape covers the method table against the method
// constants: a method the package declares that the table does not name
// has no schema, so the two are checked against each other.
func TestEveryMethodHasAShape(t *testing.T) {
	constants := []string{
		protocol.MethodInitialize,
		protocol.MethodSessionCreate,
		protocol.MethodSessionLoad,
		protocol.MethodSessionAttach,
		protocol.MethodSessionDetach,
		protocol.MethodSessionResumeRun,
		protocol.MethodSessionFork,
		protocol.MethodSessionList,
		protocol.MethodSessionToolInput,
		protocol.MethodSessionGet,
		protocol.MethodSessionRename,
		protocol.MethodSessionConfigure,
		protocol.MethodSessionFocus,
		protocol.MethodSessionClose,
		protocol.MethodSessionHistory,
		protocol.MethodSessionLiveState,
		protocol.MethodSessionLiveStateChanged,
		protocol.MethodPermissionResolved,
		protocol.MethodModelsList,
		protocol.MethodRunPrompt,
		protocol.MethodRunMessage,
		protocol.MethodRunInspect,
		protocol.MethodRunCancel,
		protocol.MethodRunBackground,
		protocol.MethodJobCancel,
		protocol.MethodSettingsGet,
		protocol.MethodPermissionAsk,
		protocol.MethodEvent,
		protocol.MethodViewOpen,
		protocol.MethodViewResize,
		protocol.MethodViewIntent,
		protocol.MethodViewForm,
		protocol.MethodViewFormSubmit,
		protocol.MethodViewClose,
		protocol.MethodViewUpdate,
	}
	for _, method := range constants {
		if _, ok := protocol.Methods[method]; !ok {
			t.Errorf("the method %q has no entry in the method table", method)
		}
	}
	for name := range protocol.Methods {
		known := false
		for _, method := range constants {
			if name == method {
				known = true
				break
			}
		}
		if !known {
			t.Errorf("the method table names %q, which the package does not declare", name)
		}
	}
}

// TestTheSchemaIsWellFormed covers the generated schema itself: it is
// valid JSON, and every local reference it carries resolves to a
// definition the file holds.
func TestTheSchemaIsWellFormed(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	oneOf, ok := schema["oneOf"].([]any)
	if !ok || len(oneOf) == 0 {
		t.Fatal("the schema names no alternatives")
	}
	defs, ok := schema["$defs"].(map[string]any)
	if !ok || len(defs) < 2 {
		t.Fatalf("the schema holds %v definitions, want the methods and the events at least", len(defs))
	}
	if _, ok := defs["events"]; !ok {
		t.Error("the schema holds no event definitions")
	}
	if _, ok := defs["methods"]; !ok {
		t.Error("the schema holds no method definitions")
	}
	for _, ref := range references(schema) {
		if !strings.HasPrefix(ref, "#/$defs/") {
			t.Errorf("the schema references %q, which is not a local definition", ref)
			continue
		}
		if !resolves(defs, strings.TrimPrefix(ref, "#/$defs/")) {
			t.Errorf("the schema references %q, which does not resolve", ref)
		}
	}
}

// TestTheSchemaAcceptsTheRecordedTraffic validates every line of the
// recorded conformance fixtures against the generated schema: the
// schema and the traffic are generated from the same types, and a
// schema that a real exchange fails is a drift the generator made.
//
// The fixtures hold the probe lines a flow sends for the binary to
// refuse, whose params are not an object the contract reads; they are
// skipped, and the failures the binary answered are not the schema's
// to accept.
func TestTheSchemaAcceptsTheRecordedTraffic(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	var schema any
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	path := filepath.Join("..", "..", "docs", docsSchemaPath, "fixtures", "conformance.ndjson")
	lines, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the fixtures: %v", err)
	}
	probes := 0
	for n, line := range strings.Split(string(lines), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var message map[string]any
		if err := json.Unmarshal([]byte(line), &message); err != nil {
			t.Errorf("fixture line %d is not JSON: %v", n+1, err)
			continue
		}
		if params, ok := message["params"]; ok && !isJSONObject(params) {
			// A probe the flow sent for the binary to refuse.
			probes++
			continue
		}
		params, _ := message["params"].(map[string]any)
		if _, refused := params["not_a_field"]; refused {
			// The suite's unknown-field probe: the binary refuses it,
			// and the schema agreeing is the contract, not a drift.
			probes++
			continue
		}
		if err := Validate(schema, message); err != nil {
			t.Errorf("fixture line %d does not match the schema: %v\n%s", n+1, err, line)
		}
	}
	if probes == 0 {
		t.Error("the fixtures hold no refused probe, want the recorded refusals")
	}
}

// docsSchemaPath is where the published schema lives under docs/.
const docsSchemaPath = "public/schema"

// isJSONObject reports whether a decoded value is a JSON object.
func isJSONObject(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

// resolves reports whether a JSON-pointer path into the definitions
// names something the definitions hold.
func resolves(defs map[string]any, pointer string) bool {
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	var current any = defs
	for _, part := range parts {
		object, ok := current.(map[string]any)
		if !ok {
			return false
		}
		current, ok = object[part]
		if !ok {
			return false
		}
	}
	return true
}

// references walks a decoded schema and returns every $ref it holds.
func references(value any) []string {
	switch value := value.(type) {
	case map[string]any:
		var refs []string
		for key, item := range value {
			if key == "$ref" {
				if ref, ok := item.(string); ok {
					refs = append(refs, ref)
				}
				continue
			}
			refs = append(refs, references(item)...)
		}
		return refs
	case []any:
		var refs []string
		for _, item := range value {
			refs = append(refs, references(item)...)
		}
		return refs
	}
	return nil
}
