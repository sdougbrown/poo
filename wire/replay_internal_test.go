package wire

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestInspectKeepsTheHighestExtensionCursor(t *testing.T) {
	srv := newServer(Options{})
	entry := &session{id: "s", changed: make(chan struct{})}
	srv.register(entry)
	n := notifier{srv: srv}
	for _, seq := range []int64{math.MaxInt64, 0} {
		if err := n.NotifyEvent(entry.id, protocol.Event{Seq: seq, Type: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	events, next, more := entry.eventsAfter(0, 1024)
	if len(events) != 1 || events[0].Seq != math.MaxInt64 || next != math.MaxInt64 || more {
		t.Fatalf("inspect returned %v, next=%d, more=%t", events, next, more)
	}
}

func TestReplayFitsTheJoiningConnectionOrResetsWithoutAPrefix(t *testing.T) {
	owner := newServer(Options{Hub: NewHub()})
	entry := openingForTest(t, owner)
	owner.register(entry)
	entry.record(protocol.Event{Type: "small"})
	entry.record(protocol.Event{Type: "large", Payload: map[string]any{"text": strings.Repeat("x", 2048)}})
	for _, tc := range []struct {
		method string
		bounds Bounds
	}{
		{protocol.MethodSessionAttach, Bounds{QueueMessages: 2}}, // two events, no room for the answer
		{protocol.MethodSessionAttach, Bounds{QueueBytes: 1024}},
		{protocol.MethodSessionLoad, Bounds{QueueBytes: 1024}},
	} {
		srv := newServer(Options{Hub: owner.hub, Bounds: tc.bounds})
		req := protocol.Request{ID: json.RawMessage(`1`), Method: tc.method, Params: json.RawMessage(`{"session_id":"s1"}`)}
		_, err := srv.dispatch(req)
		if err == nil || err.Data.Code != protocol.DataAttachReset || srv.failedNow() || srv.servesAttachment(entry) {
			t.Errorf("%s: expected a recoverable reset without attaching, got %v, failed=%t", tc.method, err, srv.failedNow())
			continue
		}
		srv.respondError(req.ID, err)
		line, _ := srv.out.pop()
		var response protocol.Response
		if json.Unmarshal(line, &response) != nil || response.Error == nil || response.Error.Data.Code != protocol.DataAttachReset {
			t.Fatalf("a partial replay preceded the reset: %s", line)
		}
		req.Method, req.Params = protocol.MethodSessionAttach, json.RawMessage(`{"session_id":"s1","after_seq":2}`)
		if _, err := srv.dispatch(req); err != nil || srv.failedNow() || !srv.servesAttachment(entry) {
			t.Fatalf("retry at the tail failed: %v", err)
		}
	}
}

func TestAttachResetRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after int64
		cause protocol.AttachResetCause
	}{
		{"legacy", 0, ""},
		{"expired", 0, protocol.AttachCursorExpired},
		{"overflow", 1, protocol.AttachReplayOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := newServer(Options{Hub: NewHub(), Bounds: Bounds{ReplayMessages: 2}})
			entry := openingForTest(t, owner)
			records := []core.Record{&core.MessageRecord{RecordMeta: core.RecordMeta{Seq: 20}, Role: core.RoleUser}}
			entry.info.Records = func() []core.Record { return records }
			owner.register(entry)
			for range 3 {
				entry.record(protocol.Event{Type: "test"})
			}
			joiner := newServer(Options{Hub: owner.hub, Bounds: Bounds{QueueMessages: 2}})
			joiner.liveState = tc.cause != ""
			req := protocol.Request{ID: json.RawMessage(`1`), Method: protocol.MethodSessionAttach}
			req.Params, _ = json.Marshal(protocol.AttachParams{SessionID: entry.id, AfterSeq: tc.after})
			_, rerr := joiner.dispatch(req)
			if rerr == nil {
				t.Fatal("expected attach refusal")
			}
			joiner.respondError(req.ID, rerr)
			line, _ := joiner.out.pop()
			var response protocol.Response
			if err := json.Unmarshal(line, &response); err != nil || response.Error == nil || response.Error.Data == nil ||
				response.Error.Code != protocol.CodeServerError || response.Error.Data.Code != protocol.DataAttachReset {
				t.Fatalf("first response = %s, want attach_reset with no replay prefix", line)
			}
			recovery := response.Error.Data.Recovery
			if tc.cause == "" {
				if recovery != nil || strings.Contains(string(line), `"recovery"`) {
					t.Fatalf("legacy reset gained recovery data: %s", line)
				}
				return
			}
			if recovery == nil || recovery.Opening == 0 || recovery.HistoryBeforeSeq != 21 ||
				recovery.AfterSeq != 3 || recovery.RetainedAfterSeq != 1 || recovery.Cause != tc.cause {
				t.Fatalf("wrong recovery boundary: %s", line)
			}
			if tc.cause == protocol.AttachCursorExpired {
				_, err := joiner.agentInspect(req.Params)
				if err == nil || err.Data == nil || err.Data.Recovery == nil || *err.Data.Recovery != *recovery {
					t.Fatalf("inspect refusal = %v, want the same recovery boundary as attach", err)
				}
			}
			if _, err := joiner.sessionDetach(json.RawMessage(`{"session_id":"s1"}`)); err == nil || err.Data.Code != protocol.DataNotAttached {
				t.Fatalf("detach after refusal = %v, want not_attached", err)
			}
			records = append(records, &core.MessageRecord{RecordMeta: core.RecordMeta{Seq: 21}, Role: core.RoleAssistant})
			params, _ := json.Marshal(protocol.HistoryParams{SessionID: entry.id, BeforeSeq: recovery.HistoryBeforeSeq, Limit: 10})
			history, err := joiner.sessionHistory(params)
			if err != nil {
				t.Fatal(err)
			}
			items := history.(protocol.HistoryResult).Items
			if len(items) != 1 || items[0].Seq != 20 {
				t.Fatalf("history below recovery boundary = %+v, want only record 20", items)
			}
			state, err := joiner.sessionLiveState(protocol.Request{ID: req.ID, Params: json.RawMessage(`{"session_id":"s1"}`)})
			if err != nil || state.(protocol.LiveStateResult).Opening != recovery.Opening {
				t.Fatalf("live state opening = %v (%v), want %d", state, err, recovery.Opening)
			}
			entry.record(protocol.Event{Type: "test"})
			req.Params, _ = json.Marshal(protocol.AttachParams{SessionID: entry.id, AfterSeq: recovery.AfterSeq})
			if _, err := joiner.dispatch(req); err != nil {
				t.Fatalf("attach from recovery cursor: %v", err)
			}
			line, _ = joiner.out.pop()
			var replayed struct {
				Method string
				Params protocol.Event
			}
			if err := json.Unmarshal(line, &replayed); err != nil || replayed.Method != protocol.MethodEvent || replayed.Params.Seq != 4 {
				t.Fatalf("retry replay = %s, want event 4", line)
			}
			line, _ = joiner.out.pop()
			var attached struct{ Result *protocol.AttachResult }
			if err := json.Unmarshal(line, &attached); err != nil || attached.Result == nil ||
				attached.Result.Opening != recovery.Opening || attached.Result.Replayed != 1 {
				t.Fatalf("retry response = %s, want same opening and one replay", line)
			}
			for range 2 {
				entry.record(protocol.Event{Type: "test"})
			}
			stale := newServer(Options{Hub: owner.hub})
			stale.liveState = true
			_, err = stale.dispatch(req)
			if err == nil || err.Data == nil || err.Data.Recovery == nil ||
				err.Data.Recovery.Cause != protocol.AttachCursorExpired || err.Data.Recovery.AfterSeq != 6 {
				t.Fatalf("stale retry = %+v, want a fresh reset at sequence 6", err)
			}
		})
	}
}

