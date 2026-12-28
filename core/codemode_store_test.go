package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
	toolcodemode "github.com/sdougbrown/poo/tool/codemode"
)

func storeTestArgs(t *testing.T, args any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling the arguments: %v", err)
	}
	return raw
}

func openCodemodeStoreSession(t *testing.T, responses ...fakeResponse) (*core.Session, *recordingSink) {
	t.Helper()
	sink := &recordingSink{}
	opts := testOptions(t, scripted(responses), &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"codemode": toolcodemode.New(starlark.New())}
	opts.ToolOrder = []string{"codemode"}
	return newTestSession(t, opts), sink
}

func TestCodemodeStorePersistsAcrossCalls(t *testing.T) {
	s, sink := openCodemodeStoreSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": "store_value(\"items\", [\"a\"])\nexit(load_value(\"items\"))"})}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c2", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": "items = load_value(\"items\")\nitems.append(\"b\")\nstore_value(\"items\", items)\nexit(load_value(\"items\"))"})}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "keep store values")
	results := toolResults(sink, "codemode")
	if len(results) != 2 || results[0].IsError || results[1].IsError {
		t.Fatalf("codemode results = %+v", results)
	}
	if !strings.Contains(results[0].Text, `returned: ["a"]`) || !strings.Contains(results[1].Text, `returned: ["a","b"]`) {
		t.Errorf("codemode results did not read the stored value: %q, %q", results[0].Text, results[1].Text)
	}
	if got := sink.count("codemode.store"); got != 2 {
		t.Fatalf("codemode.store records = %d, want 2", got)
	}
}

func TestCodemodeStoreRecordsSurviveRestore(t *testing.T) {
	records := []core.Record{
		header("test"),
		&core.CodemodeStoreRecord{
			RecordMeta: core.NewRecordMeta("codemode.store"),
			Set:        map[string]json.RawMessage{"cursor": json.RawMessage(`3`), "kept": json.RawMessage(`true`)},
		},
		&core.CodemodeStoreRecord{
			RecordMeta: core.NewRecordMeta("codemode.store"),
			Delete:     []string{"cursor"},
		},
	}
	script := `exit([load_value("cursor") == None, load_value("kept")])`
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": script})}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.Tools = map[string]core.Tool{"codemode": toolcodemode.New(starlark.New()), "echo": &echoTool{}}
	opts.ToolOrder = []string{"codemode", "echo"}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring: %v", err)
	}
	defer s.Close()
	runSession(t, s, "read the restored store")
	results := toolResults(sink, "codemode")
	if len(results) != 1 || results[0].IsError || !strings.Contains(results[0].Text, `returned: [true,true]`) {
		t.Fatalf("restored codemode result = %+v, want deleted cursor and kept value", results)
	}
}

func TestCodemodeStoreDiscardsWritesFromFailedRun(t *testing.T) {
	s, sink := openCodemodeStoreSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": "store_value(\"x\", 1)\nfail(\"boom\")"})}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c2", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": `exit(load_value("x") == None)`})}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "discard failed writes")
	results := toolResults(sink, "codemode")
	if len(results) != 2 || !results[0].IsError || results[1].IsError {
		t.Fatalf("codemode results = %+v", results)
	}
	if !strings.Contains(results[0].Text, "boom") {
		t.Errorf("the failed run did not reach fail(): %q", results[0].Text)
	}
	if !strings.Contains(results[1].Text, `returned: true`) {
		t.Errorf("the failed run left a stored value: %q", results[1].Text)
	}
	if got := sink.count("codemode.store"); got != 0 {
		t.Fatalf("codemode.store records = %d, want 0", got)
	}
}

func TestCodemodeStoreComposesWithSavedScripts(t *testing.T) {
	helper := "count = load_value(\"count\")\nstore_value(\"count\", (0 if count == None else count) + 1)\nexit(load_value(\"count\"))"
	s, sink := openCodemodeStoreSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: storeTestArgs(t, map[string]string{"action": "save", "name": "bump", "script": helper})}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c2", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": "store_value(\"count\", 10)\nexit(call_script(\"bump\"))"})}}},
		fakeResponse{calls: []core.ToolCall{{CallID: "c3", Name: "codemode", Arguments: storeTestArgs(t, map[string]string{"script": `exit(call_script("bump"))`})}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "compose with saved scripts")
	results := toolResults(sink, "codemode")
	if len(results) != 2 || results[0].IsError || results[1].IsError {
		t.Fatalf("codemode results = %+v", results)
	}
	if !strings.Contains(results[0].Text, "returned: 11") || !strings.Contains(results[1].Text, "returned: 12") {
		t.Errorf("saved script did not share the store: %q, %q", results[0].Text, results[1].Text)
	}
	if got := sink.count("codemode.store"); got != 2 {
		t.Fatalf("codemode.store records = %d, want 2", got)
	}
}

func TestCodemodeStoreCommitRefusesInvalidValues(t *testing.T) {
	s, sink := openCodemodeStoreSession(t)
	overValue := json.RawMessage(`"` + strings.Repeat("x", 256*1024) + `"`)
	overTotal := make(map[string]json.RawMessage, 5)
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		overTotal[key] = json.RawMessage(`"` + strings.Repeat("x", 210*1000) + `"`)
	}
	for _, tc := range []struct {
		name   string
		writes core.CodemodeStoreWrites
		want   string
	}{
		{"empty key", core.CodemodeStoreWrites{Set: map[string]json.RawMessage{"": json.RawMessage(`1`)}}, "non-empty string"},
		{"invalid JSON", core.CodemodeStoreWrites{Set: map[string]json.RawMessage{"x": json.RawMessage(`{`)}}, "valid JSON"},
		{"value cap", core.CodemodeStoreWrites{Set: map[string]json.RawMessage{"x": overValue}}, "byte limit"},
		{"total cap", core.CodemodeStoreWrites{Set: overTotal}, "codemode store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.CommitStore(tc.writes); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CommitStore error = %v, want %q", err, tc.want)
			}
		})
	}
	if got := len(s.SnapshotStore()); got != 0 {
		t.Fatalf("refused writes changed the store: %d entries", got)
	}
	if got := sink.count("codemode.store"); got != 0 {
		t.Fatalf("codemode.store records = %d, want 0", got)
	}
}
