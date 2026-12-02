package poo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
)

type autoBgTool struct {
	name      string
	fgTimeout time.Duration
	started   chan struct{}
	release   chan struct{}

	mu       sync.Mutex
	progress string
	result   string
}

func (a *autoBgTool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:       a.name,
		Schema:     json.RawMessage(`{"type":"object","additionalProperties":false}`),
		Class:      poo.ClassReadOnly,
		Background: poo.BackgroundAllowed,
	}
}

func (a *autoBgTool) CanBackgroundRunningCall() bool { return true }

func (a *autoBgTool) ForegroundTimeout(poo.Prepared, poo.ToolSettings) time.Duration {
	return a.fgTimeout
}

func (a *autoBgTool) Prepare(json.RawMessage, poo.PrepareEnv) (poo.Prepared, error) {
	return autoBgPrepared{name: a.name}, nil
}

func (a *autoBgTool) Call(ctx context.Context, _ poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	if env.SetProgress != nil {
		env.SetProgress(func() string {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.progress
		})
	}
	select {
	case a.started <- struct{}{}:
	default:
	}
	select {
	case <-a.release:
		a.mu.Lock()
		text := a.result
		a.mu.Unlock()
		return poo.ToolResult{Text: text}, nil
	case <-ctx.Done():
		return poo.ToolResult{Text: "timed out", IsError: true}, nil
	}
}

type autoBgPrepared struct{ name string }

func (p autoBgPrepared) Summary() string               { return p.name }
func (p autoBgPrepared) CanonicalKey() json.RawMessage { return json.RawMessage(`{}`) }

func TestAutoBackgroundPromotesLongForegroundCallWithProgress(t *testing.T) {
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 100 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		progress:  "compiling step 1\ncompiling step 2\n",
		result:    "build complete",
	}
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "waiting for j1"},
		{text: "all done"},
	})
	sink := &recordingSink{}
	opts := poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: poo.JobOptions{
			AutoBackground: 40 * time.Millisecond,
			Timeout:        5 * time.Second,
		},
	}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "build it"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "auto-promoted job receipt", func() bool {
		return sink.count("job.started") == 1
	})
	close(tool.release)

	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != poo.ReasonEndTurn {
		t.Fatalf("Reason = %q, want end_turn", res.Reason)
	}

	var receipt string
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*poo.ToolResultRecord); ok && r.Outcome == poo.OutcomeStarted {
			receipt = r.Text
			break
		}
	}
	for _, want := range []string{
		"auto-promoted to job j1 · work after 40ms",
		"(timeout 200ms)",
		"Output so far:\ncompiling step 1\ncompiling step 2",
		"cancel_job",
	} {
		if !strings.Contains(receipt, want) {
			t.Errorf("receipt = %q, want substring %q", receipt, want)
		}
	}
}

func TestAutoBackgroundTimeoutIsTwiceForegroundCappedAtJobTimeout(t *testing.T) {
	t.Run("2x foreground timeout", func(t *testing.T) {
		tool := &autoBgTool{
			name:      "work",
			fgTimeout: 80 * time.Millisecond,
			started:   make(chan struct{}, 1),
			release:   make(chan struct{}),
		}
		tr := scripted([]fakeResponse{
			{calls: []poo.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
			{text: "waiting"},
			{text: "saw timeout"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, poo.Options{
			Transport:  tr,
			Tools:      map[string]poo.Tool{"work": tool},
			ToolOrder:  []string{"work"},
			Sink:       sink,
			SessionID:  "s-autobg-2x",
			Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: poo.JobOptions{
				AutoBackground: 25 * time.Millisecond,
				Timeout:        5 * time.Second,
			},
		})
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		res, err := s.Wait(context.Background())
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if res.Reason != poo.ReasonEndTurn {
			t.Fatalf("Reason = %q, want end_turn", res.Reason)
		}
		var ended *poo.JobEndedRecord
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*poo.JobEndedRecord); ok {
				ended = r
				break
			}
		}
		if ended == nil || !ended.TimedOut {
			t.Fatalf("job.ended = %+v, want TimedOut=true", ended)
		}
	})

	t.Run("capped at jobs.timeout", func(t *testing.T) {
		tool := &autoBgTool{
			name:      "work",
			fgTimeout: 500 * time.Millisecond,
			started:   make(chan struct{}, 1),
			release:   make(chan struct{}),
		}
		tr := scripted([]fakeResponse{
			{calls: []poo.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
			{text: "waiting"},
			{text: "saw cap"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, poo.Options{
			Transport:  tr,
			Tools:      map[string]poo.Tool{"work": tool},
			ToolOrder:  []string{"work"},
			Sink:       sink,
			SessionID:  "s-autobg-cap",
			Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: poo.JobOptions{
				AutoBackground: 25 * time.Millisecond,
				Timeout:        120 * time.Millisecond,
			},
		})
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		var receipt string
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*poo.ToolResultRecord); ok && r.Outcome == poo.OutcomeStarted {
				receipt = r.Text
				break
			}
		}
		if !strings.Contains(receipt, "(timeout 120ms)") {
			t.Errorf("receipt = %q, want capped timeout 120ms", receipt)
		}
		if !strings.Contains(receipt, "Output so far: (no output yet)") {
			t.Errorf("receipt = %q, want empty-output note", receipt)
		}
	})
}

func TestAutoBackgroundDisabledWhenZero(t *testing.T) {
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 100 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		result:    "sync ok",
	}
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-off",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: poo.JobOptions{
			AutoBackground: 0,
			Timeout:        5 * time.Second,
		},
	})
	if _, err := s.Prompt(context.Background(), "run"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	<-tool.started
	time.Sleep(40 * time.Millisecond)
	close(tool.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := sink.count("job.started"); got != 0 {
		t.Fatalf("job.started count = %d, want 0 when AutoBackground is disabled", got)
	}
}

func TestAutoBackgroundProgressTailCapsLongOutput(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "line %02d\n", i)
	}
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 100 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		progress:  b.String(),
		result:    "done",
	}
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "waiting"},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-tail",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: poo.JobOptions{
			AutoBackground: 25 * time.Millisecond,
			Timeout:        5 * time.Second,
		},
	})
	if _, err := s.Prompt(context.Background(), "run"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "auto-promoted job receipt", func() bool {
		return sink.count("job.started") == 1
	})
	close(tool.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	var receipt string
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*poo.ToolResultRecord); ok && r.Outcome == poo.OutcomeStarted {
			receipt = r.Text
			break
		}
	}
	if !strings.Contains(receipt, "...\nline 11") || !strings.Contains(receipt, "line 30") {
		t.Errorf("receipt = %q, want last 20 lines (11..30) with ellipsis", receipt)
	}
	if strings.Contains(receipt, "line 01") {
		t.Errorf("receipt = %q, should not contain trimmed early line 01", receipt)
	}
}
