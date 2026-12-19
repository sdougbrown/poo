package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

const privateReceipt = "private PID 42 /log"

// The callback pauses on either side of commit without parking the job's
// Wait goroutine. A session cancellation kills only an uncommitted service.
type serviceTool struct {
	*pootest.JobTool
	containedOnly bool
	before, after func()
	started       chan core.ToolEnv
	killed        atomic.Bool
}

func newServiceTool() *serviceTool {
	return &serviceTool{JobTool: pootest.NewJobTool("job", core.BackgroundAllowed), started: make(chan core.ToolEnv, 1)}
}

func (*serviceTool) ClassifyBackground(raw json.RawMessage) (core.BackgroundIntent, error) {
	return core.BackgroundIntent{Effective: raw, Service: true}, nil
}

func (*serviceTool) BackgroundShorthand(json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("legacy shorthand consulted after classification")
}

func (p *serviceTool) CanDetachService() bool { return !p.containedOnly }

func (p *serviceTool) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	detached := make(chan struct{})
	if env.SetDetach != nil {
		env.SetDetach(func(commit func(string) error) (string, error) {
			if p.before != nil {
				p.before()
			}
			if err := commit(privateReceipt); err != nil {
				return "", err
			}
			close(detached)
			if p.after != nil {
				p.after()
			}
			return privateReceipt, nil
		})
	}
	p.started <- env
	select {
	case <-detached:
		return core.ToolResult{}, core.ErrJobDetached
	case <-ctx.Done():
		select {
		case <-detached:
			return core.ToolResult{}, ctx.Err()
		default:
			p.killed.Store(true)
			return core.ToolResult{}, ctx.Err()
		}
	}
}

func startService(t *testing.T, tool *serviceTool, hooks ...core.AfterToolHook) (*core.Session, *recordingSink) {
	t.Helper()
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{jobCall("service", true)}}, {calls: []core.ToolCall{jobCall("second", false)}}, {text: "done"}})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{MaxRunning: 1, Timeout: time.Nanosecond, OnIdle: core.OnIdleHold}
	opts.AfterTool = hooks
	s := newTestSession(t, opts)
	ctx, cancel := context.WithTimeout(t.Context(), sinkWaitCap)
	defer cancel()
	if _, err := s.Prompt(ctx, "start"); err != nil {
		t.Fatal(err)
	}
	if result, err := s.Wait(ctx); err != nil || result.Reason != core.ReasonEndTurn {
		t.Fatalf("settle: %v, %v", result, err)
	}
	env := awaitSignal(t, tool.started, "service to start")
	if !env.Service || (env.SetDetach != nil) == tool.containedOnly {
		t.Fatal("wrong service capabilities")
	}
	return s, sink
}

func TestServiceJobSettlesWithoutReleasingCapacity(t *testing.T) {
	for _, contained := range []bool{false, true} {
		tool := newServiceTool()
		tool.containedOnly = contained
		s, sink := startService(t, tool)
		ctx, cancel := context.WithTimeout(t.Context(), sinkWaitCap)
		if err := s.WaitJobs(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		var receipt string
		var refused, settled bool
		for _, rec := range sink.Records() {
			switch r := rec.(type) {
			case *core.RunSettledRecord:
				settled = slices.Equal(r.Detail.JobsRunning, []string{"j1"})
			case *core.ToolResultRecord:
				if r.Outcome == core.OutcomeStarted {
					receipt = r.Text
				}
				if strings.Contains(r.Text, core.TooManyJobsText) {
					refused = true
				}
			}
		}
		if !settled || !refused || !slices.Equal(s.JobsRunning(), []string{"j1"}) {
			t.Fatalf("settled=%t refused=%t running=%v", settled, refused, s.JobsRunning())
		}
		if !strings.Contains(receipt, "j1") || !strings.Contains(receipt, "session closes") || !strings.Contains(receipt, `jobs(action="cancel"`) || strings.Contains(receipt, `jobs(action="detach"`) == contained {
			t.Errorf("receipt: %q", receipt)
		}
		if contained {
			if _, err := s.DetachJob(t.Context(), "j1"); !errors.Is(err, core.ErrJobNotDetachable) {
				t.Fatalf("detach: %v", err)
			}
		}
		s.Close()
		if !tool.killed.Load() {
			t.Fatal("close did not stop service")
		}
	}
}

func serviceEnd(t *testing.T, sink *recordingSink) *core.JobEndedRecord {
	t.Helper()
	if n := sink.count("job.ended"); n != 1 {
		t.Fatalf("got %d job ends", n)
	}
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.JobEndedRecord); ok {
			if r.Cause != core.CauseDetached || r.InputID != "" {
				t.Fatalf("detached job end: %+v", r)
			}
			return r
		}
	}
	t.Fatal("missing job end")
	return nil
}

