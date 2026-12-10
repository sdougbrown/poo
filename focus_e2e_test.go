package poo_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/edit"
)

// repoAt creates a directory that holds a .git entry and returns it: a
// directory is a checkout, and a file is a linked worktree.
func repoAt(t *testing.T, dir string, linked bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, ".git")
	if linked {
		if err := os.WriteFile(entry, []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if err := os.Mkdir(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestARunsWritesMoveTheFocusThroughTheEditTool covers the derivation end
// to end: a run that edits a file in a linked worktree twice moves the
// session's focus to that worktree, and the working directory the session
// was opened in does not move.
func TestARunsWritesMoveTheFocusThroughTheEditTool(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	worktree := repoAt(t, filepath.Join(t.TempDir(), "wt", "feature"), true)
	target := filepath.Join(worktree, "a.txt")
	if err := os.WriteFile(target, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	call := func(old, new string) pootest.Turn {
		args, err := json.Marshal(map[string]string{"path": target, "old": old, "new": new})
		if err != nil {
			t.Fatal(err)
		}
		return pootest.Turn{Finish: "tool_calls", Calls: []pootest.Call{{Name: "edit", Arguments: args}}}
	}
	tr := pootest.NewTransport(
		call("one", "ONE"),
		call("two", "TWO"),
		pootest.Turn{Text: "done", Finish: "stop"},
	)
	opts := poo.Options{
		Transport:    tr,
		Tools:        map[string]poo.Tool{"edit": edit.New()},
		ToolOrder:    []string{"edit"},
		SessionID:    "s1",
		Model:        poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []poo.Op{poo.OpChat, poo.OpCompact}},
		Policy:       allowAll{},
		WorkingDir:   own,
		SystemPrompt: "the system prompt",
		MaxTurns:     8,
	}
	s := newTestSession(t, opts)
	runSession(t, s, "make the edit")

	focus := s.CurrentFocus()
	if focus.Root != worktree || !focus.Linked {
		t.Errorf("the focus is %+v, want the linked worktree %q", focus, worktree)
	}
	if got := s.LiveState().Session.WorkingDir; got != own {
		t.Errorf("the session's working directory moved to %q, want it left at %q", got, own)
	}
}

// allowAll is a policy that lets every call run: the focus tests are
// about where a write landed, not whether it was permitted.
type allowAll struct{}

// BeforeTool allows the call.
func (allowAll) BeforeTool(poo.HookContext, poo.ToolCallInfo) (poo.ToolDecision, error) {
	return poo.ToolDecision{Allowed: true}, nil
}
