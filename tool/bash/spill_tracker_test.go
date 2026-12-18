package bash

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSpillTrackerBoundsClosedSessions(t *testing.T) {
	var st spillTracker
	for i := range maxClosedSessions + 10 {
		if err := st.closeSession(fmt.Sprintf("s-%d", i)); err != nil {
			t.Fatalf("closing session %d: %v", i, err)
		}
	}
	if len(st.closed) != maxClosedSessions || len(st.closedOrder) != maxClosedSessions {
		t.Fatalf("closed tracking grew past cap: map=%d order=%d cap=%d", len(st.closed), len(st.closedOrder), maxClosedSessions)
	}
	if st.closed["s-0"] {
		t.Errorf("oldest closed session s-0 was not evicted")
	}
	newest := fmt.Sprintf("s-%d", maxClosedSessions+9)
	if !st.closed[newest] {
		t.Errorf("newest closed session %s missing from guard set", newest)
	}

	latePath := filepath.Join(t.TempDir(), "late.out")
	if err := os.WriteFile(latePath, []byte("late"), 0600); err != nil {
		t.Fatalf("creating late spill file: %v", err)
	}
	st.record(newest, latePath, 4, defaultSpillMaxFiles, defaultSpillMaxBytes)
	if _, err := os.Stat(latePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("late spill for retained closed session %s was not removed: %v", newest, err)
	}

	if err := st.closeAll(); err != nil {
		t.Fatalf("closeAll: %v", err)
	}
	if len(st.closed) != 0 || len(st.closedOrder) != 0 || len(st.sessions) != 0 {
		t.Errorf("closeAll left tracker state behind: closed=%d order=%d sessions=%d", len(st.closed), len(st.closedOrder), len(st.sessions))
	}
}
