package core_test

import (
	"context"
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

func TestASessionContinuesOnceTheLimitResets(t *testing.T) {
	s, tr, sink := limitSession(t, true, limited(core.ProviderKindUsageLimit, 0), pootest.Turn{Text: "done", Finish: "stop"})

	first := runSession(t, s, "work")
	if first.Reason != core.ReasonProviderLimit || first.Detail.Provider.ResumeAt == "" {
		t.Fatalf("first run = %q %+v, want a provider limit that says when it continues", first.Reason, first.Detail.Provider)
	}
	sink.next(t)
	if got := sink.next(t).Reason; got != core.ReasonEndTurn {
		t.Fatalf("the continued run settled %q", got)
	}
	messages := tr.Requests()[1].Messages
	last := messages[len(messages)-1]
	if last.Origin != core.OriginNotice || last.Role != core.RoleUser {
		t.Errorf("the continuation is a %s message from %q, want the session's own notice", last.Role, last.Origin)
	}
}

func TestASessionStopsContinuingAfterThreeTries(t *testing.T) {
	blocked := limited(core.ProviderKindUsageLimit, 0)
	s, _, sink := limitSession(t, true, blocked, blocked, blocked, blocked)

	runSession(t, s, "work")
	var last *core.RunSettledRecord
	for range 4 {
		last = sink.next(t)
	}
	if last.Detail.Provider.ResumeAt != "" {
		t.Errorf("the fourth limit in a row still plans to continue at %s", last.Detail.Provider.ResumeAt)
	}
}

func TestNamingTheLimitedRunCallsOffTheWait(t *testing.T) {
	s, _, _ := limitSession(t, true, limited(core.ProviderKindUsageLimit, time.Hour))

	runID, err := s.Prompt(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.CancelRun(runID, "") {
		t.Error("there was no wait to call off")
	}
	if s.CancelRun(runID, "") {
		t.Error("the wait was still there after the cancel")
	}
}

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
			if res := runSession(t, s, "work"); res.Reason != core.ReasonProviderLimit || res.Detail.Provider.ResumeAt != "" {
				t.Errorf("run = %q %+v, want a provider limit with no plan to continue", res.Reason, res.Detail.Provider)
			}
		})
	}
}
