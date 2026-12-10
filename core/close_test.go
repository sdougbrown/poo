package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/pootest"
)

// The close's write fence: every record write registers before it calls
// the sink, and the close waits for the registrations before it flushes.
//
// These tests make one record's sink call slow, and the sink ignores the
// write's context, which is what the real log does once its write has
// started. The write outlives the close's own bounds, so only the fence
// can keep it from landing after the close's flush.

// The two bounds these tests run at: the record-write budget, and how
// long a held write sleeps.
//
// The held write sleeps half again as long as the budget, so it is past
// the close's own bounds but still inside the fence's wait.
const (
	fenceWriteBudget = 120 * time.Millisecond
	fenceHold        = 180 * time.Millisecond
)

// fenceSlowSink records the order of the sink calls, and holds the first
// write of one record name past the close's bounds.
type fenceSlowSink struct {
	start time.Time
	hold  string
	delay time.Duration
	// slow is how long every other write sleeps. It keeps a close that
	// runs at a random point meeting writes that are in flight.
	slow time.Duration

	mu    sync.Mutex
	order []string
	// held is closed when the held write reaches the sink.
	held chan struct{}
	once sync.Once
}

// newFenceSlowSink builds a sink that holds the first write of a record.
func newFenceSlowSink(hold string, holdDelay time.Duration) *fenceSlowSink {
	return &fenceSlowSink{
		start: time.Now(),
		hold:  hold,
		delay: holdDelay,
		held:  make(chan struct{}),
	}
}

// Append records one record, holding the first held write.
func (s *fenceSlowSink) Append(ctx context.Context, rec core.Record) error {
	name := rec.Meta().Record
	s.mu.Lock()
	hold := name == s.hold
	s.mu.Unlock()
	if hold {
		s.once.Do(func() {
			close(s.held)
			// The real log's write is not cancellable once it started.
			time.Sleep(s.delay)
		})
	} else if s.slow > 0 {
		time.Sleep(s.slow)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, fmt.Sprintf("append:%s@%.2f", name, time.Since(s.start).Seconds()))
	return nil
}

// Flush records the flush.
func (s *fenceSlowSink) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, fmt.Sprintf("flush@%.2f", time.Since(s.start).Seconds()))
	return nil
}

// afterTheLastFlush returns the records that landed after the close's
// own flush.
func (s *fenceSlowSink) afterTheLastFlush() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := -1
	for i, entry := range s.order {
		if strings.HasPrefix(entry, "flush@") {
			last = i
		}
	}
	if last < 0 {
		return nil
	}
	return append([]string(nil), s.order[last+1:]...)
}

// count returns how many records carry a name.
func (s *fenceSlowSink) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, entry := range s.order {
		if strings.HasPrefix(entry, "append:"+name+"@") {
			n++
		}
	}
	return n
}

// flushes returns how many times the sink was flushed.
func (s *fenceSlowSink) flushes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, entry := range s.order {
		if strings.HasPrefix(entry, "flush@") {
			n++
		}
	}
	return n
}

// order returns the recorded order.
func (s *fenceSlowSink) orderCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.order...)
}

// waitForLanded waits until the held record's append was recorded.
func (s *fenceSlowSink) waitForLanded(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if s.count(s.hold) > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("the %s write never landed; order: %v", s.hold, s.orderCopy())
}

// fenceHoldOptions builds options whose idle results are held.
func fenceHoldOptions(t *testing.T, tr core.ChatTransport, tool core.Tool, sink core.RecordSink) core.Options {
	t.Helper()
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	return opts
}

