package wire

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire/protocol"
)

// closeSignalCap is the hang guard for the waits on this file's seams.
//
// The signal comes from the goroutine the test drives, so a healthy test
// is fast and the cap only catches a signal that never comes.
const closeSignalCap = 10 * time.Second

// holdingTransport keeps the run's request open until the close ends it.
//
// The session is running when the close starts, so the close itself
// settles the run and writes its run.settled event.
type holdingTransport struct{}

// Stream holds the request until the run's context ends.
func (t *holdingTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	<-ctx.Done()
	return nil, core.Rendered{}, ctx.Err()
}

// Fork is not part of what this test drives.
func (t *holdingTransport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	return nil, context.Canceled
}

// TestTheCloseAnswersAWaiterWhoseSettleEventWasNeverDelivered covers a
// close under a wire observer that delivered nothing: the waiter gets the
// run's outcome from the session's result, and the client's event log holds
// only what the observer delivered.
//
// The observer's delivery is the seam: it takes every event and records
// none, which is the state an observer abandoned at the close budget
// leaves behind. The close must release the waiter with the run's outcome
// without waiting on that observer, and it must not invent a settle event
// for the client to page through.
func TestTheCloseAnswersAWaiterWhoseSettleEventWasNeverDelivered(t *testing.T) {
	// The close reads the run's result, so it never spends the wait: a
	// close that spends the wait is the failure this test catches, so the
	// wait outlasts the test's own guard by far.
	srv := newServer(Options{Bounds: Bounds{SettleWait: time.Minute}})
	o := &observer{srv: srv}
	o.deliver = func(*session, protocol.Event) error { return nil }
	sess, err := core.New(core.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithObserver(o))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newSession(sess, nil)
	srv.register(entry)
	o.attach(entry)

	runID, err := sess.Prompt(context.Background(), "go")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- srv.closeSession(entry, sourceCancelClose) }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("closing the session: %v", err)
		}
	case <-time.After(closeSignalCap):
		t.Fatal("the close waited on the observer's settle record, want the outcome read from the run's own result")
	}

	settled, timedOut := entry.waitForSettle(runID, time.Second)
	if timedOut {
		t.Fatal("the waiter outlived the close without a settle record")
	}
	if settled.RunID != runID {
		t.Fatalf("the waiter got the outcome of run %q, want %q", settled.RunID, runID)
	}
	if settled.Reason != string(core.ReasonCancelled) {
		t.Fatalf("the run settled %q, want %q", settled.Reason, core.ReasonCancelled)
	}
	logged, _, _ := entry.eventsAfter(0, 1<<20)
	for _, evt := range logged {
		if evt.Type == string(core.EventRunSettled) {
			t.Fatalf("the entry's log holds a %s event the observer never delivered", evt.Type)
		}
	}
}

// blockingTool holds its call until the test releases it.
//
// The call ignores the run's context: it is work the finalization has to
// wait for, so a finalization that reached the seal stays there.
type blockingTool struct {
	// started is signalled when a call runs.
	started chan struct{}
	// release ends the hold.
	release chan struct{}
}

// Spec describes the tool.
func (t *blockingTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "hold",
		Description: "a tool that holds its call",
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Class:       core.ClassSideEffecting,
	}
}

// Prepare validates the call's arguments.
func (t *blockingTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	return heldCall{}, nil
}

// Call holds the call until the test releases it.
func (t *blockingTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	select {
	case t.started <- struct{}{}:
	default:
	}
	<-t.release
	return core.ToolResult{Text: "the tool ran"}, nil
}

// heldCall is a validated call of the blocking tool.
type heldCall struct{}

// Summary describes the call.
func (heldCall) Summary() string { return "the held call" }

// flushSink reports the first flush of the session's records.
//
// The close flushes after it stops the event bus, so the report is the
// point past which no run.settled event can reach the bus's log.
type flushSink struct {
	// flushed is closed on the first flush.
	flushed chan struct{}
	// once holds the first report.
	once sync.Once
}

// Append accepts every record.
func (s *flushSink) Append(ctx context.Context, rec core.Record) error { return nil }

// Flush reports the first flush.
func (s *flushSink) Flush(ctx context.Context) error {
	s.once.Do(func() { close(s.flushed) })
	return nil
}

