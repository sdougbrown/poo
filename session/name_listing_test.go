package session

import (
	"context"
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