// TestAJobEndedRecordDoesNotFollowTheClose covers a job that ends while
// the close runs: the close sees the job ended and writes nothing for it,
// so only the fence keeps the job's own job.ended from landing after the
// flush.
func TestAJobEndedRecordDoesNotFollowTheClose(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")
	sink := newFenceSlowSink("job.ended", fenceHold)
	sess := newTestSession(t, fenceHoldOptions(t, tr, tool, sink))
	core.SetRecordWriteBudget(sess, fenceWriteBudget)

	if _, err := sess.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool { return sess.State() == core.StateWaiting })

	// The job completes, and its job.ended write is in flight.
	go tool.ReleaseAll()
	select {
	case <-sink.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the job.ended write never reached the sink")
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("the close failed: %v", err)
	}
	sink.waitForLanded(t)
	if late := sink.afterTheLastFlush(); len(late) > 0 {
		t.Fatalf("the session wrote %v after the close's flush; order: %v", late, sink.orderCopy())
	}
	if got := sink.count("job.ended"); got != 1 {
		t.Fatalf("the log holds %d job.ended record(s), want 1; order: %v", got, sink.orderCopy())
	}
}

// TestAStalledWriteIsNamedAndTheCloseFinishes covers the fence's bound:
// a record write that outlives the close's wait is named in the close's
// error, and the close still stops the session and flushes.
func TestAStalledWriteIsNamedAndTheCloseFinishes(t *testing.T) {
	sink := newFenceSlowSink("input.queued", 4*fenceWriteBudget)
	sess, err := core.New(core.Options{
		Transport:    stalledTransport{},
		Sink:         sink,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir:   t.TempDir(),
		SystemPrompt: "the system prompt",
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	core.SetRecordWriteBudget(sess, fenceWriteBudget)

	if _, err := sess.Prompt(context.Background(), "hi"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitFor(t, "the run to request", func() bool { return sess.State() == core.StateRequesting })
	go sess.Send("a message", core.Steer)
	select {
	case <-sink.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the message's write never reached the sink")
	}

	err = sess.Close()
	if !errors.Is(err, core.ErrCloseStalled) {
		t.Fatalf("the close returned %v, want ErrCloseStalled", err)
	}
	if !strings.Contains(err.Error(), "input.queued") {
		t.Errorf("the close's error is %q, want it to name the input.queued write", err)
	}
	if got := sink.flushes(); got < 1 {
		t.Errorf("the sink was flushed %d time(s), want at least 1", got)
	}
	// The bound is the escape hatch: the close said which write held it
	// up and flushed without it, and the write lands after the flush.
	sink.waitForLanded(t)
	if late := sink.afterTheLastFlush(); len(late) == 0 {
		t.Errorf("the stalled write is expected after the close's flush; order: %v", sink.orderCopy())
	}
}

// TestAQueuedInputRecordDoesNotFollowTheClose covers a message whose
// acceptance the seal took while its record was being written: the close
// flushes, and the acceptance lands afterwards unless the fence holds it.
func TestAQueuedInputRecordDoesNotFollowTheClose(t *testing.T) {
	sink := newFenceSlowSink("input.queued", fenceHold)
	sess, err := core.New(core.Options{
		Transport:    stalledTransport{},
		Sink:         sink,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir:   t.TempDir(),
		SystemPrompt: "the system prompt",
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	core.SetRecordWriteBudget(sess, fenceWriteBudget)

	if _, err := sess.Prompt(context.Background(), "hi"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitFor(t, "the run to request", func() bool { return sess.State() == core.StateRequesting })

	sent := make(chan error, 1)
	go func() {
		_, err := sess.Send("a message", core.Steer)
		sent <- err
	}()
	select {
	case <-sink.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the message's write never reached the sink")
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("the close failed: %v", err)
	}
	sink.waitForLanded(t)
	if late := sink.afterTheLastFlush(); len(late) > 0 {
		t.Fatalf("the session wrote %v after the close's flush; order: %v", late, sink.orderCopy())
	}
	// The input's fate is recorded once: the seal reported it dropped,
	// and the message's own late report is refused by the fence.
	if got := sink.count("input.dropped"); got != 1 {
		t.Fatalf("the log holds %d input.dropped record(s), want 1; order: %v", got, sink.orderCopy())
	}
	if err := <-sent; err != nil {
		t.Fatalf("the send failed with %v", err)
	}
}

// TestAHeldRecordDoesNotFollowTheClose covers the idle path's held
// record: the wake holds the job's result and its input.held write is in
// flight while the close runs.
func TestAHeldRecordDoesNotFollowTheClose(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")
	sink := newFenceSlowSink("input.held", fenceHold)
	sess := newTestSession(t, fenceHoldOptions(t, tr, tool, sink))
	core.SetRecordWriteBudget(sess, fenceWriteBudget)

	if _, err := sess.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool { return sess.State() == core.StateWaiting })

	// The run goes away, so the job's result finds an idle session.
	sess.Cancel("the test")
	waitFor(t, "the session to go idle", func() bool {
		return sess.State() == core.StateSettled && !sess.Running()
	})

	// The job completes: the idle path holds the result, and its
	// input.held write is in flight while the close runs.
	go tool.ReleaseAll()
	select {
	case <-sink.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the held write never reached the sink")
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("the close failed: %v", err)
	}
	sink.waitForLanded(t)
	if late := sink.afterTheLastFlush(); len(late) > 0 {
		t.Fatalf("the session wrote %v after the close's flush; order: %v", late, sink.orderCopy())
	}
}

// fenceReadTool is a read-only tool whose call the policy asks about.
type fenceReadTool struct{}

// Spec describes the tool.
func (*fenceReadTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "read",
		Description: "reads a file",
		Schema:      json.RawMessage(`{"type": "object", "properties": {"path": {"type": "string"}}, "additionalProperties": false}`),
		Class:       core.ClassReadOnly,
	}
}

// Prepare accepts the call.
func (*fenceReadTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return fenceReadPrepared{}, nil
}

// Call answers at once.
func (*fenceReadTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "the file's text"}, nil
}

// fenceReadPrepared is the prepared read call.
type fenceReadPrepared struct{}

// Summary describes the call.
func (fenceReadPrepared) Summary() string { return "reads a file" }

// fenceAskPolicy publishes an ask for the read call and holds it until
// the run ends or the test releases it.
type fenceAskPolicy struct {
	release chan struct{}
	asked   chan struct{}
	once    sync.Once
}

// BeforeTool asks about the read call and allows the rest.
func (p *fenceAskPolicy) BeforeTool(ctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	if info.Spec.Name != "read" {
		return core.Allow(), nil
	}
	ask := core.PermissionAsk{
		AskID:   "ask-1",
		Tool:    info.Spec.Name,
		Summary: "reads a file",
		Class:   info.Spec.Class,
		Reason:  core.AskReasonPolicy,
	}
	ctx.Permissions.Asked(ask)
	p.once.Do(func() { close(p.asked) })
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	ctx.Permissions.Answered(core.PermissionAnswer{
		AskID:      ask.AskID,
		Decision:   "allow",
		AnsweredBy: "policy",
		Provenance: "answered",
	})
	return core.Allow(), nil
}

// TestNoRecordFollowsTheCloseOverRandomClosePoints is the property: a
// session with a run, a job finishing, a message in flight, an ask
// pending and a configure is closed at a random point, and no record
// appends after the close's flush, and each job has exactly one
// job.ended.
//
// A close that reports the fence's bound is the one case the property
// does not hold: the close names the write that held it up and carries
// on.
func TestNoRecordFollowsTheCloseOverRandomClosePoints(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	for i := 0; i < 30; i++ {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tool.SetResult("the job's output")
		sink := newFenceSlowSink("input.queued", 2*time.Millisecond)
		sink.slow = 2 * time.Millisecond
		policy := &fenceAskPolicy{release: make(chan struct{}), asked: make(chan struct{})}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("one", true), {
				CallID: "read-1", Name: "read", Arguments: json.RawMessage(`{"path":"x"}`),
			}}},
			{text: "the answer"},
		})
		opts := jobOptions(t, tr, tool, sink)
		opts.Tools["read"] = &fenceReadTool{}
		opts.ToolOrder = []string{"job", "read"}
		opts.Policy = policy
		sess := newTestSession(t, opts)
		core.SetRecordWriteBudget(sess, 10*time.Millisecond)

		if _, err := sess.Prompt(context.Background(), "start the work"); err != nil {
			t.Fatalf("iteration %d: starting the run: %v", i, err)
		}
		select {
		case <-tool.Started():
		case <-time.After(10 * time.Second):
			t.Fatalf("iteration %d: the job never started", i)
		}
		select {
		case <-policy.asked:
		case <-time.After(10 * time.Second):
			t.Fatalf("iteration %d: the ask was never published", i)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			tool.ReleaseAll()
		}()
		go func() {
			defer wg.Done()
			_, _ = sess.Send("a message", core.Steer)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = sess.SetModel(core.ModelInfo{ModelID: "other-model", ContextLimit: 32768})
		}()

		time.Sleep(time.Duration(rng.Intn(15)) * time.Millisecond)
		err := sess.Close()
		wg.Wait()

		if err != nil && !errors.Is(err, core.ErrCloseStalled) {
			t.Fatalf("iteration %d: the close failed: %v", i, err)
		}
		if err == nil {
			if late := sink.afterTheLastFlush(); len(late) > 0 {
				t.Fatalf("iteration %d: the session wrote %v after the close's flush; order: %v", i, late, sink.orderCopy())
			}
			if got := sink.count("job.ended"); got != 1 {
				t.Fatalf("iteration %d: the log holds %d job.ended record(s), want 1; order: %v", i, got, sink.orderCopy())
			}
		}
	}
}

