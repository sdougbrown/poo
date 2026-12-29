package core_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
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
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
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
	opts := core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"edit": edit.New()},
		ToolOrder:    []string{"edit"},
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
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
	// The published state is what a client reads, so the row is asserted
	// there and not only on the session's own accessor: a derivation that
	// moved its tracker without publishing would pass the check above.
	state := s.LiveState()
	if state.Focus == nil || state.Focus.Root != worktree || !state.Focus.Linked {
		t.Errorf("the published focus is %+v, want the linked worktree %q", state.Focus, worktree)
	}
	if got := state.Session.WorkingDir; got != own {
		t.Errorf("the session's working directory moved to %q, want it left at %q", got, own)
	}
	// And the bytes on the wire carry it, since that is what the footer reads.
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(worktree)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"focus":{"root":`+string(quoted)+`,"linked":true}`) {
		t.Errorf("the encoded state carries no focus for %q:\n%s", worktree, encoded)
	}
}

// allowAll is a policy that lets every call run: the focus tests are
// about where a write landed, not whether it was permitted.
type allowAll struct{}

// BeforeTool allows the call.
func (allowAll) BeforeTool(core.HookContext, core.ToolCallInfo) (core.ToolDecision, error) {
	return core.ToolDecision{Allowed: true}, nil
}

// TestTheDecisionModelPinsTheFocusOnAContest covers the decider end to end: a
// session that works in two repositories evenly puts the tie to the model,
// and the root it chooses is the one the session publishes and the footer
// reads.
func TestTheDecisionModelPinsTheFocusOnAContest(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	first := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	second := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	for _, root := range []string{first, second} {
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	editTurn := func(root, old, new string) pootest.Turn {
		args, err := json.Marshal(map[string]string{"path": filepath.Join(root, "a.txt"), "old": old, "new": new})
		if err != nil {
			t.Fatal(err)
		}
		return pootest.Turn{Finish: "tool_calls", Calls: []pootest.Call{{Name: "edit", Arguments: args}}}
	}
	// Six writes: three into each root, so neither reaches the focus and the
	// set is a contest.
	tr := pootest.NewTransport(
		editTurn(first, "one", "1a"), editTurn(second, "one", "2a"),
		editTurn(first, "1a", "1b"), editTurn(second, "2a", "2b"),
		editTurn(first, "1b", "1c"), editTurn(second, "2b", "2c"),
		pootest.Turn{Text: "done", Finish: "stop"},
	)

	// The model answers the second root, so an implementation that never
	// asked would leave the first root's early lead on the row.
	model := &scriptedDecider{choice: second}
	opts := core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"edit": edit.New()},
		ToolOrder:    []string{"edit"},
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
		Decider:      model,
		Policy:       allowAll{},
		WorkingDir:   own,
		SystemPrompt: "the system prompt",
		MaxTurns:     12,
	}
	s := newTestSession(t, opts)
	runSession(t, s, "work in both")

	// Both the question and its answer are off the call's path: the request
	// runs on the session's job context, so the run can settle before either
	// has happened. The assertions wait for them rather than reading at the
	// instant the run settles.
	deadline := time.Now().Add(5 * time.Second)
	for !model.asked() {
		if time.Now().After(deadline) {
			t.Fatal("the tie was never put to the decision model")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		state := s.LiveState()
		if state.Focus != nil && state.Focus.Root == model.choice {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the published focus is %+v, want the model's choice %q", state.Focus, model.choice)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// scriptedDecider answers one choice and records that it was asked.
type scriptedDecider struct {
	choice string
	mu     sync.Mutex
	didAsk bool
}

func (d *scriptedDecider) asked() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.didAsk
}

func (d *scriptedDecider) Decide(_ context.Context, _ any, _ string, qs []decide.Question) ([]decide.Answer, error) {
	d.mu.Lock()
	d.didAsk = true
	d.mu.Unlock()
	var answers []decide.Answer
	for _, q := range qs {
		// Every choice needs a probability, and they sum to one: an answer
		// that named only the winner is refused before it is read.
		probs := map[string]float64{}
		spread := 1.0 / float64(len(q.Keys()))
		for _, key := range q.Keys() {
			probs[key] = spread
		}
		probs[d.choice] = 1 - spread*float64(len(q.Keys())-1)
		answers = append(answers, decide.Answer{ID: q.ID, Choice: d.choice, Probabilities: probs})
	}
	return answers, nil
}
