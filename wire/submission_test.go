package wire_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestSubmissionRetryAfterReconnect(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	var resolutions atomic.Int32
	factory.resolveAttachments = func(context.Context, string, []string) ([][]byte, error) {
		resolutions.Add(1)
		return [][]byte{pngHead, pngHead}, nil
	}
	accepted := make(chan wire.SubmissionAcceptance, 2)
	factory.onSubmissionAccepted = func(a wire.SubmissionAcceptance) { accepted <- a }
	hub := wire.NewHub()
	t.Cleanup(func() {
		_ = hub.Close()
		_ = hub.Wait(context.Background())
	})
	h := newHarnessOnHub(t, factory, wire.Bounds{}, hub)
	h.initialize()
	id := createSession(t, h)
	params := protocol.PromptParams{
		SessionID: id, SubmissionID: "send-1", Text: "hello",
		Attachments: []protocol.Attachment{{BlobID: "first"}, {BlobID: "second"}},
	}
	h.send(protocol.MethodRunPrompt, params)
	started := h.event("run.started")
	h.event("run.settled")
	h.closeInput()
	if started.Fields["submission_id"] != "send-1" {
		t.Fatalf("uncorrelated start: %+v", started)
	}
	other := newHubHarness(t, factory, hub)
	attach(t, other, id, 0)
	if replayed := other.event("run.started"); replayed.Fields["submission_id"] != "send-1" {
		t.Fatalf("uncorrelated replay: %+v", replayed)
	}
	raw, err := other.call(protocol.MethodRunPrompt, params)
	if err != nil {
		t.Fatal(err)
	}
	var result protocol.PromptResult
	if json.Unmarshal(raw, &result) != nil || result.RunID != started.Fields["run_id"] {
		t.Fatalf("retry: %s", raw)
	}
	got := awaitSignal(t, accepted, "prompt acceptance hook")
	if got.RunID == "" || got.RunID != result.RunID || got.InputID != "" || got.SessionID != id ||
		got.SubmissionID != params.SubmissionID || !slices.Equal(got.BlobIDs, []string{"first", "second"}) {
		t.Fatalf("prompt acceptance: %+v", got)
	}
	if len(accepted) != 0 || resolutions.Load() != 1 {
		t.Fatalf("duplicate work: %d extra hooks, %d resolutions", len(accepted), resolutions.Load())
	}
	if state := submissionStatus(t, other, id, "send-1"); state.Status != "accepted" || state.RunID != result.RunID {
		t.Fatalf("lookup: %+v", state)
	}
	message := protocol.MessageParams{SessionID: id, SubmissionID: params.SubmissionID, Text: params.Text, Attachments: params.Attachments}
	if _, err := other.call(protocol.MethodRunMessage, message); dataCode(err) != "submission_conflict" {
		t.Fatalf("want conflict, got %v", err)
	}
}

