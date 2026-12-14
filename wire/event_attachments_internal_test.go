package wire

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestAReadingConnectionCanPageInputAttachmentMetadata(t *testing.T) {
	t.Run("private queued event", func(t *testing.T) {
		testInputAttachmentPages(t, nil, core.EventInputQueued)
	})
	t.Run("shared delivered event", func(t *testing.T) {
		testInputAttachmentPages(t, NewHub(), core.EventInputDelivered)
	})
}

func testInputAttachmentPages(t *testing.T, hub *Hub, kind core.EventName) {
	t.Helper()
	bounds := Bounds{QueueBytes: 2048}
	owner := newServer(Options{Hub: hub, Bounds: bounds})
	sess, err := core.New(core.Options{
		Transport: &holdingTransport{}, SessionID: "s1", WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := owner.newEntry(sess, &Info{})
	if !owner.register(entry) {
		t.Fatal("could not register the session")
	}
	if hub != nil {
		t.Cleanup(func() {
			_ = hub.Close()
			_ = hub.Wait(context.Background())
		})
	} else {
		t.Cleanup(func() { _ = owner.closeSession(entry, sourceCancelClose) })
	}
	observer := &observer{srv: owner, entry: entry}
	var metadata []core.AttachmentMeta
	for i := range 20 {
		metadata = append(metadata, core.AttachmentMeta{
			Modality: core.ModalityImage, MediaType: "image/png", Size: i + 1, Hash: fmt.Sprintf("%064x", i),
		})
	}
	if err := observer.Observe(core.Event{Name: kind, Payload: map[string]any{
		"run_id": "run1", "input_id": "in1", "mode": "steer", "attachments": metadata,
	}}); err != nil {
		t.Fatal(err)
	}
	read := func(s *server) []byte {
		t.Helper()
		if s.out.count == 0 {
			t.Fatal("the connection received no line")
		}
		line, _ := s.out.pop()
		return line
	}
	checkEvent := func(evt protocol.Event) {
		t.Helper()
		if evt.Type != string(kind) || evt.Seq != 1 || evt.Payload["input_id"] != "in1" || evt.Payload["attachment_count"] != float64(len(metadata)) || evt.Payload["attachments"] != nil {
			t.Fatalf("expected a compact input event, got %+v", evt)
		}
	}
	readEvent := func(s *server) {
		t.Helper()
		var n protocol.Notification
		var evt protocol.Event
		if err := json.Unmarshal(read(s), &n); err != nil || n.Method != protocol.MethodEvent {
			t.Fatalf("expected an event notification, got %+v (%v)", n, err)
		}
		if err := json.Unmarshal(n.Params, &evt); err != nil {
			t.Fatal(err)
		}
		checkEvent(evt)
	}
	readEvent(owner)

	call := func(s *server, method, params string, into any) *protocol.Error {
		t.Helper()
		req := protocol.Request{Method: method, ID: json.RawMessage(`1`), Params: json.RawMessage(params)}
		result, rerr := s.dispatch(req)
		s.respond(req, result, rerr)
		var resp protocol.Response
		if err := json.Unmarshal(read(s), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Error == nil && json.Unmarshal(resp.Result, into) != nil {
			t.Fatalf("could not read result: %s", resp.Result)
		}
		return resp.Error
	}
	for offset, pages := 0, 0; ; pages++ {
		var page struct {
			Attachments []protocol.AttachmentMeta `json:"attachments"`
			NextOffset  int                       `json:"next_offset"`
		}
		if err := call(owner, "session/event_attachments", fmt.Sprintf(`{"session_id":"s1","seq":1,"input_id":"in1","offset":%d}`, offset), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Attachments) == 0 || offset+len(page.Attachments) > len(metadata) {
			t.Fatalf("invalid page at %d: %+v", offset, page)
		}
		for i, got := range page.Attachments {
			want := metadata[offset+i]
			if got != (protocol.AttachmentMeta{Modality: string(want.Modality), MediaType: want.MediaType, Size: want.Size, Hash: want.Hash}) {
				t.Fatalf("attachment %d: got %+v, want %+v", offset+i, got, want)
			}
		}
		offset += len(page.Attachments)
		if page.NextOffset == 0 {
			if offset != len(metadata) || pages == 0 {
				t.Fatalf("paging ended unexpectedly at %d after %d pages", offset, pages+1)
			}
			break
		}
		if page.NextOffset != offset {
			t.Fatalf("next offset is %d, want %d", page.NextOffset, offset)
		}
	}
	var inspect protocol.InspectResult
	if err := call(owner, protocol.MethodRunInspect, `{"session_id":"s1"}`, &inspect); err != nil || len(inspect.Events) != 1 {
		t.Fatalf("inspect returned %+v (%v)", inspect, err)
	}
	checkEvent(inspect.Events[0])

	for _, tc := range []struct{ params, code string }{
		{`{"session_id":"s1","seq":1,"input_id":"in1","offset":-1}`, protocol.DataInvalidParams},
		{`{"session_id":"s1","seq":1,"input_id":"in1","offset":100}`, protocol.DataInvalidParams},
		{`{"session_id":"s1","seq":2,"input_id":"in1"}`, protocol.DataEventNotFound},
		{`{"session_id":"s1","seq":1,"input_id":"old-input"}`, protocol.DataEventNotFound},
	} {
		if err := call(owner, "session/event_attachments", tc.params, nil); err == nil || err.Data == nil || err.Data.Code != tc.code {
			t.Fatalf("params %s: got %v, want %s", tc.params, err, tc.code)
		}
	}
	if hub != nil {
		joining := newServer(Options{Hub: hub, Bounds: bounds})
		if _, err := joining.sessionAttach(protocol.Request{Method: protocol.MethodSessionAttach, Params: json.RawMessage(`{"session_id":"s1"}`)}); err != nil {
			t.Fatal(err)
		}
		readEvent(joining)
		if _, err := joining.sessionDetach(json.RawMessage(`{"session_id":"s1"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := observer.Observe(core.Event{Name: kind, Payload: map[string]any{
		"run_id": "run1", "input_id": "in2", "mode": "steer", "attachments": metadata[:10],
	}}); err != nil {
		t.Fatal(err)
	}
	var n protocol.Notification
	var evt protocol.Event
	if err := json.Unmarshal(read(owner), &n); err != nil || n.Method != protocol.MethodEvent {
		t.Fatalf("expected an event notification, got %+v (%v)", n, err)
	}
	if err := json.Unmarshal(n.Params, &evt); err != nil {
		t.Fatal(err)
	}
	if got, _ := evt.Payload["attachments"].([]any); len(got) != 10 || evt.Payload["attachment_count"] != nil {
		t.Fatalf("metadata that fits must remain inline: %+v", evt)
	}
}
