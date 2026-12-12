package wire_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestIdleMessageWithEmptyInlineDataStillReportsNotRunning(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	params := fmt.Sprintf(`{"session_id":%q,"text":"look","attachments":[{"data":""}]}`, createSession(t, h))
	_, rerr := h.callRaw(protocol.MethodRunMessage, params)
	if dataCode(rerr) != protocol.DataNotRunning {
		t.Fatalf("idle message: %v, want not_running", rerr)
	}
}

func TestAttachmentReferencesNeedAResolver(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})
	if h.initialize().Capabilities.AttachmentRefs {
		t.Fatal("advertised references without a resolver")
	}
	params := fmt.Sprintf(`{"session_id":%q,"text":"look","attachments":[{"blob_id":"private"}]}`, createSession(t, h))
	_, rerr := h.callRaw(protocol.MethodRunPrompt, params)
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataUnsupportedAttachment {
		t.Fatalf("prompt without a resolver: %v, want unsupported_attachment", rerr)
	}
}

// Each session has its own album. A missing photo fails the batch.
type albums map[string]map[string][]byte

func (a albums) resolve(_ context.Context, sessionID string, ids []string) ([][]byte, error) {
	photos := make([][]byte, len(ids))
	for i, id := range ids {
		photo, ok := a[sessionID][id]
		if !ok {
			return nil, fmt.Errorf("private album: no photo %q", id)
		}
		photos[i] = photo
	}
	return photos, nil
}

func TestPromptResolvesOneOrderedBatch(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	factory := visionFactory(t, func() core.ChatTransport { return tr })
	photos := albums{}
	var batches [][]string
	factory.resolveAttachments = func(ctx context.Context, sessionID string, ids []string) ([][]byte, error) {
		batches = append(batches, ids)
		return photos.resolve(ctx, sessionID, ids)
	}
	h := newHarness(t, factory, wire.Bounds{})
	if !h.initialize().Capabilities.AttachmentRefs {
		t.Fatal("the handshake omitted attachment references")
	}
	id := createSession(t, h)
	gif, jpeg := []byte("GIF89a..."), []byte("\xff\xd8\xff...")
	photos[id] = map[string][]byte{"private:first": gif, "private:last": jpeg}
	_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: id, Text: "compare",
		Attachments: []protocol.Attachment{
			{BlobID: "private:first"}, {Data: pngHead}, {MediaType: "image/jpeg", BlobID: "private:last"}, {BlobID: "private:first"},
		},
	})
	if rerr != nil {
		t.Fatal(rerr)
	}
	h.event("run.settled")
	if len(batches) != 1 || !slices.Equal(batches[0], []string{"private:first", "private:last", "private:first"}) {
		t.Fatalf("resolver batches: %v", batches)
	}
	checkProviderImages(t, tr, gif, pngHead, jpeg, gif)
	history, rerr := h.call(protocol.MethodSessionHistory, protocol.HistoryParams{SessionID: id})
	if rerr != nil {
		t.Fatal(rerr)
	}
	checkImageMetadata(t, history, "image/gif", gif)
}

func checkImageMetadata(t *testing.T, raw []byte, media string, data []byte) {
	t.Helper()
	if !bytes.Contains(raw, []byte(media)) || bytes.Contains(raw, []byte("private:")) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(data))) {
		t.Fatalf("expected only image metadata: %s", raw)
	}
}

func checkProviderImages(t *testing.T, tr *pootest.Transport, want ...[]byte) {
	t.Helper()
	var got [][]byte
	for _, req := range tr.Requests() {
		for _, msg := range req.Messages {
			for _, block := range msg.Content {
				if block.Kind == core.ContentImage {
					got = append(got, block.Data)
				}
			}
		}
	}
	if !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("provider saw %x, want %x", got, want)
	}
}