func submissionStatus(t *testing.T, h *harness, sessionID, id string) protocol.SubmissionResult {
	t.Helper()
	raw, rerr := h.call(protocol.MethodSessionSubmission, protocol.SubmissionParams{SessionID: sessionID, SubmissionID: id})
	if rerr != nil {
		t.Fatal(rerr)
	}
	var got protocol.SubmissionResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSubmissionMessageRetrySkipsResolutionAndAcceptanceHook(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"}, pootest.Turn{Text: "done", Finish: "stop"})
	})
	factory.unmatched = perm.ActionAsk
	lookup, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	factory.resolveAttachments = func(ctx context.Context, _ string, _ []string) ([][]byte, error) {
		if calls.Add(1) != 1 {
			return nil, fmt.Errorf("blobs already consumed")
		}
		close(lookup)
		select {
		case <-release:
			return [][]byte{pngHead, pngHead}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	accepted := make(chan wire.SubmissionAcceptance, 3)
	factory.onSubmissionAccepted = func(a wire.SubmissionAcceptance) { accepted <- a }
	h := newHarness(t, factory, wire.Bounds{})
	if !h.initialize().Capabilities.InputSubmissions {
		t.Fatal("missing input_submissions capability")
	}
	id := createSession(t, h)
	params := protocol.MessageParams{SessionID: id, Text: "look", SubmissionID: "picture", Attachments: []protocol.Attachment{{BlobID: "a"}, {BlobID: "b"}}}
	if _, err := h.call(protocol.MethodRunMessage, params); dataCode(err) != protocol.DataNotRunning {
		t.Fatalf("idle send: %v", err)
	}
	if got := submissionStatus(t, h, id, params.SubmissionID); got.Status != "unknown" {
		t.Fatalf("transient refusal was cached: %+v", got)
	}
	if _, err := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: id, Text: "call the tool"}); err != nil {
		t.Fatal(err)
	}
	ask := h.ask()
	first := h.callAsync(protocol.MethodRunMessage, params)
	awaitSignal(t, lookup, "attachment lookup")
	changed := params
	changed.Attachments = []protocol.Attachment{{BlobID: "b"}, {BlobID: "a"}}
	if _, err := h.call(protocol.MethodRunMessage, changed); dataCode(err) != protocol.DataSubmissionConflict {
		t.Fatalf("reordered attachments: %v", err)
	}
	params.Mode = "steer"
	retry := h.callAsync(protocol.MethodRunMessage, params)
	close(release)
	a, b := awaitSignal(t, first, "first reply"), awaitSignal(t, retry, "retry reply")
	var result protocol.MessageResult
	if a.Error != nil || b.Error != nil || string(a.Result) != string(b.Result) || json.Unmarshal(a.Result, &result) != nil || result.InputID == "" {
		t.Fatalf("retry results: %+v and %+v", a, b)
	}
	if got := awaitSignal(t, accepted, "acceptance hook"); got.SessionID != id || got.SubmissionID != params.SubmissionID || got.InputID != result.InputID || !slices.Equal(got.BlobIDs, []string{"a", "b"}) {
		t.Fatalf("hook: %+v", got)
	}
	if len(accepted) != 0 || calls.Load() != 1 {
		t.Fatalf("duplicate work: %d hooks waiting, %d resolutions", len(accepted), calls.Load())
	}
	h.answer(ask, "allow")
	for _, kind := range []string{"input.queued", "input.delivered"} {
		e := h.event(kind)
		if e.Fields["submission_id"] != params.SubmissionID || e.Fields["input_id"] != result.InputID {
			t.Fatalf("uncorrelated %s: %+v", kind, e)
		}
	}
	if got := submissionStatus(t, h, id, params.SubmissionID); got.Status != "accepted" || got.InputID != result.InputID {
		t.Fatalf("lookup: %+v", got)
	}
}

func TestSubmissionRefusalIsRetainedUntilWindowEvictsIt(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	id := createSession(t, h)
	params := protocol.MessageParams{SessionID: id, SubmissionID: "bad", Text: "hello", Mode: "invalid"}
	for range 2 {
		if _, err := h.call(protocol.MethodRunMessage, params); dataCode(err) != protocol.DataInvalidParams {
			t.Fatalf("refusal: %v", err)
		}
	}
	if got := submissionStatus(t, h, id, "bad"); got.Status != "refused" || got.ErrorCode != protocol.DataInvalidParams {
		t.Fatalf("refusal lookup: %+v", got)
	}
	params.Mode = "steer"
	if _, err := h.call(protocol.MethodRunMessage, params); dataCode(err) != protocol.DataSubmissionConflict {
		t.Fatalf("corrected mode reused the ID: %v", err)
	}
	for i := range 256 {
		newID := fmt.Sprintf("bad-%d", i)
		if _, err := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: id, SubmissionID: newID}); dataCode(err) != protocol.DataInvalidParams {
			t.Fatalf("refusal %d: %v", i, err)
		}
	}
	if got := submissionStatus(t, h, id, "bad"); got.Status != "unknown" {
		t.Fatalf("evicted lookup: %+v", got)
	}
	if got := submissionStatus(t, h, id, "bad-255"); got.Status != "refused" {
		t.Fatalf("recent outcome was also evicted: %+v", got)
	}
}
