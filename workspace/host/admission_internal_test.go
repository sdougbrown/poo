package host

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

// TestAdmissionDigestBudgetBounded checks that admission cancellation
// evidence is capped and stores only fixed-size digests: the map key type
// makes retaining a raw call id impossible.
func TestAdmissionDigestBudgetBounded(t *testing.T) {
	h := &Host{}
	ticket := h.beginAdmission()
	h.callMu.Lock()
	for i := range 5000 {
		h.recordCancelledAdmissionLocked(sha256.Sum256([]byte(fmt.Sprintf("call-%d", i))))
	}
	if got := len(h.admissionLatest); got != callAdmissionDigestCap {
		h.callMu.Unlock()
		t.Fatalf("admission digest entries = %d, want %d", got, callAdmissionDigestCap)
	}
	for key := range h.admissionLatest {
		if len(key) != sha256.Size {
			h.callMu.Unlock()
			t.Fatalf("admission digest key length = %d, want %d", len(key), sha256.Size)
		}
	}
	before := len(h.admissionLatest)
	existing := sha256.Sum256([]byte(fmt.Sprintf("call-%d", 4999)))
	h.recordCancelledAdmissionLocked(existing)
	if got := len(h.admissionLatest); got != before {
		h.callMu.Unlock()
		t.Fatalf("refreshing a digest changed the entry count from %d to %d", before, got)
	}
	h.callMu.Unlock()

	ticket.release()
	if h.unresolved != 0 || h.admissionLatest != nil || h.admissionLostThrough != 0 {
		t.Fatalf("released ticket left unresolved=%d latest=%v lost=%d", h.unresolved, h.admissionLatest, h.admissionLostThrough)
	}
}
