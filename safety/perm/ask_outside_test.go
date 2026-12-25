package perm_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/read"
)

func TestACallOutsideTheWorkingDirectoryIsAsked(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(filepath.Dir(dir), "outside.txt")
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: dir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	relative, _ := json.Marshal(map[string]string{"path": "../outside.txt"})
	absolute, _ := json.Marshal(map[string]string{"path": outside})
	inside, _ := json.Marshal(map[string]string{"path": "notes.md"})
	for _, tc := range []struct {
		name string
		args json.RawMessage
		ask  bool
	}{
		{"relative escape", relative, true},
		{"absolute escape", absolute, true},
		{"inside", inside, false},
		{"no path", json.RawMessage(`{}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asker.mu.Lock()
			asker.asked = 0
			asker.mu.Unlock()
			decision, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
				Spec:      core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
				Arguments: tc.args,
			})
			if err != nil {
				t.Fatalf("asking the policy: %v", err)
			}
			if decision.Denied {
				t.Fatalf("the call was denied: %s", decision.Detail)
			}
			asker.mu.Lock()
			asked := asker.asked
			asker.mu.Unlock()
			if tc.ask && asked == 0 {
				t.Fatal("the call outside the working directory was not asked")
			}
			if !tc.ask && asked > 0 {
				t.Fatal("the call inside the working directory was asked")
			}
		})
	}
}

func TestAPrepareFailedCallIsNotAskedAboutItsPath(t *testing.T) {
	dir := t.TempDir()
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: dir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	args, _ := json.Marshal(map[string]string{"path": "../outside.txt"})
	if _, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:          core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		Arguments:     args,
		PrepareFailed: true,
	}); err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if asker.asked != 0 {
		t.Fatalf("the unprepared call was asked %d time(s), want 0", asker.asked)
	}
}

func TestTheUnmatchedAllowDoesNotSwallowTheOutsideAsk(t *testing.T) {
	dir := t.TempDir()
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		Unmatched:  perm.ActionAllow,
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: dir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	args, _ := json.Marshal(map[string]string{"path": "../outside.txt"})
	if _, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:      core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		Arguments: args,
	}); err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if asker.asked != 1 {
		t.Fatalf("the outside call was asked %d time(s), want 1", asker.asked)
	}
}

func TestTheCallOwnWorkingDirectoryDecidesTheBoundary(t *testing.T) {
	policyDir := t.TempDir()
	sessionDir := t.TempDir()
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: policyDir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	// The file sits inside the policy's build directory but outside the
	// directory the session works in.
	insidePolicyDir := filepath.Join(policyDir, "sibling.txt")
	args, _ := json.Marshal(map[string]string{"path": insidePolicyDir})
	if _, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:       core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		Arguments:  args,
		WorkingDir: sessionDir,
	}); err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if asker.asked != 1 {
		t.Fatalf("the call outside the session directory was asked %d time(s), want 1", asker.asked)
	}
	if asker.lastAsk.WorkingDir != sessionDir {
		t.Fatalf("the ask's working directory is %q, want the session's %q", asker.lastAsk.WorkingDir, sessionDir)
	}
}

func TestAPolicyWithoutAWorkingDirectoryDoesNotAsk(t *testing.T) {
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	args, _ := json.Marshal(map[string]string{"path": "/etc/passwd"})
	if _, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:      core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		Arguments: args,
	}); err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if asker.asked != 0 {
		t.Fatalf("the call was asked %d time(s), want 0: a policy with no directory to judge paths against lets the read-only auto-allow stand", asker.asked)
	}
}

func TestAnAskOutsidePolicyCountsAsAnAskSource(t *testing.T) {
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	warning := perm.Warning(policy, nil)
	if warning == "" {
		t.Fatal("an ask-outside policy with no answering asker drew no warning")
	}
	if !strings.Contains(warning, "falls back") {
		t.Fatalf("the warning %q does not name the fallback", warning)
	}
}

func TestTheSessionWorkingDirectoryReachesThePolicy(t *testing.T) {
	policyDir := t.TempDir()
	sessionDir := t.TempDir()
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: policyDir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	// The file sits inside the policy's build directory but outside the
	// session's, so only the session's directory can decide to ask.
	args, err := json.Marshal(map[string]string{"path": filepath.Join(policyDir, "sibling.txt")})
	if err != nil {
		t.Fatal(err)
	}
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "read", ID: "c1", Arguments: args}}},
		pootest.Turn{Text: "done"},
	)
	s, err := core.New(core.Options{
		Transport:  transport,
		Tools:      map[string]core.Tool{"read": read.New()},
		ToolOrder:  []string{"read"},
		Sink:       pootest.NewSink(),
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: sessionDir,
	}, core.WithPolicy(policy))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if asker.asked != 1 {
		t.Fatalf("the session asked %d time(s), want 1", asker.asked)
	}
	if asker.lastAsk.WorkingDir != sessionDir {
		t.Fatalf("the ask's working directory is %q, want the session's %q", asker.lastAsk.WorkingDir, sessionDir)
	}
}

func TestARuleMatchesBeforeTheOutsideAsk(t *testing.T) {
	dir := t.TempDir()
	asker := &fakeAsker{decision: perm.DecisionDeny, available: true}
	policy, err := perm.New(perm.Options{
		Rules:      []perm.Rule{{Tool: "read", Action: perm.ActionDeny}},
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: dir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	args, _ := json.Marshal(map[string]string{"path": "../outside.txt"})
	decision, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:      core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if !decision.Denied {
		t.Fatal("the rule's denial did not apply")
	}
	if asker.asked != 0 {
		t.Fatalf("the matched rule asked the chain %d time(s), want 0", asker.asked)
	}
}

func TestATildePathOutsideTheWorkingDirectoryIsAsked(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: dir,
		Askers:     []perm.Asker{asker},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	args, _ := json.Marshal(map[string]string{"path": "~/secret.txt"})
	if _, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:      core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		Arguments: args,
	}); err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if asker.asked != 1 {
		t.Fatalf("the ~/outside call was asked %d time(s), want 1", asker.asked)
	}

	t.Run("unset HOME fails closed", func(t *testing.T) {
		t.Setenv("HOME", "")
		if _, err := os.UserHomeDir(); err == nil {
			t.Skip("this platform resolves a home directory without HOME")
		}
		asker.asked = 0
		if _, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
			Spec:      core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
			Arguments: args,
		}); err != nil {
			t.Fatalf("asking the policy: %v", err)
		}
		if asker.asked != 1 {
			t.Fatalf("the ~/outside call with unset HOME was asked %d time(s), want 1", asker.asked)
		}
	})
}
