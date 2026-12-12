package wire

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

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
