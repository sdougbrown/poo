package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestTrailingAmpersandStartsAManagedJob(t *testing.T) {
	const command = "printf 'job output'&"
	sink := &recordingSink{}
	args, _ := json.Marshal(map[string]string{"command": command})
	s := newTestSession(t, core.Options{
		Transport: scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "one", Name: "bash", Arguments: args}}},
			{text: "done"},
		}),
		Tools: map[string]core.Tool{"bash": bash.New()}, Sink: sink, WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	if _, err := s.Prompt(context.Background(), "run it"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	var started bool
	var recorded bool
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
			started = strings.Contains(r.Text, "job j1") && strings.Contains(r.Text, "trailing &")
		}
		if r, ok := rec.(*core.ToolCallRecord); ok && r.CallID == "one" {
			recorded = r.Mode == core.CallModeJob && string(r.Arguments) == string(args)
		}
	}
	if !started {
		t.Fatal("the trailing & did not return a managed job receipt")
	}
	if !recorded {
		t.Fatal("the tool call record did not keep the original arguments and job mode")
	}
	waitForSink(t, sink, "job output", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.JobEndedRecord); ok && r.Outcome == core.OutcomeOK && strings.Contains(r.Text, "job output") {
				return true
			}
		}
		return false
	})
}

func TestPolicyCanRefuseATrailingAmpersandJob(t *testing.T) {
	policy := &recordingBeforeTool{decision: core.Deny("no background work")}
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport: scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "one", Name: "bash", Arguments: []byte(`{"command":"printf denied&"}`)}}},
			{text: "done"},
		}),
		Policy: policy, Tools: map[string]core.Tool{"bash": bash.New()}, Sink: sink, WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	runSession(t, s, "run it")
	var effective struct {
		Command    string `json:"command"`
		Background bool   `json:"background"`
	}
	if err := json.Unmarshal(policy.lastArguments(), &effective); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(effective.Command) != "printf denied" || !effective.Background {
		t.Fatalf("policy saw %s; want the effective command and background flag", policy.lastArguments())
	}
	var denied bool
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok {
			if r.Outcome == core.OutcomeStarted {
				t.Fatal("the policy refused the call, but a job started")
			}
			denied = denied || r.Outcome == core.OutcomeDenied
		}
	}
	if !denied {
		t.Fatal("the call did not report the policy refusal")
	}
}

func TestTrailingAmpersandConflictsWithBackgroundFalse(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport: scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "one", Name: "bash", Arguments: []byte(`{"command":"listen &","background":false}`)}}},
			{text: "done"},
		}),
		Tools: map[string]core.Tool{"bash": bash.New()}, Sink: sink, WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	runSession(t, s, "run it")
	var conflict bool
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok {
			continue
		}
		if r.Outcome == core.OutcomeStarted {
			t.Fatal("the call set \"background\": false, but a job started")
		}
		conflict = conflict || (r.Outcome == core.OutcomeError && strings.Contains(r.Text, `"background": false`))
	}
	if !conflict {
		t.Error("the model did not see the background conflict error")
	}
}

func TestTrailingAmpersandBesideBackgroundTrue(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport: scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "one", Name: "bash", Arguments: []byte(`{"command":"printf 'job output'&","background":true}`)}}},
			{text: "done"},
		}),
		Tools: map[string]core.Tool{"bash": bash.New()}, Sink: sink, WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	runSession(t, s, "run it")
	var started bool
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok {
			continue
		}
		if r.Outcome == core.OutcomeError {
			t.Fatalf("an explicit true beside the trailing & was refused: %s", r.Text)
		}
		started = started || (r.Outcome == core.OutcomeStarted && strings.Contains(r.Text, "job j1"))
	}
	if !started {
		t.Fatal("the trailing & beside an explicit true did not start a job")
	}
	waitForSink(t, sink, "job output", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.JobEndedRecord); ok && r.Outcome == core.OutcomeOK && strings.Contains(r.Text, "job output") {
				return true
			}
		}
		return false
	})
}

// hookArgsRecorder is an after-tool hook that records the arguments it
// was asked about.
type hookArgsRecorder struct {
	mu   sync.Mutex
	args []json.RawMessage
}

func (h *hookArgsRecorder) AfterTool(_ core.HookContext, info core.ToolCallInfo, _ core.ToolResult) (core.ResultDecision, error) {
	h.mu.Lock()
	h.args = append(h.args, info.Arguments)
	h.mu.Unlock()
	return core.ResultDecision{}, nil
}

func TestAnAfterToolHookSeesTheComposedShorthandArguments(t *testing.T) {
	sink := &recordingSink{}
	hook := &hookArgsRecorder{}
	s := newTestSession(t, core.Options{
		Transport: scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "one", Name: "bash", Arguments: []byte(`{"command":"printf 'job output'&"}`)}}},
			{text: "done"},
		}),
		AfterTool: []core.AfterToolHook{hook},
		Tools:     map[string]core.Tool{"bash": bash.New()}, Sink: sink, WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	runSession(t, s, "run it")
	waitForSink(t, sink, "job output", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.JobEndedRecord); ok && r.Outcome == core.OutcomeOK && strings.Contains(r.Text, "job output") {
				return true
			}
		}
		return false
	})
	hook.mu.Lock()
	defer hook.mu.Unlock()
	if len(hook.args) != 1 {
		t.Fatalf("the completion hook saw %d calls, want 1", len(hook.args))
	}
	var effective struct {
		Command    string `json:"command"`
		Background bool   `json:"background"`
	}
	if err := json.Unmarshal(hook.args[0], &effective); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(effective.Command) != "printf 'job output'" || !effective.Background {
		t.Fatalf("the completion hook saw %s; want the composed effective shape the policy saw", hook.args[0])
	}
}

func TestTheNearKeyMergesTheShorthandSpellings(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "call_1", Name: "bash", Arguments: []byte(`{"command":"printf one&"}`)},
			{CallID: "call_2", Name: "bash", Arguments: []byte(`{"command":"printf one","background":true}`)},
			{CallID: "call_3", Name: "bash", Arguments: []byte(`{"command":"printf one&"}`)},
		}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport: tr, Tools: map[string]core.Tool{"bash": bash.New()}, Sink: sink, WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	runSession(t, s, "do the thing")
	// The trailing & and the explicit background request are two
	// spellings of one effective call, so the near streak holds across
	// them: a model that alternates the spellings still accumulates
	// the count a single spelling would.
	if n := s.RepeatCountsFor("r1").Near; n != 1 {
		t.Errorf("the first call's near count is %d, want 1", n)
	}
	if n := s.RepeatCountsFor("r2").Near; n != 2 {
		t.Errorf("the second call's near count is %d, want 2", n)
	}
	if n := s.RepeatCountsFor("r3").Near; n != 3 {
		t.Errorf("the third call's near count is %d, want 3", n)
	}
	waitForSink(t, sink, "one", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.JobEndedRecord); ok && r.Outcome == core.OutcomeOK && strings.Contains(r.Text, "one") {
				return true
			}
		}
		return false
	})
}
