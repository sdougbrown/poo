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
	"github.com/sdougbrown/poo/tool/codegraph"
	"github.com/sdougbrown/poo/tool/edit"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/patch"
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
		opts.Tools = map[string]core.Tool{"bash": bash.New(), "read": read.New(), "edit": edit.New(), "write": write.New(), "grep": grep.New(), "patch": patch.New(), "codegraph": codegraph.New(), "echo": &echoTool{}}
		opts.ToolOrder = []string{"bash", "read", "edit", "write", "grep", "patch", "codegraph", "echo"}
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
				case "grep", "codegraph":
					want = "workspace root"
				case "bash":
					field, want = "workspace", "environment preset"
				case "patch":
					field, want = "workspace", "Apply the patch in this workspace"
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

func TestRemoteWorkspaceValidation(t *testing.T) {
	presets := &core.WorkspaceOptions{Presets: map[string]map[string]string{"dev": {"OK": "1"}, "bad": {"1BAD": "x"}}}
	for name, tc := range map[string]struct {
		remote core.RemoteWorkspace
		want   bool
	}{
		"unix valid": {
			remote: core.RemoteWorkspace{Address: "unix:///tmp/poo.sock", CredentialEnv: "POO_KEY", Path: "/srv/app", Preset: "dev", Description: "ok"},
			want:   true,
		},
		"tcp valid": {
			remote: core.RemoteWorkspace{Address: "tcp://127.0.0.1:7777", CredentialEnv: "POO_KEY"},
			want:   true,
		},
		"missing address":           {remote: core.RemoteWorkspace{CredentialEnv: "POO_KEY"}},
		"bad scheme":                {remote: core.RemoteWorkspace{Address: "http://host", CredentialEnv: "POO_KEY"}},
		"relative unix":             {remote: core.RemoteWorkspace{Address: "unix://rel.sock", CredentialEnv: "POO_KEY"}},
		"bad tcp port":              {remote: core.RemoteWorkspace{Address: "tcp://host:99999", CredentialEnv: "POO_KEY"}},
		"query":                     {remote: core.RemoteWorkspace{Address: "unix:///tmp/a?s=1", CredentialEnv: "POO_KEY"}},
		"control address":           {remote: core.RemoteWorkspace{Address: "unix:///tmp/a\n", CredentialEnv: "POO_KEY"}},
		"missing credential env":    {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock"}},
		"bad credential env":        {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock", CredentialEnv: "1BAD"}},
		"control path":              {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Path: "a\nb"}},
		"missing preset":            {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Preset: "nope"}},
		"bad preset entry":          {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Preset: "bad"}},
		"long description":          {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Description: strings.Repeat("x", 161)}},
		"non-printable description": {remote: core.RemoteWorkspace{Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Description: "a\nb"}},
		"bad binding name":          {remote: core.RemoteWorkspace{Name: "!bad", Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.remote.Validate(presets)
			if (err == nil) != tc.want {
				t.Fatalf("Validate error = %v, want ok=%v", err, tc.want)
			}
		})
	}
	var nilOptions *core.WorkspaceOptions
	if nilOptions.Active() {
		t.Error("nil options must not be active")
	}
	if !(&core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{"a": {}}}).Active() {
		t.Error("a remote binding must imply active workspaces")
	}
}

func TestWorkspaceDefaultOnlyDoesNotFallBackToLocal(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte("local-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ws   *core.WorkspaceOptions
	}{
		{"omitted enabled", &core.WorkspaceOptions{Default: "missing"}},
		{"false enabled", &core.WorkspaceOptions{Enabled: false, Default: "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &sentinelReadTool{}
			tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"path": "marker"})}))
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.WorkingDir = root
			opts.Workspaces = tc.ws
			opts.Tools = map[string]core.Tool{"read": tool}
			opts.ToolOrder = []string{"read"}
			s := newTestSession(t, opts)
			runSession(t, s, "default only")
			got := toolResults(sink, "read")
			if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, `read: unknown workspace "missing"`) {
				t.Fatalf("read = %+v, want the unknown default workspace error", got)
			}
			if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
				t.Fatalf("local read tool ran for an unavailable default: prepares=%d calls=%d", prepares, calls)
			}
			if strings.Contains(recordsText(sink), "local-secret") {
				t.Error("session records contain local file content")
			}
		})
	}
	if !(&core.WorkspaceOptions{Default: "missing"}).Active() {
		t.Error("a nonempty default must activate workspace resolution")
	}
}

func TestWorkspaceDefaultResolvesLocalBinding(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte("local-default"), 0600); err != nil {
		t.Fatal(err)
	}
	rawSave, _ := json.Marshal(map[string]string{"action": "save", "name": "local", "path": root})
	rawRead, _ := json.Marshal(map[string]string{"path": "marker"})
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "1", Name: "workspaces", Arguments: rawSave}}},
		{calls: []core.ToolCall{{CallID: "2", Name: "read", Arguments: rawRead}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"read": read.New()}
	opts.ToolOrder = []string{"read"}
	opts.Workspaces = &core.WorkspaceOptions{Enabled: true, Default: "local"}
	runSession(t, newTestSession(t, opts), "test")
	if got := toolResults(sink, "read"); len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "local-default") {
		t.Fatalf("default local workspace read = %+v, want the local join unchanged", got)
	}
}