func TestAttachResetStillFitsWithoutOptionalRecovery(t *testing.T) {
	owner := newServer(Options{Hub: NewHub(), Bounds: Bounds{ReplayMessages: 1}})
	entry := openingForTest(t, owner)
	owner.register(entry)
	entry.record(protocol.Event{Type: "test"})
	entry.record(protocol.Event{Type: "test"})
	req := protocol.Request{ID: json.RawMessage(`1`), Method: protocol.MethodSessionAttach,
		Params: json.RawMessage(`{"session_id":"s1"}`)}
	legacy := newServer(Options{Hub: owner.hub})
	_, err := legacy.dispatch(req)
	if err == nil {
		t.Fatal("legacy attach did not reset")
	}
	legacy.respondError(req.ID, err)
	want, _ := legacy.out.pop()
	queued := []byte("{\"jsonrpc\":\"2.0\",\"id\":0,\"result\":{}}\n")
	joiner := newServer(Options{Hub: owner.hub, Bounds: Bounds{QueueBytes: len(queued) + len(want)}})
	joiner.liveState = true
	if err := joiner.out.push(queued); err != nil {
		t.Fatal(err)
	}
	_, err = joiner.dispatch(req)
	if err == nil || err.Data == nil || err.Data.Recovery == nil {
		t.Fatalf("attach reset = %v, want recovery before fitting to the queue", err)
	}
	joiner.respondError(req.ID, err)
	if joiner.failedNow() {
		t.Fatal("optional recovery exhausted the queue and closed the connection")
	}
	first, _ := joiner.out.pop()
	second, _ := joiner.out.pop()
	if string(first) != string(queued) || string(second) != string(want) {
		t.Fatalf("queued responses = %q then %q, want %q then %q", first, second, queued, want)
	}
}