// TestTheCloseAnswersTheWaiterOfARunStillFinalizing covers a run another
// goroutine is finalizing when the close arrives.
//
// The close's own Close finds the finalization under way and returns at
// once, and the bus then stops before that goroutine publishes its
// run.settled event. The event never reaches the bus's log, so the close
// cannot read the record from there: it waits for the run's result, which
// the finalization commits before it publishes the event, and the waiter
// reads that result once the session is closed. The waiter of the run gets
// the run's outcome rather than the session's refusal.
func TestTheCloseAnswersTheWaiterOfARunStillFinalizing(t *testing.T) {
	// The wait is the close's last resort, and the finalization here does
	// settle: a close that spends the wait is the failure this test
	// catches, so the wait outlasts the test's own guard by far.
	tool := &blockingTool{started: make(chan struct{}, 1), release: make(chan struct{})}
	sink := &flushSink{flushed: make(chan struct{})}
	srv := newServer(Options{Bounds: Bounds{SettleWait: time.Minute}})
	o := &observer{srv: srv}
	// The observer records nothing, so the close's log holds no settle
	// record either. The run.settling event is the seam: it is published
	// before the finalization waits for the run's work.
	settling := make(chan struct{})
	var once sync.Once
	o.deliver = func(_ *session, evt protocol.Event) error {
		if evt.Type == string(core.EventRunSettling) {
			once.Do(func() { close(settling) })
		}
		return nil
	}
	sess, err := core.New(core.Options{
		Transport: pootest.NewTransport(pootest.Turn{
			Calls: []pootest.Call{{Name: "hold", Arguments: json.RawMessage(`{}`)}},
		}),
		Tools:      map[string]core.Tool{"hold": tool},
		ToolOrder:  []string{"hold"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithObserver(o))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-tool.release:
		default:
			close(tool.release)
		}
	})
	entry := newSession(sess, nil)
	srv.register(entry)
	o.attach(entry)

	runID, err := sess.Prompt(context.Background(), "go")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	select {
	case <-tool.started:
	case <-time.After(closeSignalCap):
		t.Fatal("the run never called the tool")
	}
	// The run ends on a goroutine of its own, and its finalization then
	// waits at the seal for the call in flight.
	go sess.Cancel(sourceCancelClient)
	select {
	case <-settling:
	case <-time.After(closeSignalCap):
		t.Fatal("the run's finalization never started")
	}

	closed := make(chan error, 1)
	go func() { closed <- srv.closeSession(entry, sourceCancelClose) }()
	select {
	case <-sink.flushed:
	case <-time.After(closeSignalCap):
		t.Fatal("the close never reached its flush")
	}
	// The bus is stopped, so the finalization's own run.settled event can
	// no longer reach the log.
	close(tool.release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("closing the session: %v", err)
		}
	case <-time.After(closeSignalCap):
		t.Fatal("the close spent the whole SettleWait on a run whose result it could read")
	}

	settled, timedOut := entry.waitForSettle(runID, time.Second)
	if timedOut {
		t.Fatal("the waiter outlived the close without a settle record")
	}
	if settled.RunID != runID {
		t.Fatalf("the waiter got the outcome of run %q, want %q", settled.RunID, runID)
	}
	result, ok := sess.Result(runID)
	if !ok {
		t.Fatal("the run has no result, want the outcome the finalization committed")
	}
	if settled.Reason != string(result.Reason) {
		t.Fatalf("the waiter got %q, want the run's own reason %q", settled.Reason, result.Reason)
	}
	if settled.Detail.Source != result.Detail.Source {
		t.Fatalf("the waiter got the outcome of source %q, want the run's own %q", settled.Detail.Source, result.Detail.Source)
	}
}

// TestTheCloseReturnsWhenItsWaitEndsWithoutTheRun covers a run that does
// not settle within the close's wait: the wait is the bound on how long
// the close may take, so the close returns when that wait ends rather than
// when the run does.
//
// The run's finalization waits at the seal for a tool call that ignores
// the run's context, and the seal gives up on that work after one record
// budget, far longer than this test's wait. A WaitRun call also waits out a
// record budget past its context's end, so a close that waited for the
// call to return would hold the session for that budget as well as its own
// wait.
func TestTheCloseReturnsWhenItsWaitEndsWithoutTheRun(t *testing.T) {
	tool := &blockingTool{started: make(chan struct{}, 1), release: make(chan struct{})}
	sink := &flushSink{flushed: make(chan struct{})}
	srv := newServer(Options{Bounds: Bounds{SettleWait: 100 * time.Millisecond}})
	o := &observer{srv: srv}
	settling := make(chan struct{})
	var once sync.Once
	o.deliver = func(_ *session, evt protocol.Event) error {
		if evt.Type == string(core.EventRunSettling) {
			once.Do(func() { close(settling) })
		}
		return nil
	}
	sess, err := core.New(core.Options{
		Transport: pootest.NewTransport(pootest.Turn{
			Calls: []pootest.Call{{Name: "hold", Arguments: json.RawMessage(`{}`)}},
		}),
		Tools:      map[string]core.Tool{"hold": tool},
		ToolOrder:  []string{"hold"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithObserver(o))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-tool.release:
		default:
			close(tool.release)
		}
	})
	entry := newSession(sess, nil)
	srv.register(entry)
	o.attach(entry)

	runID, err := sess.Prompt(context.Background(), "go")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	select {
	case <-tool.started:
	case <-time.After(closeSignalCap):
		t.Fatal("the run never called the tool")
	}
	go sess.Cancel(sourceCancelClient)
	select {
	case <-settling:
	case <-time.After(closeSignalCap):
		t.Fatal("the run's finalization never started")
	}

	closed := make(chan error, 1)
	go func() { closed <- srv.closeSession(entry, sourceCancelClose) }()
	select {
	case <-sink.flushed:
	case <-time.After(closeSignalCap):
		t.Fatal("the close never reached its flush")
	}
	// The wait is 100ms, and the record budget the run's own waiter spends
	// after it is seconds long. The bound sits between the two, so a close
	// that waits for the run fails here rather than in the full suite.
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("closing the session: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the close waited for the run past its own wait")
	}

	settled, timedOut := entry.waitForSettle(runID, time.Second)
	if timedOut {
		t.Fatal("the waiter outlived the close without a settle record")
	}
	if settled.RunID != "" {
		t.Fatalf("the waiter got the outcome of run %q, want none for a run that never settled", settled.RunID)
	}
}

