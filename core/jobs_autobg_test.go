package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
)

type autoBgTool struct {
	name      string
	fgTimeout time.Duration
	jobAsk    time.Duration
	started   chan struct{}
	release   chan struct{}

	mu       sync.Mutex
	progress string
	result   string
}

func (a *autoBgTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:       a.name,
		Schema:     json.RawMessage(`{"type":"object","additionalProperties":false}`),
		Class:      core.ClassReadOnly,
		Background: core.BackgroundAllowed,
	}
}

func (a *autoBgTool) CanBackgroundRunningCall() bool { return true }

func (a *autoBgTool) ForegroundTimeout(core.Prepared, core.ToolSettings) time.Duration {
	return a.fgTimeout
}

func (a *autoBgTool) JobTimeout(core.Prepared, core.ToolSettings) time.Duration {
	return a.jobAsk
}

func (a *autoBgTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return autoBgPrepared{name: a.name}, nil
}

func (a *autoBgTool) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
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
		return core.ToolResult{Text: text}, nil
	case <-ctx.Done():
		return core.ToolResult{Text: "timed out", IsError: true}, nil
	}
}

type autoBgPrepared struct{ name string }

func (p autoBgPrepared) Summary() string               { return p.name }
func (p autoBgPrepared) CanonicalKey() json.RawMessage { return json.RawMessage(`{}`) }

func TestAutoBackgroundPromotesLongForegroundCallWithProgress(t *testing.T) {
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 400 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		progress:  "compiling step 1\ncompiling step 2\n",
		result:    "build complete",
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "waiting for j1"},
		{text: "all done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: core.JobOptions{
			AutoBackground: 100 * time.Millisecond,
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
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("Reason = %q, want end_turn", res.Reason)
	}

	var receipt string
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
			receipt = r.Text
			break
		}
	}
	for _, want := range []string{
		"auto-promoted to job j1 · work after 100ms",
		"Output so far:\ncompiling step 1\ncompiling step 2",
		`action: "cancel"`,
	} {
		if !strings.Contains(receipt, want) {
			t.Errorf("receipt = %q, want substring %q", receipt, want)
		}
	}
	if d := receiptTimeout(t, receipt); d < 400*time.Millisecond || d >= 800*time.Millisecond {
		t.Errorf("receipt timeout = %v, want the unspent part of the 800ms promoted bound", d)
	}
}

// receiptTimeout reads the duration a promotion receipt names.
func receiptTimeout(t *testing.T, receipt string) time.Duration {
	t.Helper()
	const marker = "(timeout "
	at := strings.Index(receipt, marker)
	if at < 0 {
		t.Fatalf("receipt = %q, want a timeout", receipt)
	}
	rest := receipt[at+len(marker):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		t.Fatalf("receipt = %q, want a closed timeout", receipt)
	}
	d, err := time.ParseDuration(rest[:end])
	if err != nil {
		t.Fatalf("receipt timeout %q: %v", rest[:end], err)
	}
	return d
}

