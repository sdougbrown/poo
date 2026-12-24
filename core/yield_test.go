package core_test

import (
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestYieldWaitsForNewInput(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "pause", Name: "yield", Arguments: []byte(`{}`)}}},
		{text: "awake"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.TimerFeed()))
	if res := runSession(t, s, "wait"); res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 1 {
		t.Fatalf("yield settled %s after %d requests", res.Reason, len(tr.Requests()))
	}
	waitRecords(t, sink, "tool.result", 1)
	runSession(t, s, "continue")
	if len(tr.Requests()) != 2 {
		t.Fatal("expected exactly one request after the next prompt")
	}
}

func TestYieldDoesNotSwallowToolFeedback(t *testing.T) {
	for _, calls := range [][]core.ToolCall{
		{{CallID: "bad", Name: "yield", Arguments: []byte(`{"timeout":"oops"}`)}},
		{{CallID: "one", Name: "yield", Arguments: []byte(`{}`)}, {CallID: "two", Name: "yield", Arguments: []byte(`{}`)}},
	} {
		tr := scripted([]fakeResponse{{calls: calls}, {text: "corrected"}})
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}), core.WithFeeds(core.TimerFeed()))
		runSession(t, s, "wait")
		if len(tr.Requests()) != 2 {
			t.Errorf("%v: expected another request to handle the error", calls)
		}
	}
}