func TestMalformedAttachmentsNeverReachTheResolver(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	factory.resolveAttachments = func(context.Context, string, []string) ([][]byte, error) {
		t.Error("resolver called for a malformed batch")
		return nil, nil
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	id := createSession(t, h)
	for _, item := range []string{
		`{}`, `{"blob_id":"  "}`, `{"blob_id":"b","data":""}`, `{"blob_id":"","data":"R0lGODlh"}`,
		`{"blob_id":"b","data":"R0lGODlh"}`, `{"blob_id":"b","blob_id":"c"}`, `{"blob_id":null}`,
		`{"blob_id":"b","media_type":"application/pdf"}`, `{"data":"YQ=="}`,
	} {
		params := fmt.Sprintf(`{"session_id":%q,"text":"look","attachments":[{"blob_id":"a"},%s]}`, id, item)
		_, rerr := h.callRaw(protocol.MethodRunMessage, params)
		if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataInvalidParams {
			t.Errorf("%s: %v, want invalid_params", item, rerr)
		}
	}
}

func TestTextOnlyModelRefusesReferencesBeforeLookup(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	factory.resolveAttachments = func(context.Context, string, []string) ([][]byte, error) {
		t.Error("read a photo the model cannot use")
		return nil, nil
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: createSession(t, h), Text: "look", Attachments: []protocol.Attachment{{BlobID: "photo"}},
	})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataUnsupportedAttachment {
		t.Fatalf("prompt: %v, want unsupported_attachment", rerr)
	}
}

func TestFailedLookupRefusesTheBatchWithoutDisclosingIt(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	photos := albums{}
	factory.resolveAttachments = photos.resolve
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	id := createSession(t, h)
	photos[id] = map[string][]byte{"mine": pngHead}
	photos[createSession(t, h)] = map[string][]byte{"secret-id": pngHead}
	_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: id, Text: "look", Attachments: []protocol.Attachment{{BlobID: "mine"}, {BlobID: "secret-id"}},
	})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataInvalidParams {
		t.Fatalf("unauthorized photo: %v, want invalid_params", rerr)
	}
	raw, err := json.Marshal(rerr)
	if err != nil || bytes.Contains(raw, []byte("secret-id")) || bytes.Contains(raw, []byte("private album")) {
		t.Fatalf("resolver details in error: %s (%v)", raw, err)
	}
}

func TestInvalidResolverResultsCannotStartARun(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	big := make([]byte, core.MaxImageBytes+1)
	copy(big, pngHead)
	results := map[string][][]byte{
		"short": {}, "extra": {pngHead, pngHead}, "missing": {nil}, "oversize": {big}, "wrong type": {[]byte("GIF89a")},
	}
	factory.resolveAttachments = func(_ context.Context, _ string, ids []string) ([][]byte, error) {
		return results[ids[0]], nil
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	id := createSession(t, h)
	for key := range results {
		_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
			SessionID: id, Text: "look", Attachments: []protocol.Attachment{{MediaType: "image/png", BlobID: key}},
		})
		if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataInvalidParams {
			t.Fatalf("%s: %v, want invalid_params", key, rerr)
		}
	}
	for _, e := range h.allEvents() {
		if e.Type == "run.started" {
			t.Error("a rejected batch started a run")
		}
	}
}

func TestImageInputsIgnoreOutputQueueBounds(t *testing.T) {
	bounds := wire.Bounds{QueueMessages: 16, QueueBytes: 64 << 10}
	large := make([]byte, bounds.QueueBytes+1)
	copy(large, pngHead)
	for _, tc := range []struct {
		name  string
		photo []byte
		count int
	}{
		{"bytes", large, 1},
		{"count", pngHead, bounds.QueueMessages + 1},
	} {
		for _, source := range []string{"inline", "reference"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				tr := newHeldRequestTransport()
				factory := visionFactory(t, func() core.ChatTransport { return tr })
				photos := albums{}
				factory.resolveAttachments = photos.resolve
				h := newHarness(t, factory, bounds)
				h.initialize()
				id := createSession(t, h)
				photos[id] = map[string][]byte{"photo": tc.photo}
				image := protocol.Attachment{Data: tc.photo}
				if source == "reference" {
					image = protocol.Attachment{BlobID: "photo"}
				}
				promptRun(t, h, id, "start")
				tr.waitStarted(t)
				_, rerr := h.call(protocol.MethodRunMessage, protocol.MessageParams{
					SessionID: id, Text: "compare", Attachments: slices.Repeat([]protocol.Attachment{image}, tc.count),
				})
				if rerr != nil {
					t.Fatal(rerr)
				}
				if got, _ := h.event("input.queued").Fields["attachments"].([]any); len(got) != tc.count {
					t.Fatalf("queued %d images, want %d", len(got), tc.count)
				}
			})
		}
	}
}