// A replay buffer's byte budget evicts on its own: the retained tail
// fits the byte budget, the floor advances past the dropped events, and
// the drop accounting does not leak bytes it dropped.
func TestReplayBufferByteBudgetEvicts(t *testing.T) {
	b := newReplayBuffer(replayBudget{Messages: 100, Bytes: 400})
	// Events of roughly the same size: adds beyond the budget evict the
	// oldest ones, and the floor names the last one dropped.
	for i := int64(1); i <= 3; i++ {
		b.add(protocol.Event{
			Seq:     i,
			Type:    "test",
			Payload: map[string]any{"note": "0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789"},
		})
	}

	b.mu.Lock()
	bytes := 0
	for _, evt := range b.events {
		bytes += sizeOfEvent(evt)
	}
	floor := b.floor
	b.mu.Unlock()
	if bytes > b.maxBytes {
		t.Errorf("the buffer holds %d bytes, want it to fit the %d-byte budget", bytes, b.maxBytes)
	}
	if floor == 0 {
		t.Error("the floor did not advance past the dropped events")
	}
	if len(b.events) >= 3 {
		t.Errorf("the buffer holds %d events, want the byte budget to have evicted some", len(b.events))
	}
	for _, evt := range b.events {
		if evt.Seq <= floor {
			t.Errorf("the buffer holds event %d at or below the floor %d", evt.Seq, floor)
		}
	}

	// The cursor below the floor is a reset, and the floor's own cursor
	// replays exactly the retained tail.
	if _, _, reset := b.after(floor - 1); !reset {
		t.Error("the cursor below the floor was not a reset")
	}
	events, _, reset := b.after(floor)
	if reset {
		t.Fatal("the attach at the floor was a reset")
	}
	if len(events) != len(b.events) {
		t.Errorf("the attach at the floor replayed %d events, want the retained %d", len(events), len(b.events))
	}

	// The accounting survives an evicted event: the bytes the buffer
	// holds are the bytes of its events, nothing more.
	if held := sizeOf(b); held != bytes {
		t.Errorf("the buffer's byte count is %d, want the events' %d", held, bytes)
	}
}

// sizeOf sums the buffer's own byte accounting over the events it
// holds, reading under the buffer's lock.
func sizeOf(b *replayBuffer) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytes
}

// A zero byte budget takes the default, the way the zero message
// budget does.
func TestReplayBufferZeroBudgetTakesDefaults(t *testing.T) {
	b := newReplayBuffer(replayBudget{})
	if b.maxMessages != DefaultReplayMessages || b.maxBytes != DefaultReplayBytes {
		t.Errorf("the zero budget took %d messages and %d bytes, want the defaults", b.maxMessages, b.maxBytes)
	}
	encoded, _ := json.Marshal(protocol.Event{Seq: 1, Type: "test"})
	if size := sizeOfEvent(protocol.Event{Seq: 1, Type: "test"}); size != len(encoded) {
		t.Errorf("the event's size is %d, want the encoded length %d", size, len(encoded))
	}
}
