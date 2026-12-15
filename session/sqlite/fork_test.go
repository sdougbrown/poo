package sqlite

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

func appendRun(t *testing.T, s *Store, id string) int64 {
	t.Helper()
	end := runSettled(id)
	for _, rec := range []core.Record{runStarted(id), end} {
		if err := s.Append(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	return end.Meta().Seq
}

func TestForkCopiesSettledHistoryAndKeepsLineageOnReload(t *testing.T) {
	ctx := context.Background()
	path, source := newTestStore(t)
	created := createdRecord("s1")
	created.Mode = string(session.ModeDurable)
	if _, err := source.Create(ctx, created); err != nil {
		t.Fatal(err)
	}
	cut := appendRun(t, source, "first")
	before, err := source.ReadRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	appendRun(t, source, "later")
	build := core.BuildInfo{Name: "fork-test"}
	fork, err := source.Fork(ctx, "s1", cut, build)
	if err != nil {
		t.Fatal(err)
	}
	if fork.SessionID == "" || fork.SessionID == "s1" {
		t.Fatalf("fork id %q", fork.SessionID)
	}
	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	want := core.SessionLineage{SessionID: "s1", Seq: cut}
	for _, meta := range []session.Metadata{fork, loaded.Metadata, session.MetadataOfRecord(loaded.Records[0].(*core.SessionCreatedRecord))} {
		if meta.SessionID != fork.SessionID || meta.Build != build || meta.Lineage == nil || *meta.Lineage != want || meta.CreatedAt.IsZero() || meta.CreatedAt.Equal(session.MetadataOfRecord(created).CreatedAt) {
			t.Fatalf("fork header: %+v", meta)
		}
	}
	if !reflect.DeepEqual(before[1:], loaded.Records[1:]) {
		t.Fatalf("fork history: %+v, want %+v", loaded.Records, before)
	}
	appendRun(t, source, "source")
	appendRun(t, branch, "branch")
	for store, id := range map[*Store]string{source: "source", branch: "branch"} {
		recs, err := store.ReadRecords(ctx)
		if err != nil {
			t.Fatal(err)
		}
		last := recs[len(recs)-1].(*core.RunSettledRecord)
		if last.RunID != id || last.Meta().Seq != int64(len(recs)) || (store == source && len(recs) != 7) || (store == branch && len(recs) != 5) {
			t.Fatalf("%s history: %+v", id, recs)
		}
	}
}

func TestDiscardRefusesLiveFork(t *testing.T) {
	ctx := context.Background()
	path, source := newTestStore(t)
	if _, err := source.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatal(err)
	}
	appendRun(t, source, "first")
	fork, err := source.Fork(ctx, "s1", 0, core.BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	owner := newTestStoreAt(t, path)
	loaded, err := owner.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Discard(ctx, fork.SessionID); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("discard: %v, want session locked", err)
	}
	if got, err := owner.ReadRecords(ctx); err != nil || !reflect.DeepEqual(got, loaded.Records) {
		t.Fatalf("retained records: %v, %v", got, err)
	}
	appendRun(t, owner, "next")
}

func TestForkKeepsSnapshotAcrossConcurrentAppend(t *testing.T) {
	ctx := context.Background()
	path, source := newTestStore(t)
	if _, err := source.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatal(err)
	}
	cut := appendRun(t, source, "first")
	branch := newTestStoreAt(t, path)
	// Timestamping the new header gives the source a turn after the cut is chosen.
	var once sync.Once
	WithClock(func() time.Time { once.Do(func() { appendRun(t, source, "later") }); return time.Now() })(branch)
	fork, err := branch.Fork(ctx, "s1", 0, core.BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(loaded.Records)) != cut || fork.Lineage.Seq != cut {
		t.Fatalf("fork has %d records, lineage %+v, want cut %d", len(loaded.Records), fork.Lineage, cut)
	}
	if recs, err := source.ReadRecords(ctx); err != nil || int64(len(recs)) != cut+2 {
		t.Fatalf("source has %d records, %v", len(recs), err)
	}
}

func TestForkRefusesCutInsideRun(t *testing.T) {
	ctx := context.Background()
	_, s := newTestStore(t)
	if _, err := s.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatal(err)
	}
	cut := appendRun(t, s, "first") - 1
	_, err := s.Fork(ctx, "s1", cut, core.BuildInfo{})
	var failure *session.Error
	if !errors.As(err, &failure) || failure.Code != session.CodeForkCut {
		t.Fatalf("fork error: %v", err)
	}
	if list, err := s.List(ctx); err != nil || len(list) != 1 {
		t.Fatalf("sessions after refusal: %+v, %v", list, err)
	}
}
