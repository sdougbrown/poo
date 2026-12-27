package core_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

type unavailableEndpoint struct{}

func (unavailableEndpoint) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("busy"))}, nil
}

func TestInspectDuringRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := openai.New(openai.Options{Endpoint: "http://example.invalid", HTTPClient: &http.Client{Transport: unavailableEndpoint{}}})
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if _, err := s.Prompt(ctx, "go"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := s.Inspect(); got.Wait != "retry" || len(got.Requests) != 1 || got.Requests[0].Status != 503 {
			t.Fatalf("during backoff: %+v", got)
		}
	})
}

type inspectTool struct {
	*echoTool
	preparing, dispatch chan struct{}
}

func (t *inspectTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	close(t.preparing)
	<-t.dispatch
	return t.echoTool.Prepare(raw, env)
}

func TestInspectDispatchAndExecution(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	tool := &inspectTool{echoTool: &echoTool{call: func(ctx context.Context) (core.ToolResult, error) {
		close(started)
		select {
		case <-finish:
			return core.ToolResult{Text: "done"}, nil
		case <-ctx.Done():
			return core.ToolResult{}, ctx.Err()
		}
	}}, preparing: make(chan struct{}), dispatch: make(chan struct{})}
	opts := testOptions(t, scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "c", Name: "echo", Arguments: []byte(`{"text":"hello"}`)}}}, {text: "done"}}), tool.echoTool, nil)
	opts.Tools["echo"] = tool
	var s *core.Session
	var after core.Inspection
	opts.AfterTool = []core.AfterToolHook{afterToolFunc(func(core.HookContext, core.ToolCallInfo, core.ToolResult) (core.ResultDecision, error) {
		after = s.Inspect()
		return core.Keep(), nil
	})}
	s = newTestSession(t, opts)
	out := startRun(t, s)
	select {
	case <-tool.preparing:
	case <-time.After(10 * time.Second):
		t.Fatal("tool never reached preparation")
	}
	before := s.Inspect()
	close(tool.dispatch)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("tool never started")
	}
	during := s.Inspect()
	close(finish)
	awaitRun(t, out)
	if after.Wait != "tool_result" {
		t.Fatalf("after-tool hook still counted as execution: %+v", after)
	}
	if before.Wait != "dispatch" || len(before.Requests) != 1 || before.Requests[0].Outcome != "completed" || before.Requests[0].OutputKind != "tool_call" {
		t.Fatalf("before dispatch: %+v", before)
	}
	if during.Wait != "tool" || len(during.Tools) != 1 || during.Tools[0].Tool != "echo" || during.Tools[0].StartedAt.IsZero() {
		t.Fatalf("executing: %+v", during)
	}
	if end := s.Inspect(); end.State != core.StateSettled || len(end.Tools) != 0 {
		t.Fatalf("settled: %+v", end)
	}
}

func TestInspectRecentRuns(t *testing.T) {
	var turns []fakeResponse
	for range 10 {
		turns = append(turns, fakeResponse{text: "done"})
	}
	s := newTestSession(t, testOptions(t, scripted(turns), &echoTool{}, nil))
	var ids []string
	for range turns {
		id, err := s.Prompt(t.Context(), "go")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if _, err = s.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := s.Inspect()
	if len(got.Requests) != 4 || got.Requests[0].RunID != ids[6] || got.Requests[3].RunID != ids[9] || len(got.Transitions) != 32 || got.Transitions[31].Phase != "settled" {
		t.Fatalf("recent runs: %+v", got)
	}
}
