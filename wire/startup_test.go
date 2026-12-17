package wire_test

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

type discoveringFactory struct {
	*testFactory
	started, release chan struct{}
	capture          chan struct{}
}

func (f *discoveringFactory) RefreshStartupModels() func(context.Context) (bool, error) {
	if f.capture != nil {
		<-f.capture
	}
	return f.refresh
}

func (f *discoveringFactory) refresh(ctx context.Context) (bool, error) {
	close(f.started)
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-f.release:
		return true, nil
	}
}

func TestInitializeWaitsForDiscoveryRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &discoveringFactory{&testFactory{}, make(chan struct{}), make(chan struct{}), make(chan struct{})}
		h := newHarnessServed(t, f, f.testFactory, wire.Bounds{}, nil, nil, nil)
		response := h.callAsync(protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersions: []int{protocol.Version}})
		synctest.Wait()
		arrivals := h.arrivalOrder()
		close(f.capture)
		if len(arrivals) != 0 {
			t.Fatal("client could read the catalog before registering for changes")
		}
		if r := <-response; r.Error != nil {
			t.Fatal(r.Error)
		}
	})
}

func TestStartupDiscoveryLeavesCatalogReadable(t *testing.T) {
	f := &discoveringFactory{&testFactory{}, make(chan struct{}), make(chan struct{}), nil}
	host := newFakeHost()
	h := newHarnessServed(t, f, f.testFactory, wire.Bounds{}, nil, nil, host.build)
	defer h.stop()
	h.initializeWithCaps(viewCaps)
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not start")
	}
	if _, err := h.call(protocol.MethodModelsList, protocol.ModelsParams{}); err != nil {
		t.Fatal(err)
	}
	close(f.release)
	select {
	case evt := <-h.events:
		if !slices.Contains(host.recorded(), "catalog_refreshed") {
			t.Fatal("the view host missed the catalog refresh")
		}
		arrivals := h.arrivalOrder()
		if arrivals[len(arrivals)-1].method != "models/changed" || evt.Fields == nil || len(evt.Fields) != 0 {
			t.Fatalf("unexpected notification: %v, params %v", arrivals, evt.Fields)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no catalog notification")
	}
}
