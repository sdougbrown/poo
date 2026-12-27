package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// heldAskSink holds the permission.asked record until the test releases it.
type heldAskSink struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *heldAskSink) Append(ctx context.Context, rec Record) error {
	if rec.Meta().Record != "permission.asked" {
		return nil
	}
	var failed error
	s.once.Do(func() {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			failed = ctx.Err()
		}
	})
	return failed
}

func (*heldAskSink) Flush(context.Context) error { return nil }

// askTestSession builds the session the ask ordering tests drive: one run that
// has sealed nothing yet.
func askTestSession(sink RecordSink) (*Session, *runState) {
	ctx, cancel := context.WithCancelCause(context.Background())
	run := &runState{
		callOwner: callOwner{id: "run", ctx: ctx, pendingCalls: map[string]*issuedCall{}, workDone: make(chan struct{}, 1)},
		cancel:    cancel,
	}
	s := &Session{
		opts:              Options{Sink: sink, Model: ModelInfo{ContextLimit: 32768}},
		run:               run,
		events:            newEventBus(nil),
		resultMeta:        map[string]resultMeta{},
		recordWriteBudget: time.Second,
	}
	return s, run
}

func TestInspectionOmitsUnregisteredToolNames(t *testing.T) {
	s, run := askTestSession(nil)
	s.publishCall(&run.callOwner, "handle", "model-supplied-secret", false)
	if got := s.Inspect(); len(got.Tools) != 0 {
		t.Fatalf("unknown call reached inspection: %+v", got.Tools)
	}
}

// askRow returns the live state's row for the ask, and whether it is shown.
func askRow(s *Session, id string) (LiveAsk, bool) {
	row, ok := s.LiveState().Asks[id]
	return row, ok
}

// TestAnAskSealedBeforeItIsOfferedIsNeverShown covers the order a seal and an
// offer take: the seal can end a registered ask before its record write lets
// the offer run, and the ask then never appears in the live state.
func TestAnAskSealedBeforeItIsOfferedIsNeverShown(t *testing.T) {
	sink := &heldAskSink{entered: make(chan struct{}), release: make(chan struct{})}
	s, run := askTestSession(sink)
	t.Cleanup(s.events.stop)

	registered := make(chan *PermissionRequest, 1)
	go func() {
		registered <- s.beginPermission(&run.callOwner, PermissionAsk{
			AskID:   "a1",
			Tool:    "bash",
			Summary: "rm -rf build",
			Class:   ClassSideEffecting,
			Reason:  AskReasonPolicy,
		}, PermissionRequestOptions{Context: run.ctx, Deadline: time.Now().Add(time.Hour), Fallback: "deny"})
	}()
	<-sink.entered
	// The ask is registered and its record write is held, so the offer has not
	// run yet: the seal ends the request first.
	s.mu.Lock()
	s.sealLocked(run, false)
	s.mu.Unlock()
	close(sink.release)
	p := <-registered

	if row, ok := askRow(s, "a1"); ok {
		t.Fatalf("the live state shows the ask %+v for a request sealed before its offer", row)
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("the sealed request did not resolve")
	}
}

// TestACallAdmittedAfterTheSealLeavesNoRow covers the call row's admission
// against the seal: a dispatch that reaches its publication after the run was
// sealed must not resurrect a row the seal already retired.
func TestACallAdmittedAfterTheSealLeavesNoRow(t *testing.T) {
	s, run := askTestSession(nil)
	t.Cleanup(s.events.stop)

	s.mu.Lock()
	s.sealLocked(run, false)
	s.mu.Unlock()
	s.publishCall(&run.callOwner, "r1", "bash", true)
	if row, ok := s.LiveState().Calls["r1"]; ok {
		t.Fatalf("the live state shows the call %+v admitted after the seal", row)
	}
}

