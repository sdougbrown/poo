package wire_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

type discoveringFactory struct {
	*testFactory
	started, release chan struct{}
}

func (f *discoveringFactory) RefreshStartupModels() func(context.Context) (bool, error) {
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

func TestStartupDiscoveryLeavesCatalogReadable(t *testing.T) {
	f := &discoveringFactory{&testFactory{}, make(chan struct{}), make(chan struct{})}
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
