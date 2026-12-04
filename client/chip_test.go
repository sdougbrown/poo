package client

import (
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestTheJobChipCountsWorkAndWarningFeeds covers the chip's one decision,
// the one both doors' footers read: the alive jobs count, a feed that warns
// — restarting, faulted, or one that failed and said why — and nothing to
// say when there is neither.
func TestTheJobChipCountsWorkAndWarningFeeds(t *testing.T) {
	state := State{LiveState: protocol.LiveState{
		Jobs: map[string]protocol.LiveJob{
			"j1": {Tool: "bash", Status: "running"},
			"j2": {Tool: "bash", Status: "ended"},
		},
		Feeds: map[string]protocol.LiveFeed{},
	}}
	text, warn, ok := JobChip(state)
	if !ok || text != " bg 1 " || warn {
		t.Fatalf("the chip is %q (warn=%v ok=%v), want \" bg 1 \" without a warning", text, warn, ok)
	}

	state.Feeds = map[string]protocol.LiveFeed{
		"ticker": {Name: "ticker", Status: "running", LastError: "the socket closed"},
	}
	text, warn, ok = JobChip(state)
	if !ok || text != " bg 1 ! " || !warn {
		t.Fatalf("a feed with a last error did not warn: %q (warn=%v ok=%v)", text, warn, ok)
	}

	state.Feeds = map[string]protocol.LiveFeed{
		"ticker": {Name: "ticker", Status: "restarting"},
	}
	if _, warn, _ = JobChip(state); !warn {
		t.Error("a restarting feed did not warn")
	}

	state.Feeds = map[string]protocol.LiveFeed{
		"ticker": {Name: "ticker", Status: "faulted"},
	}
	if _, warn, _ = JobChip(state); !warn {
		t.Error("a faulted feed did not warn")
	}

	state.Jobs = map[string]protocol.LiveJob{}
	state.Feeds = map[string]protocol.LiveFeed{}
	if _, _, ok := JobChip(state); ok {
		t.Error("an idle state produced a chip")
	}
}