// TestAnAnswerRetiresTheAskBeforeItsDoneCloses covers the order the answer and
// its retirement take: the row leaves the live state before the request's Done
// closes, so a caller that observes Done never pulls a state that shows the ask.
func TestAnAnswerRetiresTheAskBeforeItsDoneCloses(t *testing.T) {
	s, run := askTestSession(nil)
	t.Cleanup(s.events.stop)

	p := s.beginPermission(&run.callOwner, PermissionAsk{
		AskID:   "a1",
		Tool:    "bash",
		Summary: "rm -rf build",
		Class:   ClassSideEffecting,
		Reason:  AskReasonPolicy,
	}, PermissionRequestOptions{Context: run.ctx, Deadline: time.Now().Add(time.Hour), Fallback: "deny"})
	if _, ok := askRow(s, "a1"); !ok {
		t.Fatal("the offer did not publish the ask's row")
	}
	deadline := time.Now().Add(time.Hour)
	token := p.Send(PermissionTransition{Kind: PermissionAttempt, Deadline: deadline})

	retired := false
	restore := SetLiveStateCommitHook(s, func(state *LiveState) {
		if _, ok := state.Asks["a1"]; ok {
			return
		}
		retired = true
		select {
		case <-p.Done():
			t.Error("the request's Done closed before the ask's row left the live state")
		default:
		}
	})
	defer restore()

	p.Send(PermissionTransition{
		Kind:     PermissionExplicitAnswer,
		Attempt:  token,
		Deadline: deadline,
		Answer:   PermissionAnswer{Decision: "allow", AnsweredBy: "client"},
	})
	if !retired {
		t.Fatal("the answer published no retirement")
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("the request did not resolve")
	}
	if row, ok := askRow(s, "a1"); ok {
		t.Fatalf("the live state still shows the ask %+v after Done", row)
	}
}

// failingCallSink refuses every tool.call record and accepts the rest.
type failingCallSink struct{}

func (failingCallSink) Append(_ context.Context, rec Record) error {
	if rec.Meta().Record != "tool.call" {
		return nil
	}
	return errors.New("the store refused the record")
}

func (failingCallSink) Flush(context.Context) error { return nil }

// failingStartSink refuses every tool.started record and accepts the rest.
type failingStartSink struct{}

func (failingStartSink) Append(_ context.Context, rec Record) error {
	if rec.Meta().Record != "tool.started" {
		return nil
	}
	return errors.New("the store refused the record")
}

func (failingStartSink) Flush(context.Context) error { return nil }

// touchTool is a side-effecting tool, so its call writes a tool.started record
// before its tool runs.
type touchTool struct{}

func (touchTool) Spec() ToolSpec {
	return ToolSpec{Name: "touch", Description: "change something", Class: ClassSideEffecting}
}

func (touchTool) Prepare(json.RawMessage, PrepareEnv) (Prepared, error) { return touchPrepared{}, nil }

func (touchTool) Call(context.Context, Prepared, ToolEnv) (ToolResult, error) {
	return ToolResult{Text: "ran"}, nil
}

// touchPrepared is a prepared touch call.
type touchPrepared struct{}

// Summary describes the call.
func (touchPrepared) Summary() string { return "the call" }

// TestAJobOwnedCallWhoseRecordFailsLeavesNoRow covers the row of a call a
// job's script makes: nothing seals a job's owner, so a call whose records the
// store refused retires its own row instead of leaving it behind.
func TestAJobOwnedCallWhoseRecordFailsLeavesNoRow(t *testing.T) {
	for _, test := range []struct {
		name  string
		sink  RecordSink
		tools map[string]Tool
		plan  callPlan
	}{
		{
			name: "the call record",
			sink: failingCallSink{},
			plan: callPlan{handle: "r1", call: ToolCall{CallID: "c1", Name: "no-such-tool"}, complete: true},
		},
		{
			name:  "the start record",
			sink:  failingStartSink{},
			tools: map[string]Tool{"touch": touchTool{}},
			plan: callPlan{
				handle:   "r1",
				call:     ToolCall{CallID: "c1", Name: "touch", Arguments: json.RawMessage(`{"text":"one"}`)},
				complete: true,
				prepared: touchPrepared{},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, _ := askTestSession(test.sink)
			t.Cleanup(s.events.stop)
			s.opts.Tools = test.tools
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			owner := &callOwner{
				id:           "run",
				ctx:          ctx,
				jobOwned:     true,
				pendingCalls: map[string]*issuedCall{},
				workDone:     make(chan struct{}, 1),
			}
			s.executeOne(owner, 0, test.plan)

			if row, ok := s.LiveState().Calls["r1"]; ok {
				t.Fatalf("the live state still shows the call %+v the store refused a record for", row)
			}
		})
	}
}

