package client

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// startView starts a connection that declares the view surface.
func startView(t *testing.T) (*wireHarness, *Conn) {
	t.Helper()
	h := newWireHarness(t)
	return h, Start(h.stdout, h.stdin, WithView(protocol.ViewCapability{Version: protocol.ViewVersion}))
}

// feedView feeds one view/update notification.
func feedView(t *testing.T, h *wireHarness, update protocol.ViewUpdate) {
	t.Helper()
	params, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","method":"view/update","params":%s}`, params))
}

// settle waits until the reader has demuxed every line fed before it: the
// reader works in order, so the event fed last arriving means the updates
// before it are in.
func settle(t *testing.T, h *wireHarness, conn *Conn) {
	t.Helper()
	h.feed(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s","seq":1,"type":"barrier"}}`)
	select {
	case <-conn.Events():
	case <-time.After(5 * time.Second):
		t.Fatal("the reader never reached the barrier")
	}
}

// slot returns a one-segment slot.
func slot(text string) protocol.Slot {
	return protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: text}}}}}
}

// slotText returns the text of a one-segment slot.
func slotText(s protocol.Slot) string {
	if len(s.Lines) == 0 || len(s.Lines[0].Segments) == 0 {
		return ""
	}
	return s.Lines[0].Segments[0].Text
}

// take takes a session's pending update and fails when there is none.
func take(t *testing.T, conn *Conn, session string) protocol.ViewUpdate {
	t.Helper()
	update, ok := conn.TakeView(session)
	if !ok {
		t.Fatalf("no view update is pending for %s", session)
	}
	return update
}

// TestTheFirstUpdateIsAcceptedWhateverItNumbers covers a host whose first
// update names generation zero at revision zero: there is nothing older to
// compare it against, so the connection accepts it rather than reading it as
// a duplicate of nothing.
func TestTheFirstUpdateIsAcceptedWhateverItNumbers(t *testing.T) {
	h, conn := startView(t)
	feedView(t, h, protocol.ViewUpdate{SessionID: "s", View: 0, Rev: 0, Full: true,
		Slots: map[string]protocol.Slot{"footer.left": slot("hello")}})
	settle(t, h, conn)
	if got := slotText(take(t, conn, "s").Slots["footer.left"]); got != "hello" {
		t.Errorf("the first update's slot read back as %q, want hello", got)
	}
	// A second update at the same numbers stays a duplicate: the first one
	// was accepted, so the comparison now has something to compare against.
	feedView(t, h, protocol.ViewUpdate{SessionID: "s", View: 0, Rev: 0, Full: true,
		Slots: map[string]protocol.Slot{"footer.left": slot("stale")}})
	settle(t, h, conn)
	if _, ok := conn.TakeView("s"); ok {
		t.Error("a duplicate of the accepted update was offered again")
	}
}

