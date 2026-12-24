package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core/prompt"
)

// yieldBackgroundTool is a tool that may run in the background, so the
// session offers the core's job tools.
type yieldBackgroundTool struct{}

func (yieldBackgroundTool) Spec() ToolSpec {
	return ToolSpec{Name: "slow", Background: BackgroundAllowed}
}

func (yieldBackgroundTool) Prepare(json.RawMessage, PrepareEnv) (Prepared, error) {
	return yieldBackgroundPrepared{}, nil
}

func (yieldBackgroundTool) Call(context.Context, Prepared, ToolEnv) (ToolResult, error) {
	return ToolResult{Text: "done"}, nil
}

type yieldBackgroundPrepared struct{}

func (yieldBackgroundPrepared) Summary() string { return "slow" }

// newYieldTestSession builds a session that offers the core's job tools.
func newYieldTestSession(t *testing.T, fns ...Option) *Session {
	t.Helper()
	s, err := New(Options{
		SessionID:  "s1",
		Model:      ModelInfo{ModelID: "test-model", ContextLimit: 4096, Ops: []Op{OpChat}},
		Transport:  silentTransport{},
		WorkingDir: t.TempDir(),
		Tools:      map[string]Tool{"slow": yieldBackgroundTool{}},
		ToolOrder:  []string{"slow"},
	}, fns...)
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// yieldSchemaProperties returns the properties of the tool's schema.
func yieldSchemaProperties(t *testing.T, spec ToolSpec) map[string]any {
	t.Helper()
	var parsed struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(spec.Schema, &parsed); err != nil {
		t.Fatalf("decoding the schema: %v", err)
	}
	return parsed.Properties
}

// TestYieldIsOfferedBesideJobs covers the registration rule: a session
// that offers jobs offers yield beside it, read-only and never a
// background or nested call.
func TestYieldIsOfferedBesideJobs(t *testing.T) {
	s := newYieldTestSession(t)
	tool, ok := s.opts.Tools[YieldToolName]
	if !ok {
		t.Fatalf("the session offers no %q tool", YieldToolName)
	}
	jobs := -1
	for i, name := range s.opts.ToolOrder {
		if name == JobsToolName {
			jobs = i
		}
	}
	if jobs < 0 || jobs+1 >= len(s.opts.ToolOrder) || s.opts.ToolOrder[jobs+1] != YieldToolName {
		t.Fatalf("the tool order is %v, want %s directly after %s", s.opts.ToolOrder, YieldToolName, JobsToolName)
	}

	spec := tool.Spec()
	if spec.Name != YieldToolName || spec.Class != ClassReadOnly || spec.Background != BackgroundNever {
		t.Errorf("the spec is %+v, want a read-only yield tool that never runs in the background", spec)
	}
	if _, ok := yieldSchemaProperties(t, spec)["timeout"]; ok {
		t.Error("the schema offers a timeout without the timer feed")
	}
	if refusal := nestedRefusal(YieldToolName, spec); refusal == "" {
		t.Error("a nested call may reach the yield tool")
	}
	if got := tool.(PromptContributor).PromptSection(prompt.Env{}); strings.Contains(got, "timeout") {
		t.Errorf("the prompt section names a timeout without the timer feed: %q", got)
	}

	result, err := tool.Call(context.Background(), yieldBackgroundPrepared{}, ToolEnv{})
	if err != nil || result.IsError || result.Text != "" {
		t.Errorf("the call returned %+v, %v, want a successful empty result", result, err)
	}
}

// TestYieldOffersTimeoutWithTheTimerFeed covers the gate: the timer feed
// makes the optional timeout available, in the schema and in the prompt.
func TestYieldOffersTimeoutWithTheTimerFeed(t *testing.T) {
	s := newYieldTestSession(t, WithFeeds(TimerFeed()))
	tool := s.opts.Tools[YieldToolName]
	spec := tool.Spec()
	if _, ok := yieldSchemaProperties(t, spec)["timeout"]; !ok {
		t.Fatal("the schema offers no timeout with the timer feed")
	}
	if got := tool.(PromptContributor).PromptSection(prompt.Env{}); !strings.Contains(got, "timeout") {
		t.Errorf("the prompt section names no timeout with the timer feed: %q", got)
	}

	for _, args := range []string{`{}`, `{"timeout":"5m"}`, `{"timeout":"1h30m"}`} {
		if _, err := tool.Prepare(json.RawMessage(args), PrepareEnv{}); err != nil {
			t.Errorf("refused %s: %v", args, err)
		}
	}
	for _, args := range []string{
		`{"timeout":"0s"}`, `{"timeout":"-5m"}`, `{"timeout":"oops"}`,
		`{"timeout":5}`, `{"timeout":null}`, `{"timeout":"5m","text":"wait"}`,
	} {
		if _, err := tool.Prepare(json.RawMessage(args), PrepareEnv{}); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
}

// TestYieldRefusesTimeoutWithoutTheTimerFeed covers the other side of
// the gate: a call that names a timeout is refused, not ignored.
func TestYieldRefusesTimeoutWithoutTheTimerFeed(t *testing.T) {
	s := newYieldTestSession(t)
	tool := s.opts.Tools[YieldToolName]
	_, err := tool.Prepare(json.RawMessage(`{"timeout":"5m"}`), PrepareEnv{})
	if err == nil || !strings.Contains(err.Error(), "no timeout") {
		t.Errorf("the timeout was not refused: %v", err)
	}
}

// TestYieldTimeoutReadsPositiveDurations covers the helper the run calls
// after validation: absent is zero, a positive Go duration is returned,
// and everything else is a refusal.
func TestYieldTimeoutReadsPositiveDurations(t *testing.T) {
	for name, tc := range map[string]struct {
		args string
		want time.Duration
	}{
		"empty arguments": {``, 0},
		"empty object":    {`{}`, 0},
		"minutes":         {`{"timeout":"5m"}`, 5 * time.Minute},
		"compound":        {`{"timeout":"1h30m"}`, 90 * time.Minute},
		"sub-second":      {`{"timeout":"500ms"}`, 500 * time.Millisecond},
	} {
		got, err := yieldTimeout(json.RawMessage(tc.args))
		if err != nil || got != tc.want {
			t.Errorf("%s: got %s, %v, want %s", name, got, err, tc.want)
		}
	}
	for name, args := range map[string]string{
		"zero":           `{"timeout":"0s"}`,
		"negative":       `{"timeout":"-5m"}`,
		"not a duration": `{"timeout":"oops"}`,
		"not a string":   `{"timeout":5}`,
		"null":           `{"timeout":null}`,
		"another key":    `{"text":"wait"}`,
		"not an object":  `[]`,
		"null object":    `null`,
	} {
		if _, err := yieldTimeout(json.RawMessage(args)); err == nil {
			t.Errorf("%s: accepted %s", name, args)
		}
	}
}

// TestYieldNameIsReserved covers the reservation: a linked tool cannot
// take the core's name, whether the session offers yield or not.
func TestYieldNameIsReserved(t *testing.T) {
	s, err := New(Options{
		SessionID:  "s1",
		Model:      ModelInfo{ModelID: "test-model", ContextLimit: 4096, Ops: []Op{OpChat}},
		Transport:  silentTransport{},
		WorkingDir: t.TempDir(),
		Tools:      map[string]Tool{YieldToolName: yieldBackgroundTool{}},
		ToolOrder:  []string{YieldToolName},
	})
	if s != nil {
		s.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "the core's own") {
		t.Errorf("the reserved name was accepted: %v", err)
	}
}