// TestASealRetiresItsAsksAndCallsInOneRevision covers the seal's retirement
// batch: two offered asks the seal ends and a call it issues leave the live
// state together, in one revision of their own, and their Done channels close
// only after it.
func TestASealRetiresItsAsksAndCallsInOneRevision(t *testing.T) {
	s, run := askTestSession(nil)
	t.Cleanup(s.events.stop)
	// The asks' own context is one the seal does not cancel, so only the seal
	// itself ends them.
	opts := PermissionRequestOptions{Context: context.Background(), Deadline: time.Now().Add(time.Hour), Fallback: "deny"}
	a1 := s.beginPermission(&run.callOwner, PermissionAsk{
		AskID: "a1", Tool: "bash", Summary: "rm -rf build", Class: ClassSideEffecting, Reason: AskReasonPolicy,
	}, opts)
	a2 := s.beginPermission(&run.callOwner, PermissionAsk{
		AskID: "a2", Tool: "bash", Summary: "rm -rf dist", Class: ClassSideEffecting, Reason: AskReasonPolicy,
	}, opts)
	if !s.issueCall(&run.callOwner, 0, callPlan{handle: "r1", call: ToolCall{CallID: "c1", Name: "bash"}}) {
		t.Fatal("the call was not issued")
	}
	s.publishCall(&run.callOwner, "r1", "bash", true)
	asks := []*PermissionRequest{a1, a2}

	state := s.LiveState()
	if len(state.Asks) != 2 || len(state.Calls) != 1 {
		t.Fatalf("the live state shows %d asks and %d calls before the seal, want 2 and 1",
			len(state.Asks), len(state.Calls))
	}
	for _, p := range asks {
		select {
		case <-p.Done():
			t.Fatalf("the ask %q resolved before the seal", p.ask.AskID)
		default:
		}
	}

	shown := 3
	removals := 0
	var resolvedAtCommit []string
	restore := SetLiveStateCommitHook(s, func(state *LiveState) {
		remaining := len(state.Asks) + len(state.Calls)
		if remaining == shown {
			return
		}
		removals++
		shown = remaining
		if remaining != 0 {
			t.Errorf("the seal's revision left %d asks and %d calls, want none",
				len(state.Asks), len(state.Calls))
		}
		for _, p := range asks {
			select {
			case <-p.Done():
				resolvedAtCommit = append(resolvedAtCommit, p.ask.AskID)
			default:
			}
		}
	})
	defer restore()

	s.mu.Lock()
	issued, _ := s.sealLocked(run, false)
	s.mu.Unlock()

	if len(issued) != 1 || issued[0].handle != "r1" {
		t.Fatalf("the seal took %d issued calls, want the admitted r1", len(issued))
	}
	if removals != 1 {
		t.Fatalf("the seal's retirement took %d revisions, want one", removals)
	}
	if len(resolvedAtCommit) != 0 {
		t.Fatalf("the asks %v resolved at the seal's commit, before it closed Done", resolvedAtCommit)
	}
	if state := s.LiveState(); len(state.Asks) != 0 || len(state.Calls) != 0 {
		t.Fatalf("the live state shows %d asks and %d calls after the seal, want none",
			len(state.Asks), len(state.Calls))
	}
	for _, p := range asks {
		select {
		case <-p.Done():
		default:
			t.Fatalf("the ask %q did not resolve after the seal's revision", p.ask.AskID)
		}
	}

	// The answers the seal ends the asks with are announced only after their
	// rows left: the settlement writes them from the requests the seal ended.
	var answeredWithRow bool
	restoreEvents := SetLiveEventHook(s, func(ev Event) {
		if ev.Name != EventPermissionAnswered {
			return
		}
		if len(s.LiveState().Asks) != 0 {
			answeredWithRow = true
		}
	})
	defer restoreEvents()
	s.settlePendingAsks(run)
	if answeredWithRow {
		t.Error("permission.answered arrived while the live state still showed the sealed asks")
	}
}