// TestViewUpdatesForTwoSessionsSurviveABlockedConsumer covers a consumer that
// stops reading while two sessions' views change: the connection stays whole,
// and each session's latest view is there when the consumer comes back.
func TestViewUpdatesForTwoSessionsSurviveABlockedConsumer(t *testing.T) {
	h, conn := startView(t)
	// Far more updates than the one-deep wake holds, interleaved.
	for rev := int64(1); rev <= 50; rev++ {
		for _, session := range []string{"a", "b"} {
			feedView(t, h, protocol.ViewUpdate{
				SessionID: session, View: 1, Rev: rev,
				Slots: map[string]protocol.Slot{fmt.Sprintf("s%d", rev%3): slot(fmt.Sprintf("%s%d", session, rev))},
			})
		}
	}
	settle(t, h, conn)
	if err := conn.Err(); err != nil {
		t.Fatalf("the connection failed under a stalled consumer: %v", err)
	}

	woken := map[string]bool{}
	for len(woken) < 2 {
		select {
		case session := <-conn.ViewReady():
			if woken[session] {
				continue
			}
			woken[session] = true
			update := take(t, conn, session)
			if update.Rev != 50 {
				t.Errorf("%s's update is at rev %d, want 50", session, update.Rev)
			}
			// Every slot the session's updates touched is there, at
			// its latest text.
			want := map[string]string{"s0": session + "48", "s1": session + "49", "s2": session + "50"}
			for name, text := range want {
				if got := slotText(update.Slots[name]); got != text {
					t.Errorf("%s's slot %s = %q, want %q", session, name, got, text)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("only %v woke", woken)
		}
	}
}

// TestAPartialAfterAFullPatchesIt covers the two kinds folding into one: a
// partial on top of a pending full leaves a full that holds the patch.
func TestAPartialAfterAFullPatchesIt(t *testing.T) {
	h, conn := startView(t)
	feedView(t, h, protocol.ViewUpdate{
		SessionID: "s1", View: 1, Rev: 1, Full: true,
		Slots:   map[string]protocol.Slot{"header": slot("h1"), "footer.left": slot("f1")},
		Palette: []protocol.PaletteEntry{{ID: "p", Title: "P", Intent: "run.cancel"}},
	})
	feedView(t, h, protocol.ViewUpdate{
		SessionID: "s1", View: 1, Rev: 2,
		Slots:        map[string]protocol.Slot{"footer.left": slot("f2")},
		RemovedSlots: []string{"header"},
		Availability: map[string]protocol.Availability{"run.cancel": {Enabled: true}},
	})
	settle(t, h, conn)

	update := take(t, conn, "s1")
	if !update.Full || update.Rev != 2 {
		t.Errorf("the update is full=%v rev=%d, want a full at rev 2", update.Full, update.Rev)
	}
	if _, ok := update.Slots["header"]; ok {
		t.Error("the removed header survived the patch")
	}
	if got := slotText(update.Slots["footer.left"]); got != "f2" {
		t.Errorf("footer.left = %q, want the patched f2", got)
	}
	if len(update.Palette) != 1 || !update.Availability["run.cancel"].Enabled {
		t.Errorf("the patch lost the full's palette or its own availability: %+v", update)
	}

	// What the consumer took is gone; the next partial stands alone.
	feedView(t, h, protocol.ViewUpdate{SessionID: "s1", View: 1, Rev: 3, Slots: map[string]protocol.Slot{"header": slot("h3")}})
	settle(t, h, conn)
	update = take(t, conn, "s1")
	if update.Full || len(update.Slots) != 1 || update.Palette != nil {
		t.Errorf("the next partial carried what was already taken: %+v", update)
	}
}

// TestAnOlderPartialNeverResurrectsARemovedSlot covers a partial that arrives
// after the full that superseded it: the slot the full left out stays out,
// whether or not the consumer took the full in between.
func TestAnOlderPartialNeverResurrectsARemovedSlot(t *testing.T) {
	h, conn := startView(t)
	stale := protocol.ViewUpdate{SessionID: "s1", View: 1, Rev: 4, Slots: map[string]protocol.Slot{"x": slot("old")}}
	feedView(t, h, protocol.ViewUpdate{SessionID: "s1", View: 1, Rev: 5, Full: true, Slots: map[string]protocol.Slot{"y": slot("y")}})
	feedView(t, h, stale)
	settle(t, h, conn)

	update := take(t, conn, "s1")
	if _, ok := update.Slots["x"]; ok || update.Rev != 5 {
		t.Errorf("the older partial changed the full: %+v", update)
	}
	feedView(t, h, stale)
	settle(t, h, conn)
	if update, ok := conn.TakeView("s1"); ok {
		t.Errorf("an older partial after the take is pending: %+v", update)
	}
}

// TestANewGenerationDiscardsTheOldAccumulator covers a reopened view: what the
// old generation left pending goes, and the old generation's late updates
// stay out.
func TestANewGenerationDiscardsTheOldAccumulator(t *testing.T) {
	h, conn := startView(t)
	feedView(t, h, protocol.ViewUpdate{SessionID: "s1", View: 1, Rev: 9, Slots: map[string]protocol.Slot{"x": slot("gen1")}})
	feedView(t, h, protocol.ViewUpdate{SessionID: "s1", View: 2, Rev: 1, Slots: map[string]protocol.Slot{"y": slot("gen2")}})
	feedView(t, h, protocol.ViewUpdate{SessionID: "s1", View: 1, Rev: 10, Slots: map[string]protocol.Slot{"z": slot("late")}})
	settle(t, h, conn)

	update := take(t, conn, "s1")
	if update.View != 2 || len(update.Slots) != 1 || slotText(update.Slots["y"]) != "gen2" {
		t.Errorf("the update mixes generations: %+v", update)
	}
}

// TestTheReaderClosesTheViewWake covers a server that goes away: a consumer
// waiting for a view update reads a closed channel.
func TestTheReaderClosesTheViewWake(t *testing.T) {
	h, conn := startView(t)
	h.stdout.Close()
	go h.drain()
	select {
	case _, ok := <-conn.ViewReady():
		if ok {
			t.Error("the view wake carried a session after the server left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the view wake stayed open after the server left")
	}
}
