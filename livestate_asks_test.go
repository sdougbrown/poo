package poo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/perm"
)

// gatedAsker blocks inside Ask until the test lets it answer, or until the
// ask's budget runs out.
type gatedAsker struct {
	// entered is closed once Ask is inside the asker, so the test acts at a
	// point where the ask's row has been published.
	entered chan struct{}
	// release lets Ask answer.
	release chan struct{}
	// budget is the asker's own budget; zero asks for the chain's.
	budget time.Duration
	once   sync.Once
}

func (*gatedAsker) Available() bool { return true }

func (a *gatedAsker) Budget() time.Duration {
	if a.budget > 0 {
		return a.budget
	}
	return time.Minute
}

func (a *gatedAsker) Ask(ctx context.Context, _ perm.Ask) (perm.Decision, error) {
	a.once.Do(func() { close(a.entered) })
	select {
	case <-a.release:
		return perm.DecisionAllow, nil
	case <-ctx.Done():
		return perm.DecisionDefer, ctx.Err()
	}
}

// askingSession builds a session whose one echo call is asked about.
//
// The tool is side-effecting and no rule matches it, so the policy's asker
// is asked before the call runs.
func askingSession(t *testing.T, asker perm.Asker, sink poo.RecordSink) *poo.Session {
	t.Helper()
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}, ChainTimeout: time.Minute})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &echoTool{result: "ran", class: poo.ClassSideEffecting}
	opts := testOptions(t, scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"touch"}`)}}},
		{text: "done"},
	}), tool, sink)
	return newTestSession(t, opts, poo.WithPolicy(policy))
}

// runOutcome is a run's settle result as it arrives from a goroutine.
type runOutcome struct {
	res poo.Result
	err error
}

// startRun prompts the session and waits for the run on a goroutine, so the
// test drives the ask while the run is in flight.
func startRun(t *testing.T, s *poo.Session) <-chan runOutcome {
	t.Helper()
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	out := make(chan runOutcome, 1)
	go func() {
		res, err := s.Wait(context.Background())
		out <- runOutcome{res: res, err: err}
	}()
	return out
}

// awaitRun waits for a started run and fails on its error.
func awaitRun(t *testing.T, out <-chan runOutcome) poo.Result {
	t.Helper()
	got := <-out
	if got.err != nil {
		t.Fatalf("waiting for the run: %v", got.err)
	}
	return got.res
}

// askingWriteSink holds the permission.asked record until the test releases
// it, so the seal can run before the ask is offered.
type askingWriteSink struct {
	*recordingSink
	// entered is closed when the ask record's write begins.
	entered chan struct{}
	// release lets that write finish.
	release chan struct{}
	once    sync.Once
}

func newAskingWriteSink() *askingWriteSink {
	return &askingWriteSink{
		recordingSink: &recordingSink{},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
}

func (s *askingWriteSink) Append(ctx context.Context, rec poo.Record) error {
	if rec.Meta().Record == "permission.asked" {
		held := false
		var failed error
		s.once.Do(func() {
			held = true
			close(s.entered)
			select {
			case <-s.release:
			case <-ctx.Done():
				failed = ctx.Err()
			}
		})
		if failed != nil {
			return failed
		}
		if held {
			return s.recordingSink.Append(ctx, rec)
		}
	}
	return s.recordingSink.Append(ctx, rec)
}

func (s *askingWriteSink) Flush(ctx context.Context) error {
	return s.recordingSink.Flush(ctx)
}

// TestAnAskIsShownWhenOfferedAndClearedWhenResolved covers the ask row: it
// appears when the session offers the ask, and leaves before the request's
// Done closes, whether the chain answers it, its deadline passes, or the seal
// ends it.
func TestAnAskIsShownWhenOfferedAndClearedWhenResolved(t *testing.T) {
	t.Run("answered by the chain", func(t *testing.T) {
		asker := &gatedAsker{entered: make(chan struct{}), release: make(chan struct{})}
		s := askingSession(t, asker, &recordingSink{})
		out := startRun(t, s)
		<-asker.entered

		shown := s.LiveState().Asks
		if len(shown) != 1 {
			t.Fatalf("the live state shows %d asks, want the one the chain is asking", len(shown))
		}
		for id, ask := range shown {
			if id == "" {
				t.Error("the ask row has no id")
			}
			if ask.Tool != "echo" {
				t.Errorf("the ask's tool is %q, want echo", ask.Tool)
			}
			if ask.Class != string(poo.ClassSideEffecting) {
				t.Errorf("the ask's class is %q, want %q", ask.Class, poo.ClassSideEffecting)
			}
			if ask.Summary == "" {
				t.Error("the ask row carries no summary")
			}
			if ask.Deadline == "" {
				t.Error("the ask row carries no deadline")
			}
		}

		close(asker.release)
		if res := awaitRun(t, out); res.Reason != poo.ReasonEndTurn {
			t.Fatalf("the run settled %q, want end_turn", res.Reason)
		}
		if got := s.LiveState().Asks; len(got) != 0 {
			t.Fatalf("the live state still shows %d asks after the answer", len(got))
		}
	})

	t.Run("timed out", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			asker := &gatedAsker{entered: make(chan struct{}), release: make(chan struct{}), budget: 20 * time.Millisecond}
			s := askingSession(t, asker, &recordingSink{})
			out := startRun(t, s)
			<-asker.entered
			if shown := s.LiveState().Asks; len(shown) != 1 {
				t.Fatalf("the live state shows %d asks while the chain waits, want 1", len(shown))
			}
			if res := awaitRun(t, out); res.Reason != poo.ReasonEndTurn {
				t.Fatalf("the run settled %q, want end_turn", res.Reason)
			}
			if got := s.LiveState().Asks; len(got) != 0 {
				t.Fatalf("the live state still shows %d asks after the deadline", len(got))
			}
		})
	})

	t.Run("sealed", func(t *testing.T) {
		asker := &gatedAsker{entered: make(chan struct{}), release: make(chan struct{})}
		s := askingSession(t, asker, &recordingSink{})
		poo.SetRecordWriteBudget(s, 10*time.Millisecond)
		out := startRun(t, s)
		<-asker.entered
		if shown := s.LiveState().Asks; len(shown) != 1 {
			t.Fatalf("the live state shows %d asks while the ask is pending, want 1", len(shown))
		}
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		if err := <-closed; err != nil {
			t.Fatalf("closing the session: %v", err)
		}
		if got := s.LiveState().Asks; len(got) != 0 {
			t.Fatalf("the live state still shows %d asks after the seal", len(got))
		}
		awaitRun(t, out)
	})

	t.Run("seal racing the ask write", func(t *testing.T) {
		sink := newAskingWriteSink()
		asker := &gatedAsker{entered: make(chan struct{}), release: make(chan struct{})}
		s := askingSession(t, asker, sink)
		poo.SetRecordWriteBudget(s, 10*time.Millisecond)
		sealed := make(chan struct{})
		var once sync.Once
		restore := s.SetSealRaceHooks(&poo.SealRaceHooks{AfterSeal: func() {
			once.Do(func() { close(sealed) })
		}})
		defer restore()

		out := startRun(t, s)
		<-sink.entered
		// The ask is registered but not offered: its record write is held.
		if shown := s.LiveState().Asks; len(shown) != 0 {
			t.Fatalf("the live state shows %d asks before the ask was offered", len(shown))
		}

		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		<-sealed
		// The seal has ended the ask. Whether the offer ran before the write
		// gave up, and the seal then retired the row, or the offer skipped
		// because the request was already terminal, no row is left behind.
		close(sink.release)
		if err := <-closed; err != nil {
			t.Fatalf("closing the session: %v", err)
		}
		awaitRun(t, out)
		if got := s.LiveState().Asks; len(got) != 0 {
			t.Fatalf("the live state still shows %d asks after the seal raced the ask's write", len(got))
		}
		asked := false
		for _, ev := range s.Events() {
			if ev.Name == poo.EventPermissionAsked {
				asked = true
				break
			}
		}
		if !asked {
			t.Fatal("the hold write finished without emitting permission.asked, so the offer never ran")
		}
	})
}

// TestAnEligibleCallThatNeverGoesLiveRetires covers the call rows: a call
// appears at its tool.call admission, its live flag follows the installed
// handle, and every row leaves when the call's result or the seal takes it.
func TestAnEligibleCallThatNeverGoesLiveRetires(t *testing.T) {
	t.Run("denied before it runs", func(t *testing.T) {
		hook := &gatedBeforeTool{entered: make(chan struct{}), release: make(chan struct{})}
		tool := &backgroundEcho{echoTool: &echoTool{result: "ran"}}
		opts := testOptions(t, scripted([]fakeResponse{
			{calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"touch"}`)}}},
			{text: "done"},
		}), tool.echoTool, nil)
		opts.Tools = map[string]poo.Tool{"echo": tool}
		s := newTestSession(t, opts, poo.WithBeforeTool(hook))

		out := startRun(t, s)
		<-hook.entered
		row, ok := s.LiveState().Calls["r1"]
		if !ok {
			t.Fatal("the live state holds no row for the call the policy is deciding on")
		}
		if row.Tool != "echo" || !row.Eligible || row.Live {
			t.Fatalf("the call row is %+v, want echo, eligible, not live", row)
		}
		close(hook.release)
		if res := awaitRun(t, out); res.Reason != poo.ReasonEndTurn {
			t.Fatalf("the run settled %q, want end_turn", res.Reason)
		}
		if got := s.LiveState().Calls; len(got) != 0 {
			t.Fatalf("the live state still holds %d call rows after the result", len(got))
		}
	})

	t.Run("live handle installed", func(t *testing.T) {
		asked := make(chan struct{})
		release := make(chan struct{})
		tool := &backgroundEcho{echoTool: &echoTool{result: "ran", call: func(context.Context) (poo.ToolResult, error) {
			close(asked)
			<-release
			return poo.ToolResult{Text: "ran"}, nil
		}}}
		opts := testOptions(t, scripted([]fakeResponse{
			{calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"touch"}`)}}},
			{text: "done"},
		}), tool.echoTool, nil)
		opts.Tools = map[string]poo.Tool{"echo": tool}
		s := newTestSession(t, opts)

		out := startRun(t, s)
		<-asked
		row, ok := s.LiveState().Calls["r1"]
		if !ok {
			t.Fatal("the live state holds no row for the running call")
		}
		if !row.Eligible || !row.Live {
			t.Fatalf("the call row is %+v, want eligible and live", row)
		}
		close(release)
		if res := awaitRun(t, out); res.Reason != poo.ReasonEndTurn {
			t.Fatalf("the run settled %q, want end_turn", res.Reason)
		}
		if got := s.LiveState().Calls; len(got) != 0 {
			t.Fatalf("the live state still holds %d call rows after the result", len(got))
		}
	})

	t.Run("seal retires a call that never ran", func(t *testing.T) {
		hook := &gatedBeforeTool{entered: make(chan struct{}), release: make(chan struct{})}
		tool := &backgroundEcho{echoTool: &echoTool{result: "ran"}}
		opts := testOptions(t, scripted([]fakeResponse{
			{calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"touch"}`)}}},
		}), tool.echoTool, nil)
		opts.Tools = map[string]poo.Tool{"echo": tool}
		s := newTestSession(t, opts, poo.WithBeforeTool(hook))
		poo.SetRecordWriteBudget(s, 10*time.Millisecond)

		out := startRun(t, s)
		<-hook.entered
		if _, ok := s.LiveState().Calls["r1"]; !ok {
			t.Fatal("the live state holds no row for the admitted call")
		}
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		if err := <-closed; err != nil {
			t.Fatalf("closing the session: %v", err)
		}
		close(hook.release)
		awaitRun(t, out)
		if got := s.LiveState().Calls; len(got) != 0 {
			t.Fatalf("the live state still holds %d call rows after the seal", len(got))
		}
	})
}

