package yield_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/tool/yield"
)

func schemaProperties(t *testing.T, spec core.ToolSpec) map[string]any {
	t.Helper()
	var parsed struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(spec.Schema, &parsed); err != nil {
		t.Fatalf("decoding schema: %v", err)
	}
	return parsed.Properties
}

func TestSpecAndPrompt(t *testing.T) {
	plain := yield.New()
	spec := plain.Spec()
	if spec.Name != yield.ToolName || spec.Class != core.ClassReadOnly || spec.Background != core.BackgroundNever {
		t.Errorf("plain spec = %+v, want read-only non-background yield", spec)
	}
	if _, ok := schemaProperties(t, spec)["timeout"]; ok {
		t.Error("plain schema offers timeout without WithTimeout")
	}
	if got := plain.PromptSection(prompt.Env{}); strings.Contains(got, "timeout") {
		t.Errorf("plain prompt mentions timeout: %q", got)
	} else if strings.Contains(got, "\n\n") {
		t.Errorf("plain prompt has extra blank line: %q", got)
	}

	timed := yield.New(yield.WithTimeout())
	timedSpec := timed.Spec()
	if _, ok := schemaProperties(t, timedSpec)["timeout"]; !ok {
		t.Fatal("timed schema omits timeout with WithTimeout")
	}
	if got := timed.PromptSection(prompt.Env{}); !strings.Contains(got, "timeout") {
		t.Errorf("timed prompt omits timeout: %q", got)
	} else if strings.Contains(got, "\n\n") {
		t.Errorf("timed prompt has extra blank line: %q", got)
	}
}

func TestPrepareAndCall(t *testing.T) {
	plain := yield.New()
	for _, args := range []string{"", "  ", `{}`} {
		p, err := plain.Prepare(json.RawMessage(args), core.PrepareEnv{})
		if err != nil {
			t.Errorf("plain refused %q: %v", args, err)
			continue
		}
		yr, ok := p.(core.YieldResult)
		if !ok || yr.YieldTimeout() != 0 {
			t.Errorf("plain %q: got %T (%v), want YieldResult(0)", args, p, p)
		}
	}
	if _, err := plain.Prepare(json.RawMessage(`{"timeout":"5m"}`), core.PrepareEnv{}); err == nil || !strings.Contains(err.Error(), "no timeout") {
		t.Errorf("plain timeout error = %v, want 'no timeout'", err)
	}

	timed := yield.New(yield.WithTimeout())
	for _, tc := range []struct {
		args string
		want time.Duration
	}{
		{"", 0},
		{`{}`, 0},
		{`{"timeout":"5m"}`, 5 * time.Minute},
		{`{"timeout":"1h30m"}`, 90 * time.Minute},
		{`{"timeout":"500ms"}`, 500 * time.Millisecond},
	} {
		p, err := timed.Prepare(json.RawMessage(tc.args), core.PrepareEnv{})
		if err != nil {
			t.Errorf("timed refused %q: %v", tc.args, err)
			continue
		}
		yr, ok := p.(core.YieldResult)
		if !ok || yr.YieldTimeout() != tc.want {
			t.Errorf("timed %q: got %T, want timeout %s", tc.args, p, tc.want)
		}
		res, err := timed.Call(context.Background(), p, core.ToolEnv{})
		if err != nil || res.IsError || res.Text != "" {
			t.Errorf("Call(%q) = %+v, %v; want empty OK result", tc.args, res, err)
		}
	}

	for _, args := range []string{
		`{"timeout":"0s"}`,
		`{"timeout":"-5m"}`,
		`{"timeout":"oops"}`,
		`{"timeout":5}`,
		`{"timeout":null}`,
		`{"timeout":"5m","text":"wait"}`,
		`[]`,
		`null`,
		`{} {}`,
	} {
		if _, err := timed.Prepare(json.RawMessage(args), core.PrepareEnv{}); err == nil {
			t.Errorf("timed accepted %s", args)
		}
	}

	if _, err := timed.Call(context.Background(), unprepared{}, core.ToolEnv{}); err == nil {
		t.Error("Call accepted an unprepared value")
	}
}

type unprepared struct{}

func (unprepared) Summary() string { return "unprepared" }

func TestSessionSchemaRefusesTimeoutWithoutOption(t *testing.T) {
	tr := &oneShotTransport{
		turns: [][]core.StreamItem{
			{
				{Kind: "tool_call", ToolCall: &core.ToolCallDelta{ID: "bad", Name: yield.ToolName, Arguments: json.RawMessage(`{"timeout":"5m"}`), Complete: true}},
				{Kind: "finish", FinishReason: core.FinishToolCalls},
			},
			{
				{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "ok"}},
				{Kind: "finish", FinishReason: core.FinishStop},
			},
		},
	}
	s, err := core.New(core.Options{
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 4096, Ops: []core.Op{core.OpChat}},
		Transport:  tr,
		WorkingDir: t.TempDir(),
		Tools:      map[string]core.Tool{yield.ToolName: yield.New()},
		ToolOrder:  []string{yield.ToolName},
	})
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer s.Close()

	if _, err := s.Prompt(context.Background(), "wait"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if tr.requests != 2 {
		t.Fatalf("requests = %d, want 2 (timeout refused by schema)", tr.requests)
	}
	if !strings.Contains(tr.toolFeedback, "timeout") {
		t.Fatalf("tool feedback = %q, want schema refusal naming timeout", tr.toolFeedback)
	}
}

type oneShotTransport struct {
	turns        [][]core.StreamItem
	requests     int
	toolFeedback string
}

func (tr *oneShotTransport) Stream(_ context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	idx := tr.requests
	tr.requests++
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Kind == core.ContentToolResult {
				tr.toolFeedback += b.Text
			}
		}
	}
	if idx >= len(tr.turns) {
		return &sliceReader{}, core.Rendered{}, nil
	}
	return &sliceReader{items: tr.turns[idx]}, core.Rendered{}, nil
}

func (*oneShotTransport) Fork(context.Context, core.Rendered, []core.Message, int, core.ForkOptions) (core.StreamReader, error) {
	return &sliceReader{}, nil
}

type sliceReader struct {
	items []core.StreamItem
	i     int
}

func (r *sliceReader) Next() (core.StreamItem, error) {
	if r.i >= len(r.items) {
		return core.StreamItem{}, io.EOF
	}
	item := r.items[r.i]
	r.i++
	return item, nil
}

func (*sliceReader) Close() error { return nil }
