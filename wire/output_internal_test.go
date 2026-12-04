package wire

import "testing"

// TestOutputPushHintRefusesInPlaceGrowthOverMaxBytes verifies that replacing
// a queued hint in place enforces maxBytes when the newer hint line is longer
// than the replaced one.
func TestOutputPushHintRefusesInPlaceGrowthOverMaxBytes(t *testing.T) {
	sess := hintKey{entry: &session{id: "s1"}}
	o := newOutput(100, 10)

	if ok, drained := o.pushHint(sess, []byte("123456789\n"), nil); !ok || drained != nil {
		t.Fatalf("initial pushHint = (%v, %v), want (true, nil)", ok, drained)
	}
	if o.bytes != 10 {
		t.Fatalf("queue bytes = %d, want 10", o.bytes)
	}

	// Growing the hint by 1 byte exceeds maxBytes (10) and must be refused
	// with a drain waiter rather than overflowing byte accounting.
	ok, drained := o.pushHint(sess, []byte("1234567890\n"), nil)
	if ok || drained == nil {
		t.Fatalf("oversized replacement pushHint = (%v, %v), want (false, non-nil drained)", ok, drained)
	}
	if o.bytes != 10 {
		t.Fatalf("queue bytes after refused growth = %d, want 10", o.bytes)
	}
}
