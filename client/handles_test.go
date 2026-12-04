package client

import "testing"

// TestTheHandlesOrderNewestLastNumbered covers the newest rule the routed
// background pick reads: handles number in call order (the core's r<n>,
// pinned by the core's own test), so the newest is the longest and, among
// equals, the greatest — r10 sorts past r9.
func TestTheHandlesOrderNewestLastNumbered(t *testing.T) {
	if got := NewestHandle([]string{"r1", "r2", "r3", "r4", "r5"}); got != "r5" {
		t.Errorf("NewestHandle of r1 through r5 is %q, want r5", got)
	}
	if got := NewestHandle([]string{"r2", "r10", "r1"}); got != "r10" {
		t.Errorf("NewestHandle of r2, r10, r1 is %q, want r10", got)
	}
	if got := NewestHandle(nil); got != "" {
		t.Errorf("NewestHandle of none is %q, want empty", got)
	}
}
