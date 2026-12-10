package core

import "testing"

// TestTheHandlesNumberInCallOrder covers the handle format the client's
// newest rule reads: handles number r<n>, session-monotonic, so the client
// ordering (client.NewestHandle: length first, then the name) is the call
// order itself. A change to the format here or to the rule there fails the
// pair of tests together.
func TestTheHandlesNumberInCallOrder(t *testing.T) {
	var s Session
	handles := make([]string, 12)
	for i := range handles {
		handles[i] = s.nextHandle()
	}
	if handles[0] != "r1" || handles[11] != "r12" {
		t.Fatalf("the handles number %q..%q, want r1..r12", handles[0], handles[11])
	}
}
