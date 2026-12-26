package core_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/read"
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
	add("bash", map[string]string{"workspace": "api", "command": `test -f marker && test -n "$POO_WS_TEST" && echo selected`})
	add("bash", map[string]string{"command": `test ! -f marker && test -z "$POO_WS_TEST" && echo original`})
	add("workspaces", map[string]string{"action": "remove", "name": "api"})
	add("bash", map[string]string{"workspace": "api", "command": "echo should-not-run"})
	tr := scripted(append(steps, fakeResponse{text: "done"}))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "read": &read.Tool{}}
	opts.ToolOrder = []string{"bash", "read"}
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
