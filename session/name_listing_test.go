package session

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// namedRecord returns a session.named record for a test.
func namedRecord(name string) *core.SessionNamedRecord {
	return &core.SessionNamedRecord{
		RecordMeta: core.NewRecordMeta("session.named"),
		Name:       name,
		NamedAt:    "2026-10-20T00:00:01Z",
	}
}

// TestAListingCarriesTheLatestSessionName covers the JSONL store's
// projection: the listing holds the name the latest record set, and an
// empty record clears it.
func TestAListingCarriesTheLatestSessionName(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, name := range []string{"first", "second"} {
		if err := store.Append(ctx, namedRecord(name)); err != nil {
			t.Fatalf("appending the name %q: %v", name, err)
		}
	}
	listings, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(listings) != 1 || listings[0].Name != "second" {
		t.Fatalf("the listing is %+v, want one session named second", listings)
	}

	if err := store.Append(ctx, namedRecord("")); err != nil {
		t.Fatalf("clearing the name: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if listings[0].Name != "" {
		t.Errorf("the cleared session is listed as %q, want no name", listings[0].Name)
	}
}

// TestHibernatedSessionListingProjectsStateAndWakes covers the lifecycle
// projection: the file scan and the record-based projection report the
// latest lifecycle state, the exact wakes, and whether the log is closed.
func TestHibernatedSessionListingProjectsStateAndWakes(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	listings, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(listings) != 1 {
		t.Fatalf("the store lists %d sessions, want 1", len(listings))
	}
	if got := listings[0]; got.Hibernated || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the open session is projected as %+v", got)
	}

	wakes := testWakes()
	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got := listings[0]
	if !got.Hibernated || got.Closed() {
		t.Errorf("the hibernated session is projected as %+v", got)
	}
	if !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the wakes are %+v, want %+v", got.Wakes, wakes)
	}
	// The record-based projection agrees with the file scan.
	meta, err := MetadataOf(dir, "s1")
	if err != nil {
		t.Fatalf("reading the header: %v", err)
	}
	projected := Projection{}.Summarize(meta, logRecords(t, filepath.Join(dir, "s1.jsonl")))
	if !projected.Hibernated || projected.Closed() || !reflect.DeepEqual(projected.Wakes, wakes) {
		t.Errorf("the record-based projection is %+v, want hibernated with %+v", projected, wakes)
	}

	if err := store.Append(ctx, wokenRecord()); err != nil {
		t.Fatalf("appending the wake: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.Hibernated || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the woken session is projected as %+v", got)
	}

	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the second hibernation: %v", err)
	}
	if err := store.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("appending the close: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.Hibernated || !got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the closed session is projected as %+v", got)
	}
}
