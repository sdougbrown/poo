package perm_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/read"
)

// TestAContainsRuleSeesAnAliasedBashCommand covers the policy reading
// the arguments the call runs with: an aliased "cmd" is normalized to
// the canonical "command" before the policy judges it, so a contains
// rule still matches the command.
func TestAContainsRuleSeesAnAliasedBashCommand(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy, err := perm.New(perm.Options{
		Rules:     []perm.Rule{{Tool: "bash", CommandContains: []string{"rm"}, Action: perm.ActionDeny}},
		Unmatched: perm.ActionAllow,
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "bash", ID: "c1", Arguments: json.RawMessage(`{"cmd":"rm -f marker.txt"}`)}}},
		pootest.Turn{Text: "done"},
	)
	sink := pootest.NewSink()
	s, err := core.New(core.Options{
		Transport:  transport,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: dir,
	}, core.WithPolicy(policy))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	ss := &session{session: s, transport: transport, sink: sink}

	ss.run(t)

	if got := ss.lastResult(t); got != perm.DeniedText {
		t.Fatalf("the model saw %q, want the policy's denial", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the denied command ran: %v", err)
	}
}

// TestAnAliasedReadPathIsStillAskedOutside covers the ask-outside seam:
// an aliased "file_path" is normalized to read's "path" before the
// policy sees it, so a read of a file outside the working directory
// still goes through the asker chain instead of the read-only allow.
func TestAnAliasedReadPathIsStillAskedOutside(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "note.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: work,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	args, err := json.Marshal(map[string]string{"file_path": outsideFile})
	if err != nil {
		t.Fatal(err)
	}
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "read", ID: "c1", Arguments: args}}},
		pootest.Turn{Text: "done"},
	)
	sink := pootest.NewSink()
	s, err := core.New(core.Options{
		Transport:  transport,
		Tools:      map[string]core.Tool{"read": read.New()},
		ToolOrder:  []string{"read"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: work,
	}, core.WithPolicy(policy))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	ss := &session{session: s, transport: transport, sink: sink}

	ss.run(t)

	asker.mu.Lock()
	asked := asker.asked
	asker.mu.Unlock()
	if asked != 1 {
		t.Fatalf("the outside aliased read asked %d time(s), want 1", asked)
	}
}
