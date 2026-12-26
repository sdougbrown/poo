package core_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/edit"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
)

func TestWorkspaceSaveDoesNotProbeDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	raw, err := json.Marshal(map[string]string{"action": "save", "name": "api", "path": path})
	if err != nil {
		t.Fatal(err)
	}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "1", Name: "workspaces", Arguments: raw}}}, {text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Workspaces = &core.WorkspaceOptions{Enabled: true}
	runSession(t, newTestSession(t, opts), "save")
	if got := toolResults(sink, "workspaces"); len(got) != 1 || got[0].IsError {
		t.Fatalf("save: %+v", got)
	}
}

func TestWorkspaceSchemasFollowSession(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		tr := scripted([]fakeResponse{{text: "done"}})
		opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
		opts.Tools = map[string]core.Tool{"bash": bash.New(), "read": read.New(), "edit": edit.New(), "write": write.New(), "grep": grep.New(), "echo": &echoTool{}}
		opts.ToolOrder = []string{"bash", "read", "edit", "write", "grep", "echo"}
		opts.Workspaces = &core.WorkspaceOptions{Enabled: enabled}
		runSession(t, newTestSession(t, opts), "hello")
		req := tr.Requests()[0]
		found := false
		for _, spec := range req.Tools {
			if spec.Name == "workspaces" {
				found = true
			}
			var schema struct {
				Properties map[string]any `json:"properties"`
			}
			if len(spec.Schema) > 0 {
				if err := json.Unmarshal(spec.Schema, &schema); err != nil {
					t.Fatal(err)
				}
			}
			_, has := schema.Properties["workspace"]
			if has {
				field, want := "path", "relative to its root"
				switch spec.Name {
				case "grep":
					want = "workspace root"
				case "bash":
					field, want = "workspace", "environment preset"
				}
				prop, _ := schema.Properties[field].(map[string]any)
				desc, _ := prop["description"].(string)
				if !strings.Contains(desc, want) {
					t.Errorf("%s.%s: %q lacks %q", spec.Name, field, desc, want)
				}
			}
			if has != (enabled && spec.Name != "echo" && spec.Name != "workspaces" && spec.Name != "jobs" && spec.Name != "scripts") {
				t.Errorf("%s: workspace field=%v when enabled=%v", spec.Name, has, enabled)
			}
		}
		if found != enabled {
			t.Errorf("workspaces offered=%v", found)
		}
	}
}

func TestWorkspaceRemovalSurvivesRestore(t *testing.T) {
	codec := session.JSONLCodec{}
	records := []core.Record{header("test")}
	for _, rec := range []core.Record{&core.WorkspaceSavedRecord{RecordMeta: core.NewRecordMeta("workspace.saved"), Workspace: core.Workspace{Name: "api", Path: t.TempDir()}}, &core.WorkspaceRemovedRecord{RecordMeta: core.NewRecordMeta("workspace.removed"), Name: "api"}} {
		data, err := codec.Encode(rec)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := codec.Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, decoded)
	}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "1", Name: "workspaces", Arguments: json.RawMessage(`{"action":"list"}`)}}}, {text: "done"}})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.Workspaces = &core.WorkspaceOptions{Enabled: true}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runSession(t, s, "list")
	got := toolResults(sink, "workspaces")
	if len(got) != 1 || !strings.Contains(got[0].Text, "No saved workspaces") {
		t.Fatal("removed workspace reappeared")
	}
}

func TestWorkspaceSelection(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte("selected"), 0600); err != nil {
		t.Fatal(err)
	}
	var steps []fakeResponse
	add := func(name string, args map[string]string) {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		steps = append(steps, fakeResponse{calls: []core.ToolCall{{CallID: fmt.Sprint(len(steps) + 1), Name: name, Arguments: raw}}})
	}
	add("workspaces", map[string]string{"action": "save", "name": "api", "path": root, "preset": "dev"})
	add("read", map[string]string{"workspace": "api", "path": "marker"})
	add("bash", map[string]string{"workspace": "api", "command": `test -f marker && test "$POO_WS_TEST" != inherited && test -n "$POO_WS_TEST" && echo selected`})
	add("bash", map[string]string{"command": `test ! -f marker && test "$POO_WS_TEST" = inherited && echo original`})
	add("workspaces", map[string]string{"action": "remove", "name": "api"})
	add("bash", map[string]string{"workspace": "api", "command": "echo should-not-run"})
	tr := scripted(append(steps, fakeResponse{text: "done"}))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "read": &read.Tool{}}
	opts.ToolOrder = []string{"bash", "read"}
	opts.Env = []string{"POO_WS_TEST=inherited"}
	opts.Workspaces = &core.WorkspaceOptions{Enabled: true, Presets: map[string]map[string]string{"dev": {"POO_WS_TEST": "not-for-the-log"}}}
	s := newTestSession(t, opts)
	runSession(t, s, "test")
	got := toolResults(sink, "bash")
	if len(got) != 3 || !strings.Contains(got[0].Text, "selected") || !strings.Contains(got[1].Text, "original") || !got[2].IsError {
		t.Fatalf("bash: %+v; management: %+v", got, toolResults(sink, "workspaces"))
	}
	if r := toolResults(sink, "read"); len(r) != 1 || !strings.Contains(r[0].Text, "selected") {
		t.Errorf("read: %+v", r)
	}
	if strings.Contains(recordsText(sink), "not-for-the-log") {
		t.Error("preset value leaked")
	}
}
