package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

const privateReceipt = "private PID 42 /log"

// The callback pauses on either side of commit without parking the job's
// Wait goroutine. A session cancellation kills only an uncommitted service.
type serviceTool struct {
	*pootest.JobTool
	containedOnly bool
	before, after func()
	started       chan core.ToolEnv
	exit          chan struct{}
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
	case <-p.exit:
		return core.ToolResult{Text: "natural exit"}, nil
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
				if r.IsError && strings.Contains(r.Text, "too many jobs") {
					refused = strings.Contains(r.Text, "cancel") && !strings.Contains(r.Text, "end your turn") && strings.Contains(r.Text, "detach") != contained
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

// noDetachBashExecutor starts contained services and ordinary commands but
// reports no detach capability.
type noDetachBashExecutor struct{}

func (noDetachBashExecutor) Name() string { return "no-detach-bash" }

func (noDetachBashExecutor) Capabilities() exec.Capabilities { return exec.Capabilities{} }

func (noDetachBashExecutor) Start(ctx context.Context, _ exec.Command, _ io.Writer) (exec.Process, error) {
	return &blockingBashProcess{ctx: ctx, stopped: make(chan struct{})}, nil
}

func (noDetachBashExecutor) StartService(ctx context.Context, _ exec.Command, _ exec.ServiceOptions) (exec.ServiceProcess, error) {
	return &blockingBashProcess{ctx: ctx, stopped: make(chan struct{})}, nil
}

// blockingBashProcess stays running until it is killed or its context ends.
type blockingBashProcess struct {
	ctx     context.Context
	stopped chan struct{}
	once    sync.Once
}

func (p *blockingBashProcess) Wait() (int, error) {
	select {
	case <-p.stopped:
		return -1, nil
	case <-p.ctx.Done():
		p.Kill()
		return -1, nil
	}
}

func (p *blockingBashProcess) Kill() { p.once.Do(func() { close(p.stopped) }) }

func (p *blockingBashProcess) Stopped() bool {
	select {
	case <-p.stopped:
		return true
	default:
		return false
	}
}

func (*blockingBashProcess) Detach(func(string) error) (string, error) {
	return "", errors.New("detach is not supported")
}

func (*blockingBashProcess) DetachedReceipt() string { return "" }

// TestMixedToolDetachRefusesUnsupportedTargetService covers a session whose
// jobs schema advertises detach because one tool supports it: a running bash
// service whose executor denies detach gets the executor-capability refusal
// on the model-facing path, while a capable tool's service detaches.
func TestMixedToolDetachRefusesUnsupportedTargetService(t *testing.T) {
	const want = "detach isn't supported by this workspace's executor"
	bashTool := bash.New(bash.WithExecutor(noDetachBashExecutor{}))
	capable := newServiceTool()
	serviceArgs, err := json.Marshal(map[string]string{"command": `nohup sleep 30 >./srv.log 2>&1 &`})
	if err != nil {
		t.Fatal(err)
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "start-bash-service", Name: "bash", Arguments: serviceArgs}}},
		{calls: []core.ToolCall{{CallID: "start-bash-job", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 30","background":true}`)}}},
		{calls: []core.ToolCall{jobCall("service", true)}},
		{calls: []core.ToolCall{
			{CallID: "detach-bash-service", Name: "jobs", Arguments: []byte(`{"action":"detach","job":"j1"}`)},
			{CallID: "detach-capable-service", Name: "jobs", Arguments: []byte(`{"action":"detach","job":"j3"}`)},
			{CallID: "detach-ordinary-job", Name: "jobs", Arguments: []byte(`{"action":"detach","job":"j2"}`)},
			{CallID: "cancel-ordinary-job", Name: "jobs", Arguments: []byte(`{"action":"cancel","job":"j2"}`)},
			{CallID: "detach-unknown", Name: "jobs", Arguments: []byte(`{"action":"detach","job":"j9"}`)},
		}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, capable, sink)
	opts.Tools = map[string]core.Tool{"bash": bashTool, "job": capable}
	opts.ToolOrder = []string{"bash", "job"}
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)
	if res := runSession(t, s, "start"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("settle: %+v", res)
	}
	results := map[string]*core.ToolResultRecord{}
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok {
			results[r.CallID] = r
		}
	}
	if r := results["start-bash-service"]; r == nil || r.Outcome != core.OutcomeStarted || strings.Contains(r.Text, `jobs(action="detach"`) {
		t.Fatalf("bash service receipt = %+v", r)
	}
	if r := results["call_service"]; r == nil || r.Outcome != core.OutcomeStarted || !strings.Contains(r.Text, `jobs(action="detach"`) {
		t.Fatalf("capable service receipt = %+v", r)
	}
	checkError := func(callID, wantText string) {
		t.Helper()
		r := results[callID]
		if r == nil || !r.IsError {
			t.Fatalf("%s result = %+v, want error %q", callID, r, wantText)
		}
		_, text, ok := strings.Cut(r.Text, "\n")
		if !ok || text != wantText {
			t.Errorf("%s text = %q, want exact %q", callID, r.Text, wantText)
		}
	}
	checkError("detach-bash-service", want)
	checkError("detach-ordinary-job", core.ErrJobNotDetachable.Error())
	checkError("detach-unknown", core.ErrUnknownJob.Error())
	if r := results["detach-capable-service"]; r == nil || r.IsError || !strings.Contains(r.Text, privateReceipt) {
		t.Fatalf("capable detach result = %+v", r)
	}
	offered := false
	for _, spec := range opts.Transport.(*pootest.Transport).Requests()[0].Tools {
		if spec.Name == core.JobsToolName {
			offered = true
			if !strings.Contains(string(spec.Schema), `"detach"`) {
				t.Errorf("jobs schema omits detach while a capable tool is registered: %s", spec.Schema)
			}
		}
	}
	if !offered {
		t.Fatal("jobs tool was not offered")
	}
	if _, err := s.DetachJob(t.Context(), "j1"); !errors.Is(err, core.ErrJobNotDetachable) {
		t.Errorf("Session.DetachJob on unsupported service: %v, want ErrJobNotDetachable", err)
	}
}

func TestDuplicateServiceAdvice(t *testing.T) {
	for _, contained := range []bool{false, true} {
		tool := newServiceTool()
		tool.containedOnly = contained
		duplicate := jobCall("service", false)
		duplicate.CallID = "duplicate"
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{jobCall("service", true)}}, {calls: []core.ToolCall{duplicate}}, {text: "done"}})
		sink := &recordingSink{}
		s := newTestSession(t, jobOptions(t, tr, tool, sink))
		runSession(t, s, "start")
		var refusal string
		for _, rec := range sink.Records() {
			if r, ok := rec.(*core.ToolResultRecord); ok && r.IsError && r.CallID == "duplicate" {
				refusal = r.Text
			}
		}
		if !strings.Contains(refusal, "j1") || !strings.Contains(refusal, "cancel") || strings.Contains(refusal, "end your turn") || strings.Contains(refusal, "detach") == contained {
			t.Errorf("contained=%t refusal=%q", contained, refusal)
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

func TestServiceDetachDuringClose(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		tool := newServiceTool()
		opts := jobOptions(t, scripted([]fakeResponse{{calls: []core.ToolCall{jobCall("service", true)}}, {text: "done"}}), tool, &recordingSink{})
		started, closing, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		opts.Feeds = []core.FeedSpec{{Name: "gate", Run: func(ctx context.Context, _ core.FeedIO) error {
			close(started)
			<-ctx.Done()
			close(closing)
			<-release
			return ctx.Err()
		}}}
		s := newTestSession(t, opts)
		done := make(chan error, 1)
		beginClose := func() {
			go func() { done <- s.Close() }()
			awaitSignal(t, closing, "close to stop feeds")
		}
		tool.before = func() {
			if inFlight {
				beginClose()
			} else {
				t.Error("called executor after close began")
			}
		}
		runSession(t, s, "start")
		awaitSignal(t, started, "feed startup")
		awaitSignal(t, tool.started, "service startup")
		if !inFlight {
			beginClose()
		}
		text, err := s.DetachJob(t.Context(), "j1")
		close(release)
		if closeErr := awaitSignal(t, done, "close"); closeErr != nil {
			t.Fatal(closeErr)
		}
		if !errors.Is(err, core.ErrUnknownJob) || text != "" || !tool.killed.Load() {
			t.Errorf("inFlight=%t detach=%q err=%v killed=%t", inFlight, text, err, tool.killed.Load())
		}
	}
}

