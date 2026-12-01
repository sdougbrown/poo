package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
)

func TestDurationBudgetWarningFiresOnceAt90Percent(t *testing.T) {
	var mu sync.Mutex
	cur := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	callNum := 0
	tool := &echoTool{result: "ok"}
	tool.call = func(ctx context.Context) (poo.ToolResult, error) {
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
		return poo.ToolResult{Text: "ok"}, nil
	}

	callTurn := func(id string) fakeResponse {
		return fakeResponse{
			calls: []poo.ToolCall{{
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
	opts.MaxDuration = 10 * time.Minute
	s := newTestSession(t, opts)
	poo.SetNowForTest(s, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	})

	res := runSession(t, s, "go")
	if res.Reason != poo.ReasonEndTurn {
		t.Fatalf("settled %q, want %q", res.Reason, poo.ReasonEndTurn)
	}

	reqs := tr.Requests()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4", len(reqs))
	}

	countNotices := func(msgs []poo.Message) int {
		n := 0
		for _, m := range msgs {
			if m.Role == poo.RoleUser && m.Origin == poo.OriginNotice && strings.Contains(m.Text(), "Time budget notice:") {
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
