package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/yield"
)

func withYield(opts core.Options, yopts ...yield.Option) core.Options {
	if opts.Tools == nil {
		opts.Tools = map[string]core.Tool{}
	}
	opts.Tools[yield.ToolName] = yield.New(yopts...)
	opts.ToolOrder = append(opts.ToolOrder, yield.ToolName)
	return opts
}

type renamedYieldTool struct{}

func (renamedYieldTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:   "pause",
		Class:  core.ClassReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (renamedYieldTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return renamedYieldPrepared{}, nil
}

func (renamedYieldTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{}, nil
}

type renamedYieldPrepared struct{}

func (renamedYieldPrepared) Summary() string             { return "pause" }
func (renamedYieldPrepared) YieldTimeout() time.Duration { return 0 }

func TestYieldWaitsForNewInput(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "pause", Name: yield.ToolName, Arguments: []byte(`{}`)}}},
		{text: "awake"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, withYield(testOptions(t, tr, &echoTool{}, sink), yield.WithTimeout()), core.WithFeeds(core.TimerFeed()))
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
		{{CallID: "bad", Name: yield.ToolName, Arguments: []byte(`{"timeout":"oops"}`)}},
		{{CallID: "one", Name: yield.ToolName, Arguments: []byte(`{}`)}, {CallID: "two", Name: yield.ToolName, Arguments: []byte(`{}`)}},
	} {
		tr := scripted([]fakeResponse{{calls: calls}, {text: "corrected"}})
		s := newTestSession(t, withYield(testOptions(t, tr, &echoTool{}, &recordingSink{}), yield.WithTimeout()), core.WithFeeds(core.TimerFeed()))
		runSession(t, s, "wait")
		if len(tr.Requests()) != 2 {
			t.Errorf("%v: expected another request to handle the error", calls)
		}
	}
}

func TestRenamedYieldBehaviorAndStandaloneRefusal(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "p1", Name: "pause", Arguments: []byte(`{}`)}}},
		{text: "awake"},
	})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Tools["pause"] = renamedYieldTool{}
	opts.ToolOrder = append(opts.ToolOrder, "pause")
	s := newTestSession(t, opts)
	if res := runSession(t, s, "wait"); res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 1 {
		t.Fatalf("renamed yield settled %s after %d requests", res.Reason, len(tr.Requests()))
	}

	tr2 := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "p1", Name: "pause", Arguments: []byte(`{}`)},
			{CallID: "e1", Name: "echo", Arguments: []byte(`{"text":"hi"}`)},
		}},
		{text: "corrected"},
	})
	opts2 := testOptions(t, tr2, &echoTool{}, &recordingSink{})
	opts2.Tools["pause"] = renamedYieldTool{}
	opts2.ToolOrder = append(opts2.ToolOrder, "pause")
	s2 := newTestSession(t, opts2)
	runSession(t, s2, "wait")
	if len(tr2.Requests()) != 2 {
		t.Fatalf("requests = %d, want 2 when renamed yield is paired with another tool", len(tr2.Requests()))
	}
}

func TestYieldRefusedAsNestedCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry string
		want  string
		tools map[string]core.Tool
	}{
		{
			name:  "yield by name",
			entry: `yield {}`,
			want:  `"yield" cannot run as a nested call`,
		},
		{
			name:  "renamed yield tool",
			entry: `pause {}`,
			want:  `"pause" cannot run as a nested call`,
			tools: map[string]core.Tool{"pause": renamedYieldTool{}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nest := &nestedTool{script: []string{tc.entry}}
			sink := &recordingSink{}
			s := nestedSession(t, nest, tc.tools, sink)
			runSession(t, s, "hello")
			_, err := nest.returned()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("nested error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