func TestOverBudgetInputsSkipLookup(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	factory.resolveAttachments = func(context.Context, string, []string) ([][]byte, error) {
		t.Error("looked up a batch that could not fit")
		return nil, nil
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	id := createSession(t, h)
	full := make([]byte, core.MaxImageBytes)
	copy(full, pngHead)
	for _, items := range [][]protocol.Attachment{
		slices.Repeat([]protocol.Attachment{{BlobID: "photo"}}, core.MaxInputImages+1),
		{{Data: full}, {BlobID: "photo"}},
	} {
		_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: id, Text: "look", Attachments: items})
		if dataCode(rerr) != protocol.DataInvalidParams {
			t.Fatalf("oversized input: %v, want invalid_params", rerr)
		}
	}
}

func TestImageAdmissionAgreesAtTheByteLimit(t *testing.T) {
	full := make([]byte, core.MaxImageBytes)
	copy(full, pngHead)
	remaining := len(full) - len(pngHead)
	for _, tc := range []struct {
		name          string
		first, second []byte
		want          string
	}{
		{"exactly at the limit", pngHead, full[:remaining], ""},
		{"one byte over", pngHead, full[:remaining+1], protocol.DataInvalidParams},
		{"no room for a second image", full, pngHead, protocol.DataInvalidParams},
	} {
		for _, source := range []string{"inline", "reference"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				tr := newHeldRequestTransport()
				factory := visionFactory(t, func() core.ChatTransport { return tr })
				photos := albums{}
				factory.resolveAttachments = photos.resolve
				h := newHarness(t, factory, wire.Bounds{})
				h.initialize()
				id := createSession(t, h)
				photos[id] = map[string][]byte{"photo": tc.second}
				second := protocol.Attachment{Data: tc.second}
				if source == "reference" {
					second = protocol.Attachment{BlobID: "photo"}
				}
				_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
					SessionID: id, Text: "compare", Attachments: []protocol.Attachment{{Data: tc.first}, second},
				})
				if tc.want == "" {
					if rerr != nil {
						t.Fatal(rerr)
					}
					tr.waitStarted(t)
				} else if rerr == nil || rerr.Code != protocol.CodeInvalidParams || dataCode(rerr) != tc.want {
					t.Fatalf("got %v, want invalid params (%s)", rerr, tc.want)
				}
			})
		}
	}
}

func TestAttachmentExpansionCountsRepeatsAndInlineBytes(t *testing.T) {
	photo := make([]byte, core.MaxImageBytes/2)
	copy(photo, pngHead)
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	factory.resolveAttachments = func(context.Context, string, []string) ([][]byte, error) {
		return [][]byte{photo, photo}, nil
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: createSession(t, h), Text: "compare",
		Attachments: []protocol.Attachment{{BlobID: "photo"}, {Data: pngHead}, {BlobID: "photo"}},
	})
	if dataCode(rerr) != protocol.DataInvalidParams {
		t.Fatalf("expanded batch: %v, want invalid_params", rerr)
	}
}

func TestAttachmentLookupsShareTheConnectionLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		slots int
		held  int
	}{
		{name: "default", slots: 0, held: 3},
		{name: "negative", slots: -1, held: 3},
		{name: "one", slots: 1, held: 1},
		{name: "increased", slots: 4, held: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
			started := make(chan struct{})
			factory.resolveAttachments = func(ctx context.Context, _ string, ids []string) ([][]byte, error) {
				if ids[0] == "held" {
					select {
					case started <- struct{}{}:
						<-ctx.Done()
					case <-ctx.Done():
					}
					return nil, ctx.Err()
				}
				t.Error("another session reached the resolver while the connection was full")
				return nil, nil
			}
			h := newHarness(t, factory, wire.Bounds{LookupSlots: tc.slots})
			h.initialize()
			for range tc.held {
				h.send(protocol.MethodRunPrompt, protocol.PromptParams{
					SessionID: createSession(t, h), Text: "look", Attachments: []protocol.Attachment{{BlobID: "held"}},
				})
				awaitSignal(t, started, "the pending lookup")
			}
			_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
				SessionID: createSession(t, h), Text: "second", Attachments: []protocol.Attachment{{BlobID: "next"}},
			})
			if dataCode(rerr) != protocol.DataBusy {
				t.Fatalf("excess lookup: %v, want busy", rerr)
			}
		})
	}
}

