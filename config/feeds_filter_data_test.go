package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	pooexec "github.com/sdougbrown/poo/safety/exec"
)

// The producer's data and the command filter: the feed's command may write a
// `data` object, the filter reads it on the record it is handed, and the
// record the filter writes back is the one delivered. Nothing is merged
// behind the filter's back.

// oneRecordFeed returns a feed entry whose command prints one record and
// then waits to be stopped.
func oneRecordFeed(t *testing.T, record string) []string {
	t.Helper()
	return []string{pooexec.BashPath(), "-c", `printf '%s\n' "$1"; sleep 60`, "feed", record}
}

// TestTheCommandFilterReadsTheProducersData covers the forwarding: the
// record a feed's command writes reaches the filter's standard input with
// its data object intact, and the data the filter writes back is what the
// session queues.
func TestTheCommandFilterReadsTheProducersData(t *testing.T) {
	seen := filepath.Join(t.TempDir(), "filter.stdin")
	_, _, sink, _, _ := filterFeedSession(t, "chat", map[string]any{
		"command": oneRecordFeed(t, `{"text": "the structured message", "from": "alice", "data": {"kind": "note", "n": 3}}`),
		"on_idle": "wake",
		"filter":  map[string]any{"command": filterCommand(t, "filter-echo")},
		"env":     map[string]string{"FIXTURE_FILTER_LOG": seen},
	})
	waitUntil(t, "the record to reach the chat model", func() bool {
		return len(queuedRecords(sink)) == 1
	})
	// The filter was handed the producer's record whole, data included.
	logged, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("reading the filter's log: %v", err)
	}
	want := `{"text":"the structured message","from":"alice","data":{"kind":"note","n":3}}`
	if got := strings.TrimSpace(string(logged)); got != want {
		t.Errorf("the filter read %q, want %q", got, want)
	}
	// The filter passed it back, and the session queued the data with it.
	queued := queuedRecords(sink)
	if len(queued) != 1 {
		t.Fatalf("the session queued %d records, want the one", len(queued))
	}
	if kind, n := dataOf(t, queued[0].Data); kind != "note" || n != 3 {
		t.Errorf("the queued record's data is %q, want the producer's object", queued[0].Data)
	}
}

// TestTheCommandFilterOwnsTheDeliveredData covers the absence of a merge: a
// filter that writes a data of its own replaces the producer's, and a filter
// that writes none drops it.
func TestTheCommandFilterOwnsTheDeliveredData(t *testing.T) {
	// wantFrom is the sender the delivered record names: the filter's
	// own when it rewrote the record, the producer's when it only
	// stripped the data.
	cases := []struct {
		name     string
		filter   string
		wantFrom string
		wantText string
		wantKind string
	}{
		{name: "the filter rewrites the data", filter: "filter-replace-data", wantFrom: "filter", wantText: "the filter own message", wantKind: "rewritten"},
		{name: "the filter drops the data", filter: "filter-strip-data", wantFrom: "alice", wantText: "the structured message"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, sink, _, _ := filterFeedSession(t, "chat", map[string]any{
				"command": oneRecordFeed(t, `{"text": "the structured message", "from": "alice", "data": {"kind": "note", "n": 3}}`),
				"on_idle": "wake",
				"filter":  map[string]any{"command": filterCommand(t, c.filter)},
			})
			waitUntil(t, "the filter's record to be queued", func() bool {
				return len(queuedRecords(sink)) == 1
			})
			queued := queuedRecords(sink)
			if len(queued) != 1 {
				t.Fatalf("the session queued %d records, want the one", len(queued))
			}
			if queued[0].Text != `<feed name="chat" from="`+c.wantFrom+`">`+c.wantText+`</feed>` {
				t.Errorf("the record is %q, want the one from %s", queued[0].Text, c.wantFrom)
			}
			kind, _ := dataOf(t, queued[0].Data)
			if kind != c.wantKind {
				t.Errorf("the delivered data is %q, want kind %q", queued[0].Data, c.wantKind)
			}
		})
	}
}

// TestAProducersBadDataFailsTheAttemptUnfiltered covers the split between
// the two faults: a source record whose data is not an object is the feed's
// own protocol failure, so the attempt fails and the restart policy applies.
// It is not a command filter's fault: the filter never ran, nothing is
// suspended, and no fault report reaches the model.
func TestAProducersBadDataFailsTheAttemptUnfiltered(t *testing.T) {
	_, _, sink, _, _ := filterFeedSession(t, "chat", map[string]any{
		"command": feedCommand(t, "bad-data"),
		"on_idle": "wake",
		"filter":  map[string]any{"command": filterCommand(t, "filter-echo")},
	})
	waitUntil(t, "the attempt to end", func() bool {
		return len(feedEndsOf(sink)) == 1
	})
	ends := feedEndsOf(sink)
	if len(ends) != 1 || ends[0].Outcome != core.FeedFailed {
		t.Fatalf("the attempts ended %+v, want one failed attempt", ends)
	}
	if !strings.Contains(ends[0].Error, "data that is not an object") {
		t.Errorf("the attempt's error is %q, want it to name the data", ends[0].Error)
	}
	// The record before the failure was delivered, and nothing after it
	// was: the failure ends the attempt the way any protocol failure does.
	// No fault report names a suspension, because the failure is the
	// feed's protocol, not the filter's.
	queued := queuedRecords(sink)
	if len(queued) != 1 || queued[0].Text != `<feed name="chat">the message before the failure</feed>` {
		t.Fatalf("the session queued %+v, want only the record before the failure", queued)
	}
	if msg := deliveredFeedMessage(sink); msg != nil && strings.Contains(msg.Content[0].Text, `fault="`) {
		t.Errorf("the fault report %q names a filter fault", msg.Content[0].Text)
	}
}