// orderedSink records the order of the writes and the flush, so a
// test can see a record written after the close's flush.
type orderedSink struct {
	mu    sync.Mutex
	order []string
}

func (s *orderedSink) Append(ctx context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, "append:"+rec.Meta().Record)
	return nil
}

func (s *orderedSink) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, "flush")
	return nil
}

func (s *orderedSink) afterFlush() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := false
	var out []string
	for _, entry := range s.order {
		if entry == "flush" {
			seen = true
			continue
		}
		if seen {
			out = append(out, entry)
		}
	}
	return out
}

// stalledTransport waits until its context ends and answers
// nothing.
type stalledTransport struct{}

func (stalledTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	<-ctx.Done()
	return nil, core.Rendered{}, ctx.Err()
}

func (stalledTransport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// newFix1Session builds a session whose store records the order of the
// writes.
func newFix1Session(t *testing.T, sink core.RecordSink) *core.Session {
	t.Helper()
	sess, err := core.New(core.Options{
		Transport:    stalledTransport{},
		Sink:         sink,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	return sess
}

// TestACloseThatBeatsAPromptReservationWritesNothing covers the
// admission boundary: a prompt whose reservation the close found is
// refused before it installs a run, so nothing appends after the
// close's flush.
func TestACloseThatBeatsAPromptReservationWritesNothing(t *testing.T) {
	sink := &orderedSink{}
	sess := newFix1Session(t, sink)
	entered := make(chan struct{})
	release := make(chan struct{})
	restore := sess.SetJobRaceHooks(&core.JobRaceHooks{
		BeforeRunStart: func() {
			close(entered)
			<-release
		},
	})
	defer restore()

	prompted := make(chan error, 1)
	go func() {
		_, err := sess.Prompt(context.Background(), "hi")
		prompted <- err
	}()

	<-entered
	if err := sess.Close(); err != nil {
		t.Fatalf("the close failed: %v", err)
	}
	close(release)

	if err := <-prompted; !errors.Is(err, core.ErrSessionClosed) {
		t.Fatalf("the prompt failed with %v, want ErrSessionClosed", err)
	}
	if late := sink.afterFlush(); len(late) > 0 {
		t.Fatalf("the session wrote %v after the close's flush", late)
	}
}

// TestAConcurrentCloseAndPromptWriteNothingAfterTheFlush proves the
// close ordering's fence: a prompt that races the close either loses
// the race or is finalized by it, so nothing appends after the flush.
func TestAConcurrentCloseAndPromptWriteNothingAfterTheFlush(t *testing.T) {
	for i := 0; i < 200; i++ {
		sink := &orderedSink{}
		sess := newFix1Session(t, sink)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = sess.Prompt(context.Background(), "hi")
		}()
		go func() {
			defer wg.Done()
			_ = sess.Close()
		}()
		wg.Wait()
		if late := sink.afterFlush(); len(late) > 0 {
			t.Fatalf("iteration %d: the session wrote %v after the close's flush", i, late)
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("iteration %d: the second close failed: %v", i, err)
		}
	}
}

// TestCloseRacingAJobCompletionEndsItOnce covers the close with
// jobs: a close that races a job's completion leaves exactly one
// job.ended record per job.
func TestCloseRacingAJobCompletionEndsItOnce(t *testing.T) {
	for i := 0; i < 20; i++ {
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("one", true)}},
			{text: "the answer"},
		})
		sink := &recordingSink{}
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tool.SetResult("the job's output")
		sess, err := core.New(jobOptions(t, tr, tool, sink))
		if err != nil {
			t.Fatalf("iteration %d: building the session: %v", i, err)
		}
		if _, err := sess.Prompt(context.Background(), "start the job"); err != nil {
			t.Fatalf("iteration %d: starting the run: %v", i, err)
		}
		<-tool.Started()
		waitFor(t, "the run to wait", func() bool {
			return sess.State() == core.StateWaiting
		})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			tool.ReleaseAll()
		}()
		go func() {
			defer wg.Done()
			_ = sess.Close()
		}()
		wg.Wait()

		if got := sink.count("job.ended"); got != 1 {
			t.Fatalf("iteration %d: the log holds %d job.ended record(s), want 1; records: %v", i, got, sink.Names())
		}
	}
}

