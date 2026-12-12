package wire_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// pngHead is the head that names a PNG, with a few bytes after it.
var pngHead = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, 1, 2, 3, 4)

// visionFactory builds a factory whose model reads images.
func visionFactory(t *testing.T, transport func() core.ChatTransport) *testFactory {
	t.Helper()
	factory := newTestFactory(t, transport)
	// The model is the factory's, and the session's options hold it: the
	// hook is where a test reaches the built session.
	factory.onCreateSession = func(s *core.Session) {
		info := s.ChatModel()
		info.Inputs = []core.Modality{core.ModalityText, core.ModalityImage}
		if _, err := s.SetModel(info); err != nil {
			t.Fatalf("giving the model eyes: %v", err)
		}
	}
	return factory
}

// The prompt's attachment reaches the provider as image content, and the
// run's history shows its metadata.
func TestAPromptAttachmentReachesTheProvider(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Text: "the answer", Finish: "stop"})
	factory := visionFactory(t, func() core.ChatTransport { return tr })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID:   sessionID,
		Text:        "the look",
		Attachments: []protocol.Attachment{{MediaType: "image/png", Data: pngHead}},
	}); rerr != nil {
		t.Fatalf("the prompt was refused: %v", rerr)
	}
	h.event("run.settled")

	// The provider saw the picture as image content beside the text.
	requests := tr.Requests()
	if len(requests) == 0 {
		t.Fatal("the transport got no request")
	}
	found := false
	for _, msg := range requests[0].Messages {
		for _, block := range msg.Content {
			if block.Kind == core.ContentImage {
				found = true
				if block.MediaType != "image/png" || !bytes.Equal(block.Data, pngHead) {
					t.Errorf("the image block is %+v, want the png", block)
				}
			}
		}
	}
	if !found {
		t.Error("the provider request carries no image")
	}

	// The history shows the attachment's metadata, not its bytes.
	result, rerr := h.call(protocol.MethodSessionHistory, protocol.HistoryParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("the history was refused: %v", rerr)
	}
	var page protocol.HistoryResult
	if err := json.Unmarshal(result, &page); err != nil {
		t.Fatalf("decoding the history: %v", err)
	}
	for _, item := range page.Items {
		if len(item.Attachments) == 0 {
			continue
		}
		meta := item.Attachments[0]
		sum := sha256.Sum256(pngHead)
		if meta.Modality != "image" || meta.MediaType != "image/png" || meta.Size != len(pngHead) || meta.Hash != hex.EncodeToString(sum[:]) {
			t.Errorf("the metadata is %+v, want the png's type, size and digest", meta)
		}
		// The item is read as JSON, so its bytes would be base64 there.
		encoded, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshaling the item: %v", err)
		}
		if bytes.Contains(encoded, []byte(base64.StdEncoding.EncodeToString(pngHead))) {
			t.Error("the history item carries the image's bytes")
		}
		return
	}
	t.Fatal("the history holds no attachment metadata")
}

// A model that reads no images refuses the prompt's attachment with its own
// data code, before the run starts.
func TestAnAttachmentAModelCannotReadIsRefusedWithItsCode(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID:   sessionID,
		Text:        "the look",
		Attachments: []protocol.Attachment{{MediaType: "image/png", Data: pngHead}},
	})
	if rerr == nil {
		t.Fatal("the prompt was accepted by a model that reads no images")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataUnsupportedAttachment {
		t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataUnsupportedAttachment)
	}
	// The JSON-RPC code is what a client branches on first.
	if rerr.Code != protocol.CodeInvalidParams {
		t.Errorf("the rpc code = %d, want %d", rerr.Code, protocol.CodeInvalidParams)
	}
}

// A declared media type the bytes do not confirm is refused, and a message's
// attachment is checked the same way as a prompt's.
func TestAnAttachmentWhoseTypeDoesNotMatchIsRefused(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	for _, tc := range []struct {
		name  string
		badge protocol.Attachment
	}{
		{"a wrong declared type", protocol.Attachment{MediaType: "image/jpeg", Data: pngHead}},
		{"bytes that are not an image", protocol.Attachment{MediaType: "image/png", Data: []byte("not a picture")}},
		{"no bytes", protocol.Attachment{MediaType: "image/png"}},
		// The data is one base64 string in the contract, and the DTO
		// refuses the integer array Go's []byte would read.

	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
				SessionID: sessionID, Text: "the look", Attachments: []protocol.Attachment{tc.badge},
			})
			if rerr == nil {
				t.Fatal("the prompt was accepted")
			}
			if rerr.Data == nil || rerr.Data.Code != protocol.DataInvalidParams {
				t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataInvalidParams)
			}
		})
	}

	// The data is one base64 string in the contract. An array of the PNG's
	// own bytes is a valid image once it is read as bytes, so only the
	// DTO's refusal can stop it.
	// A []byte marshals as a base64 string, so the array is written from
	// the values.
	values := make([]string, 0, len(pngHead))
	for _, b := range pngHead {
		values = append(values, strconv.Itoa(int(b)))
	}
	params := fmt.Sprintf(`{"session_id":%q,"text":"the look","attachments":[{"data":[%s]}]}`, sessionID, strings.Join(values, ","))
	_, rerr := h.callRaw(protocol.MethodRunPrompt, params)
	if rerr == nil {
		t.Fatal("the prompt with an integer array was accepted")
	}
	if !strings.Contains(rerr.Message, "base64 string") {
		t.Errorf("the refusal is %q, want the DTO's string-form refusal", rerr.Message)
	}
}