func TestAutoBackgroundTimeoutIsTwiceForegroundCappedAtJobTimeout(t *testing.T) {
	t.Run("2x foreground timeout", func(t *testing.T) {
		tool := &autoBgTool{
			name:      "work",
			fgTimeout: 400 * time.Millisecond,
			started:   make(chan struct{}, 1),
			release:   make(chan struct{}),
		}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
			{text: "waiting"},
			{text: "saw timeout"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, core.Options{
			Transport:  tr,
			Tools:      map[string]core.Tool{"work": tool},
			ToolOrder:  []string{"work"},
			Sink:       sink,
			SessionID:  "s-autobg-2x",
			Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: core.JobOptions{
				AutoBackground: 100 * time.Millisecond,
				Timeout:        5 * time.Second,
			},
		})
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		res, err := s.Wait(ctx)
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if res.Reason != core.ReasonEndTurn {
			t.Fatalf("Reason = %q, want end_turn", res.Reason)
		}
		var ended *core.JobEndedRecord
		var receipt string
		for _, rec := range sink.allRecords() {
			switch r := rec.(type) {
			case *core.JobEndedRecord:
				ended = r
			case *core.ToolResultRecord:
				if r.Outcome == core.OutcomeStarted {
					receipt = r.Text
				}
			}
		}
		if ended == nil || !ended.TimedOut {
			t.Fatalf("job.ended = %+v, want TimedOut=true", ended)
		}
		if d := receiptTimeout(t, receipt); d < 400*time.Millisecond || d >= 800*time.Millisecond {
			t.Errorf("receipt timeout = %v, want at least the foreground bound and less than 2x it", d)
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
			{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
			{text: "waiting"},
			{text: "saw cap"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, core.Options{
			Transport:  tr,
			Tools:      map[string]core.Tool{"work": tool},
			ToolOrder:  []string{"work"},
			Sink:       sink,
			SessionID:  "s-autobg-cap",
			Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: core.JobOptions{
				AutoBackground: 25 * time.Millisecond,
				Timeout:        120 * time.Millisecond,
			},
		})
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := s.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		var receipt string
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
				receipt = r.Text
				break
			}
		}
		if d := receiptTimeout(t, receipt); d <= 0 || d >= 120*time.Millisecond {
			t.Errorf("receipt timeout = %v, want it under the 120ms job timeout", d)
		}
		if !strings.Contains(receipt, "Output so far: (no output yet)") {
			t.Errorf("receipt = %q, want empty-output note", receipt)
		}
	})

	t.Run("the call's ask extends the cap", func(t *testing.T) {
		tool := &autoBgTool{
			name:      "work",
			fgTimeout: 400 * time.Millisecond,
			jobAsk:    5 * time.Second,
			started:   make(chan struct{}, 1),
			release:   make(chan struct{}),
		}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
			{text: "waiting"},
			{text: "saw the extended cap"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, core.Options{
			Transport:  tr,
			Tools:      map[string]core.Tool{"work": tool},
			ToolOrder:  []string{"work"},
			Sink:       sink,
			SessionID:  "s-autobg-ask",
			Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: core.JobOptions{
				AutoBackground: 100 * time.Millisecond,
				Timeout:        120 * time.Millisecond,
			},
		})
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := s.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		var receipt string
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
				receipt = r.Text
				break
			}
		}
		if d := receiptTimeout(t, receipt); d <= 120*time.Millisecond {
			t.Errorf("receipt timeout = %v, want it past the session's 120ms bound", d)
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
		{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-off",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: core.JobOptions{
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
		{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "waiting"},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-tail",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: core.JobOptions{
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
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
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

// TestAutoBackgroundAcceptanceFailureDoesNotDeadlock covers a failed move:
// when the job.started record cannot be written, startJob cancels the call
// and sends nil on the transfer channel. The promotion goroutine must treat
// that as the only transfer it will get and settle the run, not wait forever
// for a job that was never admitted.
func TestAutoBackgroundAcceptanceFailureDoesNotDeadlock(t *testing.T) {
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 100 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "unexpected"},
	})
	sink := &failingSink{failRecord: "job.started"}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-failed-start",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: core.JobOptions{
			AutoBackground: 25 * time.Millisecond,
			Timeout:        5 * time.Second,
		},
	})
	if _, err := s.Prompt(context.Background(), "run"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("the run did not settle after the failed promotion: %v (state %s)", err, s.State())
	}
	if res.Reason != core.ReasonStoreError {
		t.Errorf("the run settled %q, want store_error", res.Reason)
	}
}

// TestAutoBackgroundProgressTailCapsLongOutputBytes covers the byte cap:
// a 20-line tail can still exceed progressTailMaxBytes, and the cut must
// stay under the cap and on a rune boundary. The lines are sized so the
// byte cut lands inside a multi-byte rune.
func TestAutoBackgroundProgressTailCapsLongOutputBytes(t *testing.T) {
	const runesPerLine = 52
	const lines = 25
	var b strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&b, "line %02d %s\n", i, strings.Repeat("é", runesPerLine))
	}
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 100 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		progress:  b.String(),
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "waiting"},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-tail-bytes",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: core.JobOptions{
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
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
			receipt = r.Text
			break
		}
	}
	const marker = "Output so far:\n"
	at := strings.Index(receipt, marker)
	if at < 0 {
		t.Fatalf("receipt = %q, want an output tail", receipt)
	}
	tail := receipt[at+len(marker):]
	if !strings.HasPrefix(tail, "...\n") {
		t.Errorf("tail = %q, want the truncation marker first", tail)
	}
	if !utf8.ValidString(tail) {
		t.Errorf("tail = %q, want valid UTF-8 after the byte cut", tail)
	}
	// The marker adds four bytes above the 2000-byte content cap.
	if len(tail) > 2004 {
		t.Errorf("tail is %d bytes, want at most 2004", len(tail))
	}
	lastLine := fmt.Sprintf("line %02d %s", lines, strings.Repeat("é", runesPerLine))
	if !strings.HasSuffix(tail, lastLine) {
		t.Errorf("tail = %q, want it to end with %q", tail, lastLine)
	}
	if strings.Contains(tail, "line 06") {
		t.Errorf("tail = %q, should not contain the trimmed early line 06", tail)
	}
}
