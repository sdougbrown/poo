package session

import (
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestLeaseHeartbeatSurvivesOpenReader(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		clk := &testClock{t: time.Now()}
		a, err := AcquireLease(dir, "s1", LeaseOptions{Now: clk.Now, HeartbeatInterval: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		reader, err := os.Open(a.path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		clk.Advance(time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.heartbeatTick()
		}()
		synctest.Wait()
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
		<-done
		if err := a.CheckHeld(); err != nil {
			t.Fatal(err)
		}
		state, err := readLease(a.path)
		if err != nil {
			t.Fatal(err)
		}
		if !state.HeartbeatAt.Equal(clk.Now()) {
			t.Fatalf("heartbeat at %v, want %v", state.HeartbeatAt, clk.Now())
		}
	})
}

func TestLeaseHeartbeatLosesLeaseWhenReaderStaysOpen(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		a, err := AcquireLease(dir, "s1", LeaseOptions{HeartbeatInterval: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		reader, err := os.Open(a.path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.heartbeatTick()
		}()
		select {
		case <-done:
			if err := a.CheckHeld(); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("CheckHeld() = %v, want ErrLeaseLost", err)
			}
		case <-time.After(time.Second):
			reader.Close()
			<-done
			t.Fatal("heartbeat did not give up while the lease file stayed open")
		}
	})
}
