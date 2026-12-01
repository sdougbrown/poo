package support

import (
	"io"
	"strings"
	"testing"
	"time"
)

// TestAMarkedBoundStillFires covers the bound after a mark moved it: the
// stream that carried an event and then nothing more still fails. The pause
// puts the mark inside the first bound, so the firing is the restarted one.
func TestAMarkedBoundStillFires(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	body, progress := newProgressReader(pr, time.Second)
	defer body.Close()

	time.Sleep(100 * time.Millisecond)
	progress.Mark()

	failed := make(chan error, 1)
	go func() {
		_, err := body.Read(make([]byte, 1))
		failed <- err
	}()
	select {
	case err := <-failed:
		if err == nil || !strings.Contains(err.Error(), "stream progress timeout") {
			t.Fatalf("the read failed with %v, want the progress timeout", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the bound did not fire after a mark")
	}
}
