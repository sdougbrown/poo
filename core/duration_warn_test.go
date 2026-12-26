package core_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

func TestDurationNotices(t *testing.T) {
	var mu sync.Mutex
	cur := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	callNum := 0
	tool := &echoTool{result: "ok"}
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		callNum++
		switch callNum {
		case 1:
			advance(5 * time.Minute)
		case 2:
			advance(150 * time.Second)
		case 3:
			advance(90 * time.Second)
		case 4:
			advance(time.Second)
		}
		return core.ToolResult{Text: "ok"}, nil
	}

	callTurn := func(id string) fakeResponse {
		return fakeResponse{
			calls: []core.ToolCall{{
				CallID:    id,
				Name:      "echo",
				Arguments: json.RawMessage(`{"text":"hi"}`),
			}},
		}
	}
	tr := scripted([]fakeResponse{
		callTurn("c1"),
		callTurn("c2"),
		callTurn("c3"), callTurn("c4"),
		{text: "wrapped up"},
	})

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.MaxDuration = 10 * time.Minute
	s := newTestSession(t, opts)
	core.SetNowForTest(s, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	})

	res := runSession(t, s, "go")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("settled %q, want %q", res.Reason, core.ReasonEndTurn)
	}

	checkNotices(t, tr.Requests(), "Run time limit: 10m0s.", "5m0s remaining of 10m0s.", "2m30s remaining of 10m0s.", "1m0s remaining of 10m0s.", "")
}

func TestDurationNoticesCoalesceAtContextDeadline(t *testing.T) {
	var mu sync.Mutex
	// Base the fake clock on the current wall clock so context.WithDeadline
	// stays 10 minutes in the future in real time while the fake clock jumps.
	cur := time.Now().UTC().Truncate(time.Second)
	deadline := cur.Add(10 * time.Minute)
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	callNum := 0
	tool := &echoTool{result: "ok"}
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		callNum++
		switch callNum {
		case 1:
			advance(8 * time.Minute)
		case 2:
			advance(1*time.Minute + 12*time.Second)
		case 3:
			advance(24 * time.Second)
		}
		return core.ToolResult{Text: "ok"}, nil
	}

	callTurn := func(id string) fakeResponse {
		return fakeResponse{
			calls: []core.ToolCall{{
				CallID:    id,
				Name:      "echo",
				Arguments: json.RawMessage(`{"text":"hi"}`),
			}},
		}
	}
	tr := scripted([]fakeResponse{
		callTurn("c1"),
		callTurn("c2"),
		callTurn("c3"),
		{text: "wrapped up"},
	})

	opts := testOptions(t, tr, tool, &recordingSink{})
	// MaxDuration left at 0: warning must derive from the context deadline.
	s := newTestSession(t, opts)
	core.SetNowForTest(s, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	})

	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if _, err := s.Prompt(ctx, "go"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("settled %q, want %q", res.Reason, core.ReasonEndTurn)
	}

	checkNotices(t, tr.Requests(), "Run time limit: 10m0s.", "2m0s remaining of 10m0s.", "48s remaining of 10m0s.", "")
}

func checkNotices(t *testing.T, reqs []core.ChatRequest, want ...string) {
	t.Helper()
	if len(reqs) != len(want) {
		t.Fatalf("got %d requests, want %d", len(reqs), len(want))
	}
	var history []string
	for i, r := range reqs {
		if want[i] != "" {
			history = append(history, want[i])
		}
		var got []string
		for _, m := range r.Messages {
			if m.Origin == core.OriginNotice {
				got = append(got, m.Text())
			}
		}
		if !slices.Equal(got, history) {
			t.Errorf("turn %d: got %q, want %q", i+1, got, history)
		}
	}
}