// gatedBeforeTool holds a prepared call until the test lets it be denied.
//
// A hook that names a tool holds only that tool's calls, so a test can hold a
// nested call while the call that made it runs.
type gatedBeforeTool struct {
	entered chan struct{}
	release chan struct{}
	// only is the tool whose calls the hook holds, or empty for every call.
	only string
}

func (h *gatedBeforeTool) BeforeTool(ctx poo.HookContext, info poo.ToolCallInfo) (poo.ToolDecision, error) {
	if h.only != "" && info.Spec.Name != h.only {
		return poo.Allow(), nil
	}
	select {
	case <-h.entered:
	default:
		close(h.entered)
	}
	select {
	case <-h.release:
		return poo.Deny("not this one"), nil
	case <-ctx.Done():
		return poo.ToolDecision{}, ctx.Err()
	}
}

// backgroundEcho is an echo tool whose calls may move to a job while they run.
type backgroundEcho struct {
	*echoTool
}

func (*backgroundEcho) CanBackgroundRunningCall() bool { return true }

func (t *backgroundEcho) Spec() poo.ToolSpec {
	spec := t.echoTool.Spec()
	spec.Background = poo.BackgroundAllowed
	return spec
}

// TestTheAskAndCallRowsAreShownWhenTheirEventsArrive covers the order the
// rows' publication takes against their events: a client that pulls the live
// state when it sees permission.asked or tool.call already sees the row the
// event announces.
func TestTheAskAndCallRowsAreShownWhenTheirEventsArrive(t *testing.T) {
	asker := &gatedAsker{entered: make(chan struct{}), release: make(chan struct{})}
	s := askingSession(t, asker, &recordingSink{})

	// The seam runs in the goroutine that emits the event, so the read it makes
	// is the one a client's pull at that event returns.
	var mu sync.Mutex
	var failures []string
	restore := poo.SetLiveEventHook(s, func(ev poo.Event) {
		switch ev.Name {
		case poo.EventPermissionAsked:
			if shown := len(s.LiveState().Asks); shown != 1 {
				mu.Lock()
				failures = append(failures, fmt.Sprintf(
					"permission.asked arrived while the live state showed %d asks, want the one the event announces", shown))
				mu.Unlock()
			}
		case poo.EventToolCall:
			handle, _ := ev.Payload["handle"].(string)
			if _, shown := s.LiveState().Calls[handle]; !shown {
				mu.Lock()
				failures = append(failures, fmt.Sprintf(
					"tool.call arrived while the live state showed no row for the call %q it announces", handle))
				mu.Unlock()
			}
		}
	})
	defer restore()

	out := startRun(t, s)
	<-asker.entered
	close(asker.release)
	if res := awaitRun(t, out); res.Reason != poo.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, failure := range failures {
		t.Error(failure)
	}
}