func TestServiceNaturalCompletionWinsBeforeHooks(t *testing.T) {
	tool := newServiceTool()
	tool.exit = make(chan struct{})
	entered, release := make(chan struct{}), make(chan struct{})
	cancel := core.ToolCall{CallID: "cancel", Name: "jobs", Arguments: json.RawMessage(`{"action":"cancel","job":"j1"}`)}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{jobCall("service", true)}}, {text: "started"}, {calls: []core.ToolCall{cancel}}, {text: "done"}})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs.OnIdle = core.OnIdleHold
	opts.AfterTool = []core.AfterToolHook{afterToolFunc(func(ctx core.HookContext, info core.ToolCallInfo, _ core.ToolResult) (core.ResultDecision, error) {
		if info.JobID == "j1" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return core.Keep(), nil
	})}
	s := newTestSession(t, opts)
	runSession(t, s, "start")
	close(tool.exit)
	awaitSignal(t, entered, "natural completion hook")
	runSession(t, s, "cancel")
	if _, err := s.DetachJob(t.Context(), "j1"); !errors.Is(err, core.ErrUnknownJob) {
		t.Errorf("detach: %v", err)
	}
	close(release)
	waitRecords(t, sink, "job.ended", 1)
	var refused, completed bool
	for _, rec := range sink.Records() {
		switch r := rec.(type) {
		case *core.ToolResultRecord:
			if r.CallID == "cancel" {
				refused = r.IsError && strings.Contains(r.Text, core.ErrUnknownJob.Error())
			}
		case *core.JobEndedRecord:
			completed = r.Outcome == core.OutcomeOK && r.Text == "natural exit" && r.Cause == ""
		}
	}
	if !refused || !completed {
		t.Fatalf("cancel refused=%t natural completion=%t", refused, completed)
	}
}