func TestDisconnectCancelsLookupAndRefusesLateBytes(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	started := make(chan context.Context, 1)
	factory.resolveAttachments = func(ctx context.Context, _ string, _ []string) ([][]byte, error) {
		started <- ctx
		select {
		case <-ctx.Done():
			return [][]byte{pngHead}, nil // A read that finished as the client left.
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
	}
	// Keep the output open through teardown so we can see the lookup refusal.
	releasing, finish := make(chan struct{}), make(chan struct{})
	factory.onRelease = func() {
		close(releasing)
		<-finish
	}
	h := newHarness(t, factory, wire.Bounds{})
	defer close(finish)
	h.initialize()
	answer := h.callAsync(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: createSession(t, h), Text: "look", Attachments: []protocol.Attachment{{BlobID: "photo"}},
	})
	ctx := awaitSignal(t, started, "the attachment lookup")
	h.closeInput()
	awaitSignal(t, releasing, "session release")
	if ctx.Err() != context.Canceled {
		t.Fatalf("lookup at session release: %v, want canceled", ctx.Err())
	}
	resp := awaitSignal(t, answer, "the lookup refusal")
	if dataCode(resp.Error) != protocol.DataInvalidParams {
		t.Fatalf("late result: %s (%v), want a failed lookup", resp.Result, resp.Error)
	}
}

func TestMessageLookupCannotFollowTheNextRun(t *testing.T) {
	tr := newHeldRequestTransport()
	factory := visionFactory(t, func() core.ChatTransport { return tr })
	started, release := make(chan struct{}), make(chan struct{})
	factory.resolveAttachments = func(context.Context, string, []string) ([][]byte, error) {
		close(started)
		select {
		case <-release:
			return [][]byte{pngHead}, nil
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
	}
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	id := createSession(t, h)
	first := promptRun(t, h, id, "first")
	tr.waitStarted(t)
	answer := h.callAsync(protocol.MethodRunMessage, protocol.MessageParams{
		SessionID: id, Text: "for the first run", Attachments: []protocol.Attachment{{BlobID: "photo"}},
	})
	awaitSignal(t, started, "the attachment lookup")
	if _, rerr := h.call(protocol.MethodRunCancel, protocol.CancelParams{SessionID: id, RunID: first.RunID}); rerr != nil {
		t.Fatal(rerr)
	}
	h.event("run.settled")
	promptRun(t, h, id, "second")
	tr.waitStarted(t)
	close(release)
	resp := awaitSignal(t, answer, "the message response")
	if dataCode(resp.Error) != protocol.DataNotRunning {
		t.Fatalf("message for the first run: %s (%v), want not_running", resp.Result, resp.Error)
	}
}

func TestQueuedReferenceSurvivesReloadWithoutItsBlob(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	var built int
	factory := visionFactory(t, func() core.ChatTransport {
		built++
		if built == 1 {
			return pootest.NewTransport(pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"})
		}
		return tr
	})
	factory.unmatched = perm.ActionAsk
	photos := albums{}
	factory.resolveAttachments = photos.resolve
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	create, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: factory.dir, Mode: "durable"})
	if rerr != nil {
		t.Fatal(rerr)
	}
	var info protocol.SessionInfo
	if err := json.Unmarshal(create, &info); err != nil {
		t.Fatal(err)
	}
	id := info.SessionID
	photos[id] = map[string][]byte{"private:photo": bytes.Clone(pngHead)}
	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: id, Text: "call the tool"}); rerr != nil {
		t.Fatal(rerr)
	}
	h.ask()
	if _, rerr := h.call(protocol.MethodRunMessage, protocol.MessageParams{
		SessionID: id, Text: "look", Attachments: []protocol.Attachment{{BlobID: "private:photo"}},
	}); rerr != nil {
		t.Fatal(rerr)
	}
	clear(photos[id]["private:photo"])
	delete(photos, id)
	factory.crash()
	if _, rerr := h.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: id}); rerr != nil {
		t.Fatal(rerr)
	}
	if _, rerr := h.call(protocol.MethodSessionResumeRun, protocol.ResumeRunParams{SessionID: id}); rerr != nil {
		t.Fatal(rerr)
	}
	h.answer(h.ask(), "allow")
	h.event("run.settled")
	checkProviderImages(t, tr, pngHead)
	for _, kind := range []string{"input.queued", "input.delivered"} {
		raw, err := json.Marshal(h.event(kind).Fields)
		if err != nil {
			t.Fatal(err)
		}
		checkImageMetadata(t, raw, "image/png", pngHead)
	}
}
