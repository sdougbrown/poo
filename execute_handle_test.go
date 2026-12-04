package poo

import "testing"

// TestTheHandlesOrderNewestLastNumbered covers the handle format and the
// newest rule together, so a change to either fails here: handles number in
// call order, and the newest of a set is the one with the greatest number —
// length first, then lexicographic, so r10 sorts past r9.
func TestTheHandlesOrderNewestLastNumbered(t *testing.T) {
	var s Session
	handles := make([]string, 12)
	for i := range handles {
		handles[i] = s.nextHandle()
	}
	if handles[0] != "r1" || handles[11] != "r12" {
		t.Fatalf("the handles number %q..%q, want r1..r12", handles[0], handles[11])
	}
	if got := NewestHandle(handles[:5]); got != "r5" {
		t.Errorf("NewestHandle of the first five is %q, want r5", got)
	}
	if got := NewestHandle(handles); got != "r12" {
		t.Errorf("NewestHandle of all twelve is %q, want r12", got)
	}
	if got := NewestHandle([]string{"r2", "r10", "r1"}); got != "r10" {
		t.Errorf("NewestHandle of r2, r10, r1 is %q, want r10", got)
	}
	if got := NewestHandle(nil); got != "" {
		t.Errorf("NewestHandle of none is %q, want empty", got)
	}
}