func TestJobsDetachOuterHookFailureWithholdsReceipt(t *testing.T) {
	detach := core.ToolCall{CallID: "detach", Name: "jobs", Arguments: json.RawMessage(`{"action":"detach","job":"j1"}`)}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{jobCall("service", true)}}, {calls: []core.ToolCall{detach}}, {text: "done"}})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, newServiceTool(), sink)
	opts.AfterTool = []core.AfterToolHook{
		afterToolFunc(func(_ core.HookContext, info core.ToolCallInfo, r core.ToolResult) (core.ResultDecision, error) {
			if info.ToolAction != "detach" {
				return core.Keep(), nil
			}
			if r.Text != privateReceipt {
				t.Errorf("outer hook got %q", r.Text)
			}
			return core.Replace(core.ToolResult{Text: "partial " + r.Text, Attachments: []core.Attachment{{MediaType: "image/png", Data: []byte{1}}}}), nil
		}),
		afterToolFunc(func(_ core.HookContext, info core.ToolCallInfo, r core.ToolResult) (core.ResultDecision, error) {
			if info.ToolAction == "detach" {
				return core.ResultDecision{}, errors.New("failure quoting " + r.Text)
			}
			return core.Keep(), nil
		}),
	}
	s := newTestSession(t, opts)
	res := runSession(t, s, "detach")
	if res.Reason != core.ReasonHookError || strings.Contains(res.Detail.Text, privateReceipt) {
		t.Errorf("settle: %+v", res)
	}
	var diagnostic string
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.CallID == "detach" {
			diagnostic = r.Text
			if !r.IsError || strings.Contains(r.Text, privateReceipt) || r.Original != nil || r.Structured != nil || r.Hooks != nil {
				t.Errorf("unsafe result: %+v", r)
			}
		}
	}
	history, err := json.Marshal(core.Messages(s))
	encoded, _ := json.Marshal(diagnostic)
	if err != nil || diagnostic == "" || !strings.Contains(string(history), string(encoded)) || strings.Contains(string(history), privateReceipt) || strings.Contains(string(history), "image/png") {
		t.Fatalf("model history: %s, %v", history, err)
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