// TestTheWaiterReadsTheOutcomeOfARunThatSettledBeforeTheClose covers a run
// that settles just before the close, with its run.settled event still
// undelivered: the waiter gets the run's outcome, not session_closed.
//
// The observer's delivery is the seam: it records nothing, so the entry's
// log never holds the run's settle event, as an abandoned observer's
// backlog leaves it. The session settled the run itself, so it has no
// active run for the close to wait for; the outcome the waiter reads is
// the run's own result.
func TestTheWaiterReadsTheOutcomeOfARunThatSettledBeforeTheClose(t *testing.T) {
	srv := newServer(Options{})
	o := &observer{srv: srv}
	o.deliver = func(*session, protocol.Event) error { return nil }
	sess, err := core.New(core.Options{
		Transport:  pootest.NewTransport(pootest.Turn{Text: "done"}),
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithObserver(o))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newSession(sess, nil)
	srv.register(entry)
	o.attach(entry)

	runID, err := sess.Prompt(context.Background(), "go")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	result, err := sess.WaitRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if err := srv.closeSession(entry, sourceCancelClose); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	settled, timedOut := entry.waitForSettle(runID, time.Second)
	if timedOut {
		t.Fatal("the waiter outlived the close without a settle record")
	}
	if settled.RunID != runID {
		t.Fatalf("the waiter got the outcome of run %q, want the run's own %q", settled.RunID, runID)
	}
	if settled.Reason != string(result.Reason) {
		t.Fatalf("the waiter got %q, want the run's own reason %q", settled.Reason, result.Reason)
	}
	if settled.Detail.Source != result.Detail.Source {
		t.Fatalf("the waiter got the outcome of source %q, want the run's own %q", settled.Detail.Source, result.Detail.Source)
	}
}

// TestTheTwoSettleOutcomesAgree covers the two places a waiter's outcome
// comes from: the run.settled event the observer delivered, read by
// settledOf, and the session's committed result, read by settledOutcome
// once the session is closed. A wait must answer the same either way, so
// a field one of them carries and the other drops fails here.
func TestTheTwoSettleOutcomesAgree(t *testing.T) {
	cases := []struct {
		name      string
		transport core.ChatTransport
		cancel    bool
	}{
		{"an ended run", pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop", InputTokens: 12, OutputTokens: 3}), false},
		{"a cancelled run", &holdingTransport{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sess, err := core.New(core.Options{
				Transport:  c.transport,
				SessionID:  "s1",
				Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
				WorkingDir: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}
			defer sess.Close()
			runID, err := sess.Prompt(context.Background(), "go")
			if err != nil {
				t.Fatalf("starting the run: %v", err)
			}
			if c.cancel {
				sess.Cancel("cancel:client")
			}
			ctx, cancel := context.WithTimeout(context.Background(), closeSignalCap)
			defer cancel()
			result, err := sess.WaitRun(ctx, runID)
			if err != nil {
				t.Fatalf("waiting for the run: %v", err)
			}

			var fromEvent protocol.Settled
			found := false
			for _, ev := range sess.Events() {
				if ev.Name != core.EventRunSettled {
					continue
				}
				fromEvent, found = settledOf(protocol.Event{Type: string(ev.Name), Payload: ev.Payload})
			}
			if !found {
				t.Fatal("the session's log holds no run.settled event")
			}
			fromResult := settledOutcome(runID, result)
			if !reflect.DeepEqual(fromEvent, fromResult) {
				t.Errorf("the outcomes differ:\n from the event:  %+v\n from the result: %+v", fromEvent, fromResult)
			}
		})
	}
}
