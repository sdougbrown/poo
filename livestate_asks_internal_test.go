package poo

import (
	"context"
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
		recordWriteBudget: time.Second,
	}
	return s, run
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