// TestTheSealRetiresItsRowsBeforeTheAnswerEvents covers the seal's publication
// order: the call the seal ends leaves the live state in a revision of its
// own, before tool.result announces its end and before the run's own end is
// committed.
func TestTheSealRetiresItsRowsBeforeTheAnswerEvents(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCall := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCall)
	// The tool takes no cancellation, so the call is still in flight when the
	// finalization's wait runs out and the seal takes it.
	entered := make(chan struct{})
	tool := &echoTool{result: "ran", class: poo.ClassSideEffecting}
	tool.call = func(context.Context) (poo.ToolResult, error) {
		close(entered)
		<-release
		return poo.ToolResult{Text: "ran"}, nil
	}
	opts := testOptions(t, scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"touch"}`)}}},
	}), tool, &recordingSink{})
	s := newTestSession(t, opts)
	poo.SetRecordWriteBudget(s, 10*time.Millisecond)

	out := startRun(t, s)
	<-entered
	if _, shown := s.LiveState().Calls["r1"]; !shown {
		t.Fatal("the live state holds no row for the call the tool is running")
	}

	shown := true
	removals := 0
	runAtRemoval := false
	restoreCommit := poo.SetLiveStateCommitHook(s, func(state *poo.LiveState) {
		_, callShown := state.Calls["r1"]
		if callShown {
			shown = true
			return
		}
		if shown {
			shown = false
			removals++
			runAtRemoval = state.Run != nil
		}
	})
	defer restoreCommit()

	var mu sync.Mutex
	var failures []string
	restoreEvents := poo.SetLiveEventHook(s, func(ev poo.Event) {
		if ev.Name != poo.EventToolResult {
			return
		}
		if handle, _ := ev.Payload["handle"].(string); handle != "r1" {
			return
		}
		if _, shown := s.LiveState().Calls["r1"]; shown {
			mu.Lock()
			failures = append(failures, "tool.result for the sealed call arrived while the live state still showed its row")
			mu.Unlock()
		}
	})
	defer restoreEvents()

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	if err := <-closed; err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	releaseCall()
	awaitRun(t, out)

	if removals != 1 {
		t.Fatalf("the seal's row left in %d revisions, want one", removals)
	}
	if !runAtRemoval {
		t.Error("the seal's row left with the run's end, want a revision of its own while the run still shows")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, failure := range failures {
		t.Error(failure)
	}
	if state := s.LiveState(); len(state.Calls) != 0 {
		t.Fatalf("the live state still shows %d call rows after the seal", len(state.Calls))
	}
}

// nestedJobTool is a job tool whose call makes one nested call.
type nestedJobTool struct{}

func (*nestedJobTool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:        "job",
		Description: "call one tool",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"additionalProperties":false}`),
		Class:       poo.ClassReadOnly,
		Background:  poo.BackgroundAllowed,
	}
}

