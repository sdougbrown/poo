package poo

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type durationTestTransport struct {
	mu       sync.Mutex
	turns    [][]StreamItem
	requests []ChatRequest
}

func (p *durationTestTransport) Stream(ctx context.Context, req ChatRequest) (StreamReader, Rendered, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	idx := len(p.requests) - 1
	var items []StreamItem
	if idx < len(p.turns) {
		items = p.turns[idx]
	} else {
		items = []StreamItem{
			{Kind: "delta", Delta: &Delta{Kind: "text", Text: "done"}},
			{Kind: "finish", FinishReason: FinishStop},
		}
	}
	p.mu.Unlock()
	return &durationTestStream{items: items}, Rendered{}, nil
}

func (p *durationTestTransport) Fork(ctx context.Context, prev Rendered, appended []Message, maxTokens int, opts ForkOptions) (StreamReader, error) {
	return nil, io.EOF
}

type durationTestStream struct {
	items []StreamItem
	i     int
}

func (s *durationTestStream) Next() (StreamItem, error) {
	if s.i >= len(s.items) {
		return StreamItem{}, io.EOF
	}
	item := s.items[s.i]
	s.i++
	return item, nil
}

func (s *durationTestStream) Close() error { return nil }

type durationTestTool struct {
	onCall func()
}

type durationTestPrepared struct{}

func (durationTestPrepared) Summary() string { return "noop" }

func (t *durationTestTool) Spec() ToolSpec {
	return ToolSpec{
		Name:   "noop",
		Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Class:  ClassReadOnly,
	}
}

func (t *durationTestTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	return durationTestPrepared{}, nil
}

func (t *durationTestTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	if t.onCall != nil {
		t.onCall()
	}
	return ToolResult{Text: "ok"}, nil
}

func TestDurationBudgetWarningFiresOnceAt90Percent(t *testing.T) {
	var mu sync.Mutex
	cur := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	callNum := 0
	tool := &durationTestTool{
		onCall: func() {
			callNum++
			switch callNum {
			case 1:
				// 80% elapsed: below the 90% threshold, no warning yet.
				advance(8 * time.Minute)
			case 2:
				// 92% elapsed (9m12s of 10m): crosses 90%, warning fires once.
				advance(1*time.Minute + 12*time.Second)
			case 3:
				// 96% elapsed: already warned, must not warn again.
				advance(24 * time.Second)
			}
		},
	}

	toolCallTurn := func(id string) []StreamItem {
		return []StreamItem{
			{Kind: "tool_call", ToolCall: &ToolCallDelta{ID: id, Name: "noop", Arguments: json.RawMessage(`{}`)}},
			{Kind: "finish", FinishReason: FinishToolCalls},
		}
	}
	tr := &durationTestTransport{
		turns: [][]StreamItem{
			toolCallTurn("c1"),
			toolCallTurn("c2"),
			toolCallTurn("c3"),
			{
				{Kind: "delta", Delta: &Delta{Kind: "text", Text: "wrapped up"}},
				{Kind: "finish", FinishReason: FinishStop},
			},
		},
	}

	s, err := New(Options{
		Transport:   tr,
		Model:       ModelInfo{Name: "m", ContextLimit: 100000},
		Tools:       map[string]Tool{"noop": tool},
		ToolOrder:   []string{"noop"},
		MaxDuration: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}

	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != ReasonEndTurn {
		t.Fatalf("settled %q, want %q", res.Reason, ReasonEndTurn)
	}

	tr.mu.Lock()
	reqs := append([]ChatRequest(nil), tr.requests...)
	tr.mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(reqs))
	}

	countNotices := func(msgs []Message) int {
		n := 0
		for _, m := range msgs {
			if m.Role == RoleUser && m.Origin == OriginNotice && strings.Contains(m.Text(), "Time budget notice:") {
				n++
			}
		}
		return n
	}

	if got := countNotices(reqs[0].Messages); got != 0 {
		t.Errorf("turn 1 saw %d budget notices, want 0", got)
	}
	if got := countNotices(reqs[1].Messages); got != 0 {
		t.Errorf("turn 2 (80%% elapsed) saw %d budget notices, want 0", got)
	}
	if got := countNotices(reqs[2].Messages); got != 1 {
		t.Errorf("turn 3 (92%% elapsed) saw %d budget notices, want 1", got)
	}
	if got := countNotices(reqs[3].Messages); got != 1 {
		t.Errorf("turn 4 (96%% elapsed) saw %d budget notices, want 1 (fired once)", got)
	}
}
