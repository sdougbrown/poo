package core_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// settledSink signals every settle record it is given.
type settledSink struct {
	settled chan *core.RunSettledRecord
}

func (s settledSink) Append(_ context.Context, rec core.Record) error {
	if r, ok := rec.(*core.RunSettledRecord); ok {
		s.settled <- r
	}
	return nil
}

func (s settledSink) Flush(context.Context) error { return nil }

func (s settledSink) next(t *testing.T) *core.RunSettledRecord {
	t.Helper()
	select {
	case r := <-s.settled:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no run settled")
		return nil
	}
}

func limited(kind core.ProviderKind, resetsIn time.Duration) pootest.Turn {
	return pootest.Turn{Err: &core.ProviderError{Kind: kind, Status: 429, Message: "limit", ResetsAt: time.Now().Add(resetsIn)}}
}

func limitSession(t *testing.T, enabled bool, turns ...pootest.Turn) (*core.Session, *pootest.Transport, settledSink) {
	t.Helper()
	tr := pootest.NewTransport(turns...)
	sink := settledSink{settled: make(chan *core.RunSettledRecord, 16)}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.LimitResume = enabled
	s := newTestSession(t, opts)
	core.ResumeAtTheReset(s)
	return s, tr, sink
}

func promptRun(t *testing.T, s *core.Session) string {
	t.Helper()
	runID, err := s.Prompt(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	return runID
}

func TestASessionContinuesOnceTheLimitResets(t *testing.T) {
	s, tr, sink := limitSession(t, true, limited(core.ProviderKindUsageLimit, 0), pootest.Turn{Text: "done", Finish: "stop"})

	promptRun(t, s)
	if got := sink.next(t).Reason; got != core.ReasonProviderLimit {
		t.Fatalf("first run settled %q", got)
	}
	if got := sink.next(t).Reason; got != core.ReasonEndTurn {
		t.Fatalf("the continued run settled %q", got)
	}
	messages := tr.Requests()[1].Messages
	last := messages[len(messages)-1]
	if last.Origin != core.OriginNotice || last.Role != core.RoleUser {
		t.Errorf("the continuation is a %s message from %q, want the session's own notice", last.Role, last.Origin)
	}
	if wait := s.LiveState().LimitWait; wait != nil {
		t.Errorf("the session still says it is waiting: %+v", wait)
	}
}

func TestASessionStopsContinuingAfterThreeTries(t *testing.T) {
	blocked := limited(core.ProviderKindUsageLimit, 0)
	s, tr, sink := limitSession(t, true, blocked, blocked, blocked, blocked)

	promptRun(t, s)
	for range 4 {
		sink.next(t)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if wait := s.LiveState().LimitWait; wait != nil || len(tr.Requests()) != 4 {
		t.Errorf("after four limits in a row: %d requests, waiting %+v", len(tr.Requests()), wait)
	}
}

// waitingSession is a session that waits an hour for its limit to reset.
func waitingSession(t *testing.T) (*core.Session, string) {
	t.Helper()
	s, _, _ := limitSession(t, true, limited(core.ProviderKindUsageLimit, time.Hour))
	runID := promptRun(t, s)
	if _, err := s.WaitRun(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
	if wait := s.LiveState().LimitWait; wait == nil || wait.RunID != runID || wait.Until == "" {
		t.Fatalf("waiting = %+v, want a wait for run %s", wait, runID)
	}
	return s, runID
}

func TestCancellingCallsOffTheWait(t *testing.T) {
	for name, cancel := range map[string]func(*core.Session, string){
		"by the limited run": func(s *core.Session, runID string) { s.CancelRun(runID, "") },
		"the session":        func(s *core.Session, _ string) { s.Cancel("") },
	} {
		t.Run(name, func(t *testing.T) {
			s, runID := waitingSession(t)
			cancel(s, runID)
			if wait := s.LiveState().LimitWait; wait != nil {
				t.Errorf("still waiting: %+v", wait)
			}
		})
	}
}

// A cancel can land while the settle is still being written, and after the
// wait has reserved its run but before installing it.
func TestACancelAtEitherEndOfTheWaitIsNotLost(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hooks func(cancel func()) *core.JobRaceHooks
		sink  func(cancel func()) func(core.Record)
	}{
		{name: "while the settle is written", sink: func(cancel func()) func(core.Record) {
			return func(rec core.Record) {
				if _, ok := rec.(*core.RunSettledRecord); ok {
					cancel()
				}
			}
		}},
		{name: "after the run is reserved", hooks: func(cancel func()) *core.JobRaceHooks {
			starts := 0
			return &core.JobRaceHooks{BeforeRunStart: func() {
				if starts++; starts == 2 {
					cancel()
				}
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := pootest.NewTransport(limited(core.ProviderKindUsageLimit, 0), pootest.Turn{Text: "done", Finish: "stop"})
			var s *core.Session
			cancelled := make(chan struct{})
			cancel := func() {
				s.Cancel("")
				close(cancelled)
			}
			sink := hookSink{}
			if tc.sink != nil {
				sink.on = tc.sink(cancel)
			}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.LimitResume = true
			s = newTestSession(t, opts)
			core.ResumeAtTheReset(s)
			if tc.hooks != nil {
				t.Cleanup(s.SetJobRaceHooks(tc.hooks(cancel)))
			}

			promptRun(t, s)
			select {
			case <-cancelled:
			case <-time.After(10 * time.Second):
				t.Fatal("the cancel never ran")
			}
			if _, err := s.Wait(context.Background()); err != nil {
				t.Fatal(err)
			}
			if wait := s.LiveState().LimitWait; wait != nil || len(tr.Requests()) != 1 {
				t.Errorf("after the cancel: %d requests, waiting %+v", len(tr.Requests()), wait)
			}
		})
	}
}

// A provider can refuse so fast that the reset is due while the prompt that
// hit it still holds the session.
func TestAResetDueUnderAReservationContinuesAfterIt(t *testing.T) {
	s, _, sink := limitSession(t, true, limited(core.ProviderKindUsageLimit, 0), pootest.Turn{Text: "done", Finish: "stop"})
	busy := make(chan struct{})
	var once sync.Once
	t.Cleanup(s.SetJobRaceHooks(&core.JobRaceHooks{
		LimitWaitBusy: func() { once.Do(func() { close(busy) }) },
		BeforePromptRelease: func() {
			select {
			case <-busy:
			case <-time.After(10 * time.Second):
				t.Error("the wait never found the session reserved")
			}
		},
	}))

	promptRun(t, s)
	sink.next(t)
	if got := sink.next(t).Reason; got != core.ReasonEndTurn {
		t.Fatalf("the continued run settled %q", got)
	}
}

type hookSink struct{ on func(core.Record) }

func (s hookSink) Append(_ context.Context, rec core.Record) error {
	if s.on != nil {
		s.on(rec)
	}
	return nil
}

func (hookSink) Flush(context.Context) error { return nil }

func TestSomeLimitsAreLeftToTheUser(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		turn    pootest.Turn
	}{
		{"turned off", false, limited(core.ProviderKindUsageLimit, time.Hour)},
		{"an inactive plan", true, limited(core.ProviderKindPlanInactive, time.Hour)},
		{"a reset days away", true, limited(core.ProviderKindUsageLimit, 72*time.Hour)},
		{"no reset time", true, pootest.Turn{Err: &core.ProviderError{Kind: core.ProviderKindUsageLimit, Status: 429, Message: "limit"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := limitSession(t, tc.enabled, tc.turn)
			if res := runSession(t, s, "work"); res.Reason != core.ReasonProviderLimit || s.LiveState().LimitWait != nil {
				t.Errorf("run = %q waiting %+v, want a provider limit with no plan to continue", res.Reason, s.LiveState().LimitWait)
			}
		})
	}
}