func (*nestedJobTool) Prepare(json.RawMessage, poo.PrepareEnv) (poo.Prepared, error) {
	return nestedJobPrepared{}, nil
}

func (*nestedJobTool) Call(ctx context.Context, _ poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	results, err := env.Nested.Call(ctx, []poo.NestedCall{
		{Tool: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
	})
	if err != nil {
		return poo.ToolResult{Text: err.Error(), IsError: true}, nil
	}
	return poo.ToolResult{Text: results[0].Text, IsError: results[0].IsError}, nil
}

// nestedJobPrepared is a prepared nested job call.
type nestedJobPrepared struct{}

// Summary describes the call.
func (nestedJobPrepared) Summary() string { return "call one tool" }

// TestACancelledJobsNestedCallLeavesNoRow covers a job's nested call that ends
// without a result: a before-tool hook holds the call, the job is cancelled,
// and the hook's interrupted decision ends the call. Nothing seals a job's
// owner, so the call must retire its own row when it ends, or the row stays in
// the live state for the rest of the session.
func TestACancelledJobsNestedCallLeavesNoRow(t *testing.T) {
	hook := &gatedBeforeTool{entered: make(chan struct{}), release: make(chan struct{}), only: "echo"}
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{"job": &nestedJobTool{}, "echo": &echoTool{result: "ran"}},
		ToolOrder:  []string{"job", "echo"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, poo.WithBeforeTool(hook))

	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-hook.entered
	// The hook holds the nested call. The job's own call may still show its row
	// until its receipt is recorded, so the held row is the one its handle does
	// not name.
	jobID := ""
	jobHandle := ""
	for _, job := range s.Jobs() {
		if job.Tool == "job" {
			jobID, jobHandle = job.JobID, job.Handle
		}
	}
	if jobID == "" {
		t.Fatalf("the session lists no job that runs the job tool: %+v", s.Jobs())
	}
	held := ""
	for handle := range s.LiveState().Calls {
		if handle != jobHandle {
			held = handle
		}
	}
	if held == "" {
		t.Fatal("the live state holds no row for the nested call the hook holds")
	}

	if err := s.CancelJob(jobID); err != nil {
		t.Fatalf("stopping the job %q: %v", jobID, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
		t.Fatalf("waiting for the job to end: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	if row, ok := s.LiveState().Calls[held]; ok {
		t.Fatalf("the live state still shows the call %+v after the cancelled job ended", row)
	}
}
