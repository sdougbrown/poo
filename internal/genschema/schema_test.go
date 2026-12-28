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

func TestTheSchemaAcceptsClientStateFixtures(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	var schema any
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	liveState := schema.(map[string]any)["$defs"].(map[string]any)["LiveState"]
	paths, err := filepath.Glob(filepath.Join("..", "..", "client", "testdata", "state", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("finding state fixtures: %v (found %d)", err, len(paths))
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fixture map[string]any
			if err := json.Unmarshal(data, &fixture); err != nil {
				t.Fatal(err)
			}
			state, ok := fixture["state"].(map[string]any)
			if !ok {
				t.Fatal("state is not an object")
			}
			// These fields belong to client.State, not the wire snapshot.
			delete(state, "roles")
			delete(state, "git")
			delete(state, "catalog")
			if err := validate(liveState, schema, state, "state"); err != nil {
				t.Errorf("state does not match the schema: %v", err)
			}
		})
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
		protocol.MethodSessionFeedInput,
		protocol.MethodSessionGet,
		protocol.MethodSessionRename,
		protocol.MethodSessionConfigure,
		protocol.MethodSessionCompact,
		protocol.MethodSessionFocus,
		protocol.MethodSessionClose,
		protocol.MethodSessionHistory,
		protocol.MethodSessionEventAttachments,
		protocol.MethodSessionSubmission,
		protocol.MethodSessionLiveState,
		protocol.MethodSessionLiveStateChanged,
		protocol.MethodPermissionResolved,
		protocol.MethodModelsList,
		protocol.MethodModelsChanged,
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

func TestGenerateRejectsDefinitionNameCollisions(t *testing.T) {
	t.Run("two generated events", func(t *testing.T) {
		protocol.EventPayloads["compaction_started"] = protocol.EventPayloads["compaction.started"]
		t.Cleanup(func() { delete(protocol.EventPayloads, "compaction_started") })
		if _, err := Generate(); err == nil || !strings.Contains(err.Error(), `duplicate definition "CompactionStartedEvent"`) {
			t.Errorf("Generate() error = %v, want a collision at CompactionStartedEvent", err)
		}
	})
	t.Run("generated event and Go type", func(t *testing.T) {
		type UsageEvent struct{}
		protocol.Methods["test/collision"] = protocol.MethodShape{Params: UsageEvent{}}
		t.Cleanup(func() { delete(protocol.Methods, "test/collision") })
		if _, err := Generate(); err == nil || !strings.Contains(err.Error(), `duplicate definition "UsageEvent"`) {
			t.Errorf("Generate() error = %v, want a collision at UsageEvent", err)
		}
	})
}

// TestTheSchemaIsWellFormed checks that the message alternatives are
// named and that every reference resolves directly under $defs.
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
	if !ok || len(oneOf) != len(protocol.Methods)+1 {
		t.Fatal("the schema's oneOf should name every method and the response")
	}
	for _, alternative := range oneOf {
		node, ok := alternative.(map[string]any)
		if !ok || len(node) != 1 || node["$ref"] == nil {
			t.Errorf("the schema alternative %v is not a named definition reference", alternative)
		}
	}
	defs, ok := schema["$defs"].(map[string]any)
	if !ok {
		t.Fatal("the schema holds no definitions")
	}
	methods, ok := defs["methods"].(map[string]any)
	if !ok || len(methods) != len(protocol.Methods) {
		t.Fatal("the schema does not carry the full methods table")
	}
	eventMethod, _ := methods[protocol.MethodEvent].(map[string]any)
	eventParams, _ := eventMethod["params"].(map[string]any)
	eventRefs, ok := eventParams["oneOf"].([]any)
	if !ok || len(eventRefs) != len(protocol.EventPayloads) {
		t.Error("the event method's params should offer a definition for every event")
	}
	for _, ref := range references(schema) {
		name, local := strings.CutPrefix(ref, "#/$defs/")
		if !local || name == "" || strings.Contains(name, "/") {
			t.Errorf("the schema references %q, want a single segment under $defs", ref)
			continue
		}
		if _, ok := defs[name]; !ok {
			t.Errorf("the schema references %q, which does not resolve", ref)
		}
	}
}

// TestTheSchemaAcceptsTheRecordedTraffic validates every line of the
// recorded conformance fixtures against the generated schema: the
// schema and the traffic are generated from the same types, and a
// schema that a real exchange fails is a drift the generator made.
//
// The fixtures also hold deliberately invalid probes that the schema
// must reject.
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
		params, hasParams := message["params"]
		object, isObject := params.(map[string]any)
		_, unknownField := object["not_a_field"]
		err := Validate(schema, message)
		if (hasParams && !isObject) || unknownField {
			probes++
			if err == nil {
				t.Errorf("fixture line %d is an invalid probe but matches the schema\n%s", n+1, line)
			}
			continue
		}
		if err != nil {
			t.Errorf("fixture line %d does not match the schema: %v\n%s", n+1, err, line)
		}
	}
	if probes == 0 {
		t.Error("the fixtures hold no refused probe, want the recorded refusals")
	}
}

// docsSchemaPath is where the published schema lives under docs/.
const docsSchemaPath = "public/schema"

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
