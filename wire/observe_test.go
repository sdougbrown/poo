package wire_test

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire"
)

func TestObserverSurvivesQuietFleetButExpiresSilentConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, reader := net.Pipe()
		defer server.Close()
		defer reader.Close()
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go wire.NewFleet().Observe(ctx, server)

		observer := client.NewObserver(reader)
		if rows, err := observer.Next(); err != nil || len(rows) != 0 {
			t.Fatalf("initial snapshot: %v, %v", rows, err)
		}
		result := make(chan error, 1)
		go func() {
			_, err := observer.Next()
			result <- err
		}()
		// Advance virtual time past two expiry windows, then stall the server
		// just after its tenth heartbeat without closing the connection.
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		stalled := time.Now()
		stop()
		select {
		case err := <-result:
			if elapsed := time.Since(stalled); !errors.Is(err, os.ErrDeadlineExceeded) || elapsed != 2*time.Minute {
				t.Fatalf("Next returned %v after %v of silence", err, elapsed)
			}
		case <-time.After(3 * time.Minute):
			t.Fatal("stalled connection retained its roster")
		}
	})
}