func TestServiceJobClaim(t *testing.T) {
	for _, which := range []string{"cancel first", "close first", "caller cancelled", "detach first"} {
		t.Run(which, func(t *testing.T) {
			tool := newServiceTool()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var s *core.Session
			var sink *recordingSink
			wantErr := core.ErrUnknownJob
			switch which {
			case "cancel first":
				tool.before = func() {
					if err := s.CancelJob("j1"); err != nil {
						t.Fatal(err)
					}
				}
			case "close first":
				tool.before = func() { s.Close() }
			case "caller cancelled":
				tool.before = cancel
				wantErr = context.Canceled
			case "detach first":
				wantErr = nil
				tool.after = func() {
					if err := s.CancelJob("j1"); !errors.Is(err, core.ErrUnknownJob) {
						t.Fatalf("cancel after commit: %v", err)
					}
					s.Close()
				}
			}
			s, sink = startService(t, tool)
			text, err := s.DetachJob(ctx, "j1")
			if !errors.Is(err, wantErr) {
				t.Fatalf("detach: %q, %v", text, err)
			}
			s.Close()
			if tool.killed.Load() != (wantErr != nil) {
				t.Fatalf("killed: %t", tool.killed.Load())
			}
			if wantErr == nil {
				if r := serviceEnd(t, sink); r.Outcome != core.OutcomeOK || text != privateReceipt {
					t.Fatalf("record=%+v receipt=%q", r, text)
				}
			}
		})
	}
}

type serviceHook func(core.HookContext, core.ToolResult) (core.ResultDecision, error)

func (h serviceHook) AfterTool(ctx core.HookContext, _ core.ToolCallInfo, result core.ToolResult) (core.ResultDecision, error) {
	return h(ctx, result)
}

func TestServiceJobDisclosure(t *testing.T) {
	for _, mode := range []string{"replace", "fail", "close", "store", "pending"} {
		t.Run(mode, func(t *testing.T) {
			tool := newServiceTool()
			entered := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := serviceHook(func(_ core.HookContext, result core.ToolResult) (core.ResultDecision, error) {
				if result.Text != privateReceipt {
					t.Errorf("hook received %q", result.Text)
				}
				return core.Replace(core.ToolResult{Text: "approved", Attachments: []core.Attachment{{MediaType: "image/png", Data: []byte{1}}}}), nil
			})
			last := serviceHook(func(h core.HookContext, _ core.ToolResult) (core.ResultDecision, error) {
				switch mode {
				case "close", "pending":
					close(entered)
					<-h.Done()
					return core.Redact(core.ToolResult{}), nil
				case "fail":
					return core.ResultDecision{}, errors.New("sensitive hook failure: " + privateReceipt)
				}
				return core.Keep(), nil
			})
			s, sink := startService(t, tool, first, last)
			if mode == "store" {
				sink.FailAt(sink.Appends() + 1)
			}
			if mode == "close" || mode == "pending" {
				go func() {
					select {
					case <-entered:
						if mode == "close" {
							s.Close()
						} else {
							cancel()
						}
					case <-t.Context().Done():
					}
				}()
			}
			text, err := s.DetachJob(ctx, "j1")
			if mode == "replace" {
				if text != "approved" || err != nil {
					t.Fatalf("receipt=%q err=%v", text, err)
				}
				if row := s.LiveState().Jobs["j1"]; row.Status != "ok" {
					t.Errorf("terminal row: %+v", row)
				}
				if len(s.HeldJobs()) != 0 || len(s.JobsRunning()) != 0 {
					t.Error("detached service still held or running")
				}
			} else {
				want := "service detached, but completion hook or recording did not succeed"
				if mode == "pending" {
					want = "service detached; recording is still pending and unconfirmed"
				}
				if text != "" || err == nil || err.Error() != want {
					t.Fatalf("unsafe response: %q, %v", text, err)
				}
			}
			s.Close()
			if tool.killed.Load() {
				t.Fatal("detached process killed")
			}
			if mode == "store" {
				if !s.Broken() || sink.count("job.ended") != 0 {
					t.Fatal("append failure did not break the session")
				}
				return
			}
			r := serviceEnd(t, sink)
			if mode == "replace" {
				if r.Text != "approved" {
					t.Errorf("recorded %q", r.Text)
				}
			} else if r.Text != "" || r.Original != nil || r.Attachments != nil || r.Hooks != nil || r.Redacted || r.RedactedBy != "" {
				t.Errorf("unsafe record: %+v", r)
			}
		})
	}
}