// sealSink holds a hook's first message write and lets the second
// one race the run's seal.
type sealSink struct {
	recordingSink
	first        chan struct{}
	releaseFirst chan struct{}
	settled      chan struct{}
	once         sync.Once
}

// Append holds the first hook message until the test releases it, and
// the second one until the run settles or its write is ended.
func (s *sealSink) Append(ctx context.Context, rec core.Record) error {
	if m, ok := rec.(*core.MessageRecord); ok && len(m.Content) > 0 {
		switch m.Content[0].Text {
		case "first hook message":
			close(s.first)
			select {
			case <-s.releaseFirst:
			case <-ctx.Done():
				return ctx.Err()
			}
		case "second hook message":
			select {
			case <-s.settled:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	err := s.recordingSink.Append(ctx, rec)
	if rec.Meta().Record == "run.settled" {
		s.once.Do(func() { close(s.settled) })
	}
	return err
}

// TestAClaimedHookWriteIsEndedAtTheSeal covers the seal: a hook
// write claimed before finalization is waited for, and the seal ends it,
// so it never lands after run.settled. The history mutation follows only
// a successful record write.
func TestAClaimedHookWriteIsEndedAtTheSeal(t *testing.T) {
	sink := &sealSink{first: make(chan struct{}), releaseFirst: make(chan struct{}), settled: make(chan struct{})}
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.BeforeRun = []core.BeforeRunHook{beforeRunFunc(func(core.HookContext, core.RunTrigger) (core.StartDecision, error) {
		return core.StartDecision{Append: []core.Message{
			core.NewTextMessage(core.RoleUser, "first hook message"),
			core.NewTextMessage(core.RoleUser, "second hook message"),
		}}, nil
	})}
	s := newTestSession(t, opts)
	core.SetRecordWriteBudget(s, 80*time.Millisecond)
	promptDone := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() { defer close(promptDone); _, _ = s.Prompt(context.Background(), "start") }()
	<-sink.first
	go func() { defer close(cancelDone); s.Cancel("cancel:review") }()
	waitFor(t, "settling", func() bool { return s.State() == core.StateSettling })
	close(sink.releaseFirst)
	<-promptDone
	<-cancelDone

	sealed := false
	for _, rec := range sink.allRecords() {
		if sealed {
			if m, ok := rec.(*core.MessageRecord); ok && len(m.Content) > 0 && m.Content[0].Text == "second hook message" {
				t.Error("a claimed hook record was appended after run.settled")
			}
		}
		if rec.Meta().Record == "run.settled" {
			sealed = true
		}
	}
}

// TestStartupWritesNothingAfterTheSeal covers the seal: a
// cancellation during the prompt render settles the run, and the
// startup writes nothing else for it.
//
// The session renders its prompt when it is built, so the run's render is
// the one of the prompt a hook edited: the build's render is the first
// call, and the run's is the second.
func TestStartupWritesNothingAfterTheSeal(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	sink := &recordingSink{}
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := testOptions(t, tr, &echoTool{}, sink)
	renders := 0
	opts.Prompt = []func(*prompt.Builder){func(b *prompt.Builder) {
		b.SetRender("base", func(prompt.Env) string {
			renders++
			if renders < 2 {
				return ""
			}
			close(entered)
			<-release
			return ""
		})
	}}
	opts.BeforeRun = []core.BeforeRunHook{beforeRunFunc(func(core.HookContext, core.RunTrigger) (core.StartDecision, error) {
		return core.StartDecision{SystemPrompt: func(s prompt.Sections) {
			s.Append("base", "the hook's edit")
		}}, nil
	})}
	s := newTestSession(t, opts)
	go func() {
		defer close(done)
		_, _ = s.Prompt(context.Background(), "late user prompt")
	}()
	<-entered
	s.Cancel("cancel:review")
	close(release)
	<-done

	settled := false
	for _, name := range sink.Names() {
		if settled {
			t.Errorf("record %s appended after run.settled; order=%v", name, sink.Names())
		}
		if name == "run.settled" {
			settled = true
		}
	}
	for _, m := range sink.messages() {
		if m.Role == core.RoleUser && len(m.Content) > 0 && m.Content[0].Text == "late user prompt" {
			t.Error("the late user prompt was recorded after the seal")
		}
	}
}

// TestCloseIsBoundedWithTwoStalledObservers covers the shutdown
// bound: the 2s deadline is one deadline for the whole wait, so a second
// stalled observer does not wait for another timeout.
func TestCloseIsBoundedWithTwoStalledObservers(t *testing.T) {
	first := &stallingObserver{name: "first", entered: make(chan struct{}), release: make(chan struct{})}
	second := &stallingObserver{name: "second", entered: make(chan struct{}), release: make(chan struct{})}
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Observers = []core.Observer{first, second}
	s := newTestSession(t, opts)
	runSession(t, s, "start")
	<-first.entered
	<-second.entered
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Close() }()
	select {
	case <-done:
	case <-time.After(2300 * time.Millisecond):
		t.Error("Close still blocked after 2.3s with two stalled observers")
	}
	close(first.release)
	close(second.release)
	<-done
}

// TestTheObserverDropDiagnosticIsRecordOnly covers the rule: the
// coalesced observer.dropped diagnostic is written to the record only. It
// is not an event, so a client never receives it; the observer it names
// is handed the events themselves from the bus's log.
func TestTheObserverDropDiagnosticIsRecordOnly(t *testing.T) {
	restoreBuffer := core.SetObserverBuffer(1)
	defer restoreBuffer()
	restoreInterval := core.SetObserverDropInterval(20 * time.Millisecond)
	defer restoreInterval()
	observer := &stallingObserver{name: "stalled", entered: make(chan struct{}), release: make(chan struct{})}
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Observers = []core.Observer{observer}
	s := newTestSession(t, opts)
	runSession(t, s, "start")
	<-observer.entered
	waitRecords(t, sink, "observer.dropped", 1)
	for _, ev := range s.Events() {
		if ev.Name == core.EventObserverDropped {
			t.Errorf("the overflow diagnostic was emitted as an event: %+v", ev)
		}
	}
	close(observer.release)
}
