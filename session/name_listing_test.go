package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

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
// latest lifecycle state, the exact wakes, and the public state an
// ordinary, restored, closed or reopened log shows.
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
	if got := listings[0]; got.State != StateActive || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the ordinary session is projected as %+v, want active with no wakes", got)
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
	if got.State != StateHibernated || got.Closed() {
		t.Errorf("the hibernated session is projected as %+v, want hibernated", got)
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
	if projected.State != StateHibernated || projected.Closed() || !reflect.DeepEqual(projected.Wakes, wakes) {
		t.Errorf("the record-based projection is %+v, want hibernated with %+v", projected, wakes)
	}
	// An intervening ordinary record does not change the classification.
	if err := store.Append(ctx, namedRecord("named while hibernated")); err != nil {
		t.Fatalf("appending the name: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if got := listings[0]; got.State != StateHibernated || !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the hibernated session after a named record is %+v, want hibernated with %+v", got, wakes)
	}

	if err := store.Append(ctx, restoredRecord()); err != nil {
		t.Fatalf("appending the restore: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != StateActive || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the restored session is projected as %+v, want active with no wakes", got)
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
	if got.State != StateClosed || !got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the closed session is projected as %+v, want closed with no wakes", got)
	}

	if err := store.Append(ctx, reopenedRecord()); err != nil {
		t.Fatalf("appending the reopen: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != StateActive || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the reopened session is projected as %+v, want active with no wakes", got)
	}

	// A hibernation after a reopen projects hibernated again with its wakes.
	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the third hibernation: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != StateHibernated || !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the re-hibernated session is projected as %+v, want hibernated with %+v", got, wakes)
	}
}

// TestListingRoundTripsLifecycleStateThroughJSON covers a listing carried
// over the wire. encoding/json keeps the public state, the wakes and the
// exported field names, and Closed() answers from the decoded state.
func TestListingRoundTripsLifecycleStateThroughJSON(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	wakes := testWakes()
	sessionAt(t, dir, "inactive", pruneNow.Add(-time.Hour))
	hibernatedSessionAt(t, dir, "hibernated", pruneNow.Add(-time.Hour), wakes, false)
	hibernatedSessionAt(t, dir, "closed", pruneNow.Add(-time.Hour), wakes, true)

	listings, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(listings) != 3 {
		t.Fatalf("the store lists %d sessions, want 3", len(listings))
	}
	want := map[string]string{
		"inactive":   StateActive,
		"hibernated": StateHibernated,
		"closed":     StateClosed,
	}
	for _, listing := range listings {
		expect, ok := want[listing.ID]
		if !ok {
			t.Fatalf("unexpected listing %q", listing.ID)
		}
		if listing.State != expect {
			t.Fatalf("the store listing %q has state %q, want %q", listing.ID, listing.State, expect)
		}
		raw, err := json.Marshal(listing)
		if err != nil {
			t.Fatalf("encoding the listing %q: %v", listing.ID, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("decoding the listing %q fields: %v", listing.ID, err)
		}
		for _, name := range []string{"ID", "WorkingDir", "LastActivity", "state", "Wakes"} {
			if _, ok := fields[name]; !ok {
				t.Errorf("the listing %q has no %q field: %s", listing.ID, name, raw)
			}
		}
		var state string
		if err := json.Unmarshal(fields["state"], &state); err != nil {
			t.Fatalf("decoding the listing %q state: %v", listing.ID, err)
		}
		if state != expect {
			t.Errorf("the listing %q serialized state is %q, want %q: %s", listing.ID, state, expect, raw)
		}
		if _, ok := fields["closed"]; ok {
			t.Errorf("the listing %q carries a closed discriminator: %s", listing.ID, raw)
		}
		if _, ok := fields["Hibernated"]; ok {
			t.Errorf("the listing %q carries a Hibernated field: %s", listing.ID, raw)
		}

		var got Listing
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("decoding the listing %q: %v", listing.ID, err)
		}
		if got.State != expect {
			t.Errorf("the round-tripped listing %q has state %q, want %q", listing.ID, got.State, expect)
		}
		if got.Closed() != (expect == StateClosed) {
			t.Errorf("the round-tripped listing %q has Closed()=%t, want %t", listing.ID, got.Closed(), expect == StateClosed)
		}
		if got.Locked != listing.Locked {
			t.Errorf("the round-tripped listing %q has Locked=%t, want %t", listing.ID, got.Locked, listing.Locked)
		}
		if !reflect.DeepEqual(got.Wakes, listing.Wakes) {
			t.Errorf("the round-tripped listing %q has wakes %+v, want %+v", listing.ID, got.Wakes, listing.Wakes)
		}
		if got.ID != listing.ID || got.WorkingDir != listing.WorkingDir || !got.LastActivity.Equal(listing.LastActivity) {
			t.Errorf("the round-tripped listing %q is %+v, want %+v", listing.ID, got, listing)
		}
	}
}
