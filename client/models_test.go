package client

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// feedModelsChanged feeds one models/changed notification with the empty
// params the server sends.
func feedModelsChanged(h *wireHarness) {
	h.feed(`{"jsonrpc":"2.0","method":"models/changed","params":{}}`)
}

// takeModelsWake fails unless a catalog wake is waiting.
func takeModelsWake(t *testing.T, conn *Conn) {
	t.Helper()
	select {
	case <-conn.ModelsReady():
	case <-time.After(5 * time.Second):
		t.Fatal("the models/changed notification woke no catalog reader")
	}
}

// TestAModelsChangedNotificationWakesACatalogReader covers the notification's
// only job: the server says the catalog the client holds is not current, and
// the connection hands its consumer a wake. The second half is the reader a
// client runs while its own read is in flight: the notification lands with no
// consumer waiting, and the next pull still finds it.
func TestAModelsChangedNotificationWakesACatalogReader(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	feedModelsChanged(h)
	takeModelsWake(t, conn)

	feedModelsChanged(h)
	takeModelsWake(t, conn)
}

// TestAModelsChangedNotificationNeedsNoParams covers the notification's
// payload: it carries no catalog, and a server that sends none at all says the
// same thing.
func TestAModelsChangedNotificationNeedsNoParams(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	h.feed(`{"jsonrpc":"2.0","method":"models/changed"}`)
	takeModelsWake(t, conn)
}

// TestAModelsChangedBurstLeavesOneWake covers the coalescing: one wake already
// pending says as much as a second, so a burst never queues a backlog the
// consumer has to drain.
func TestAModelsChangedBurstLeavesOneWake(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	for range 3 {
		feedModelsChanged(h)
	}
	settle(t, h, conn)
	takeModelsWake(t, conn)
	select {
	case <-conn.ModelsReady():
		t.Error("a burst left a second wake pending")
	default:
	}
}

// TestTheModelsWakeClosesWithTheConnection covers a consumer waiting on the
// wake when the server leaves: the channel closes, so the wait ends instead of
// blocking on a connection that will never notify again.
func TestTheModelsWakeClosesWithTheConnection(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	h.stdout.Close()
	go h.drain()
	<-conn.Done()

	select {
	case _, ok := <-conn.ModelsReady():
		if ok {
			t.Error("the wake carried a value after the server left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the models wake stayed open after the server left")
	}
}

// TestAReadNeverAsksTheEndpointsToProbe covers the read's shape: the client's
// listing is a plain models/list, because the catalog the server announced was
// replaced by the server's own probe.
func TestAReadNeverAsksTheEndpointsToProbe(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	answered := make(chan protocol.ModelsParams, 1)
	go func() {
		var req struct {
			ID     int                   `json:"id"`
			Method string                `json:"method"`
			Params protocol.ModelsParams `json:"params"`
		}
		if err := json.Unmarshal([]byte(h.taken()), &req); err != nil {
			t.Errorf("the read did not decode: %v", err)
			answered <- protocol.ModelsParams{}
			return
		}
		if req.Method != protocol.MethodModelsList {
			t.Errorf("the read went out as %q, want %s", req.Method, protocol.MethodModelsList)
		}
		answered <- req.Params
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"models":[{"name":"fresh"}]}}`, req.ID))
	}()

	result, err := conn.ReadModels(context.Background())
	if err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	if params := <-answered; params.Refresh {
		t.Error("the read asked the endpoints to probe again")
	}
	if len(result.Models) != 1 || result.Models[0].Name != "fresh" {
		t.Errorf("the read returned %+v, want the server's listing", result.Models)
	}
}

// TestAReadSpendsThePendingWake covers the announcement a read covers: a change
// the server announced before the read started is answered by that read, so the
// wake does not make the reader ask a second time.
func TestAReadSpendsThePendingWake(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	feedModelsChanged(h)
	settle(t, h, conn)

	go func() {
		h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"result":{"models":[]}}`)
	}()
	if _, err := conn.ReadModels(context.Background()); err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	select {
	case <-conn.ModelsReady():
		t.Error("the read left its wake behind")
	default:
	}
}

// TestAChangeDuringTheReadLeavesAWake covers the read the server outran: a
// change announced while the read is in flight is not covered by the answer
// that went out before it, so it leaves a wake the caller reads on.
func TestAChangeDuringTheReadLeavesAWake(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	feedModelsChanged(h)
	settle(t, h, conn)
	go func() {
		var req struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal([]byte(h.taken()), &req); err != nil {
			t.Errorf("the read did not decode: %v", err)
			return
		}
		// The change the answer going out cannot carry.
		feedModelsChanged(h)
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"models":[]}}`, req.ID))
	}()

	if _, err := conn.ReadModels(context.Background()); err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	takeModelsWake(t, conn)
}
