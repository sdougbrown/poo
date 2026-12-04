package wire

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// line returns a queue line of n bytes, newline included.
func line(n int) []byte {
	return append(bytes.Repeat([]byte("x"), n-1), '\n')
}

// TestAQueuedViewLineIsEvictedForALargerReliableLine covers byte pressure: a
// reliable line that fits only once the view line goes evicts it, and the
// eviction is reported so the view can be resent.
func TestAQueuedViewLineIsEvictedForALargerReliableLine(t *testing.T) {
	o := newOutput(10, 100)
	evicted := 0
	if ok, _ := o.pushHint(hintKey{entry: &session{id: "s1"}, kind: hintView}, line(40), func() { evicted++ }); !ok {
		t.Fatal("the view line was refused by an empty queue")
	}
	if err := o.push(line(70)); err != nil {
		t.Fatalf("the reliable line failed: %v", err)
	}
	if evicted != 1 || o.count != 1 || o.bytes != 70 {
		t.Errorf("after the push: %d evicted, %d lines, %d bytes; want 1, 1, 70", evicted, o.count, o.bytes)
	}
}

// TestReliableLinesEvictViewLinesOldestFirstAndNeverFail covers a burst of
// small reliable lines into a queue the view lines of several sessions fill:
// every reliable line goes in, the oldest view line goes first, and only a
// queue full of reliable lines overflows.
func TestReliableLinesEvictViewLinesOldestFirstAndNeverFail(t *testing.T) {
	o := newOutput(4, 1<<20)
	var evicted []string
	for _, id := range []string{"a", "b", "c"} {
		key := hintKey{entry: &session{id: id}, kind: hintView}
		if ok, _ := o.pushHint(key, line(20), func() { evicted = append(evicted, id) }); !ok {
			t.Fatalf("the view line for %s was refused", id)
		}
	}
	for i := 0; i < 4; i++ {
		if err := o.push(line(10)); err != nil {
			t.Fatalf("reliable line %d failed with view lines queued: %v", i, err)
		}
	}
	if got := strings.Join(evicted, ""); got != "abc" {
		t.Errorf("the view lines were evicted in the order %q, want abc", got)
	}
	if err := o.push(line(10)); !errors.Is(err, errOutputOverflow) {
		t.Errorf("a reliable line into a queue of reliable lines: %v, want the overflow", err)
	}
}

// TestAHintAndAViewLineCoexistForOneOpening covers the two hint kinds of one
// session opening: each holds its own place in the queue, and a newer one of
// either kind replaces only its own.
func TestAHintAndAViewLineCoexistForOneOpening(t *testing.T) {
	o := newOutput(10, 1000)
	entry := &session{id: "s1"}
	live := hintKey{entry: entry, kind: hintLiveState}
	view := hintKey{entry: entry, kind: hintView}
	for _, push := range []struct {
		key  hintKey
		text string
	}{{live, "live1\n"}, {view, "view1\n"}, {live, "live2\n"}, {view, "view2\n"}} {
		if ok, _ := o.pushHint(push.key, []byte(push.text), nil); !ok {
			t.Fatalf("%q was refused", push.text)
		}
	}
	if o.count != 2 {
		t.Fatalf("the queue holds %d lines, want one of each kind", o.count)
	}
	o.close()
	var got []string
	for {
		next, ok := o.pop()
		if !ok {
			break
		}
		got = append(got, string(next))
	}
	if strings.Join(got, "") != "live2\nview2\n" {
		t.Errorf("the queue held %q, want the newer of each kind in its own place", got)
	}
}