// An oversized attachment is refused before the run starts.
func TestAnOversizedAttachmentIsRefused(t *testing.T) {
	factory := visionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	big := append(append([]byte{}, pngHead...), make([]byte, core.MaxImageBytes)...)
	_, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: sessionID, Text: "the look",
		Attachments: []protocol.Attachment{{MediaType: "image/png", Data: big}},
	})
	if rerr == nil {
		t.Fatal("the prompt was accepted")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataInvalidParams {
		t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataInvalidParams)
	}
}

// A message's attachment is accepted like a prompt's: it rides the queued
// record, the delivered message event and the provider request.
func TestAMessageAttachmentIsAccepted(t *testing.T) {
	// The first request is held, so the steer lands while the run is still
	// running, and it is released to succeed, so the steer is delivered.
	tr := &gatedWireTransport{Transport: pootest.NewTransport(
		pootest.Turn{Text: "first", Finish: "stop"},
		pootest.Turn{Text: "second", Finish: "stop"},
	), entered: make(chan struct{}), release: make(chan struct{})}
	factory := visionFactory(t, func() core.ChatTransport { return tr })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "start"}); rerr != nil {
		t.Fatalf("the prompt was refused: %v", rerr)
	}
	select {
	case <-tr.entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the first request never reached the transport")
	}
	if _, rerr := h.call(protocol.MethodRunMessage, protocol.MessageParams{
		SessionID:   sessionID,
		Text:        "look",
		Attachments: []protocol.Attachment{{MediaType: "image/png", Data: pngHead}},
	}); rerr != nil {
		t.Fatalf("the message was refused: %v", rerr)
	}
	close(tr.release)
	h.event("run.settled")

	// The delivered event names the attachment without its bytes.
	delivered := h.event("input.delivered")
	rawDelivered, err := json.Marshal(delivered.Fields["attachments"])
	if err != nil {
		t.Fatalf("marshaling the delivered attachments: %v", err)
	}
	var deliveredMetas []protocol.AttachmentMeta
	if err := json.Unmarshal(rawDelivered, &deliveredMetas); err != nil {
		t.Fatalf("decoding the delivered attachments: %v", err)
	}
	if len(deliveredMetas) != 1 || deliveredMetas[0].MediaType != "image/png" || deliveredMetas[0].Size != len(pngHead) {
		t.Errorf("the delivered event's attachments = %+v, want the png's metadata", deliveredMetas)
	}
	if bytes.Contains(rawDelivered, []byte(base64.StdEncoding.EncodeToString(pngHead))) {
		t.Error("the delivered event carries the image's bytes")
	}

	// The provider saw the picture as image content in the user message.
	found := false
	for _, request := range tr.Requests() {
		for _, msg := range request.Messages {
			if msg.Role != core.RoleUser {
				continue
			}
			for _, block := range msg.Content {
				if block.Kind == core.ContentImage && bytes.Equal(block.Data, pngHead) {
					found = true
				}
			}
		}
	}
	if !found {
		t.Error("no provider request carries the message's image")
	}

	// The queued event names the attachment without its bytes.
	evt := h.event("input.queued")
	raw, err := json.Marshal(evt.Fields["attachments"])
	if err != nil {
		t.Fatalf("marshaling the attachments: %v", err)
	}
	var metas []protocol.AttachmentMeta
	if err := json.Unmarshal(raw, &metas); err != nil {
		t.Fatalf("decoding the attachments: %v", err)
	}
	sum := sha256.Sum256(pngHead)
	if len(metas) != 1 || metas[0].MediaType != "image/png" || metas[0].Size != len(pngHead) || metas[0].Hash != hex.EncodeToString(sum[:]) {
		t.Errorf("the event's attachments = %+v, want the png's metadata", metas)
	}
	if bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(pngHead))) {
		t.Error("the event carries the image's bytes")
	}
}

// gatedWireTransport holds its first request until the test releases it, so a
// steer lands while the run it steers is still running. It differs from the
// core helper in returning a scripted turn, so the run continues.
type gatedWireTransport struct {
	*pootest.Transport
	// entered closes when the first request is inside the transport.
	entered chan struct{}
	// release lets that request through.
	release chan struct{}
	once    sync.Once
}

func (g *gatedWireTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	first := false
	g.once.Do(func() {
		first = true
		close(g.entered)
	})
	if first {
		<-g.release
	}
	return g.Transport.Stream(ctx, req)
}
