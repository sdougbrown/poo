package wire

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestReadFailureStopsTheWriter(t *testing.T) {
	s := newServer(Options{})
	err := s.run(func() ([]byte, error) { return nil, io.ErrUnexpectedEOF }, func([]byte) error {
		return nil
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("wire returned %v, want read failure", err)
	}
	t.Cleanup(s.out.close)
	select {
	case <-s.writerDone:
	case <-time.After(time.Second):
		t.Fatal("writer remained blocked after the transport failed")
	}
}

func TestReadFailureDiscardsQueuedOutput(t *testing.T) {
	s := newServer(Options{})
	if err := s.out.push([]byte("in flight\n"), []byte("queued\n")); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	queuedWrite := make(chan struct{}, 1)
	err := s.run(func() ([]byte, error) {
		select {
		case <-started:
			return nil, io.ErrUnexpectedEOF
		case <-time.After(time.Second):
			return nil, errors.New("writer did not start")
		}
	}, func(line []byte) error {
		if string(line) == "in flight\n" {
			close(started)
			<-release
		} else {
			queuedWrite <- struct{}{}
		}
		return nil
	})
	close(release)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("wire returned %v, want read failure", err)
	}
	t.Cleanup(s.out.close)
	select {
	case <-s.writerDone:
	case <-time.After(time.Second):
		t.Fatal("writer remained blocked after the transport failed")
	}
	select {
	case <-queuedWrite:
		t.Fatal("writer drained queued output after the transport failed")
	default:
	}
}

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
