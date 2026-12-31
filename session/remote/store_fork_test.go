package remote

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/sqlite"
)

func TestForkAndDiscardMapToTheService(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	createSession(t, a, "s1")
	if err := a.Append(ctx, runStarted("first")); err != nil {
		t.Fatalf("Append run.started: %v", err)
	}
	if err := a.Append(ctx, runSettled("first")); err != nil {
		t.Fatalf("Append run.settled: %v", err)
	}
	before := serviceRecords(t, env.svc, "s1")
	build := core.BuildInfo{Name: "fork-test"}
	forked, err := a.Fork(ctx, "s1", 0, build)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forked.SessionID == "" || forked.SessionID == "s1" {
		t.Fatalf("fork id = %q, want a new session id", forked.SessionID)
	}
	wantCut := int64(3)
	if forked.Lineage == nil || forked.Lineage.SessionID != "s1" || forked.Lineage.Seq != wantCut {
		t.Fatalf("fork lineage = %+v, want s1 at %d", forked.Lineage, wantCut)
	}
	if forked.Build != build {
		t.Fatalf("fork build = %+v, want %+v", forked.Build, build)
	}
	forkStored := serviceRecords(t, env.svc, forked.SessionID)
	if len(forkStored) != len(before) {
		t.Fatalf("the fork holds %d records, want %d", len(forkStored), len(before))
	}
	if after := serviceRecords(t, env.svc, "s1"); len(after) != len(before) {
		t.Fatalf("the source changed: %d records, want %d", len(after), len(before))
	}

	// A cut that leaves a run open is refused with fork_cut.
	createSession(t, a, "s2")
	if err := a.Append(ctx, runStarted("open")); err != nil {
		t.Fatalf("Append run.started: %v", err)
	}
	if _, err := a.Fork(ctx, "s2", 0, build); !errors.Is(err, &session.Error{Code: session.CodeForkCut}) {
		t.Fatalf("Fork of an open run error = %v, want fork cut", err)
	}
	if _, err := a.Fork(ctx, "s2", 2, build); !errors.Is(err, &session.Error{Code: session.CodeForkCut}) {
		t.Fatalf("Fork inside an open run error = %v, want fork cut", err)
	}

	if err := a.Discard(ctx, forked.SessionID); err != nil {
		t.Fatalf("Discard of an unleased fork: %v", err)
	}
	if _, err := a.Metadata(ctx, forked.SessionID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("Metadata of the discarded fork error = %v, want not found", err)
	}

	// A live-leased session is refused with session_locked.
	holder := env.newStore(t)
	if _, err := holder.Load(ctx, "s1"); err != nil {
		t.Fatalf("holder Load: %v", err)
	}
	if err := a.Discard(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Discard of a live-leased session error = %v, want session locked", err)
	}
	if err := holder.Close(); err != nil {
		t.Fatalf("holder Close: %v", err)
	}

	// Discarding a session that does not exist matches the SQLite store.
	sqliteStore, err := sqlite.New(filepath.Join(t.TempDir(), "compare.db"))
	if err != nil {
		t.Fatalf("opening the comparison sqlite store: %v", err)
	}
	defer sqliteStore.Close()
	sqlErr := sqliteStore.Discard(ctx, "missing")
	remoteErr := a.Discard(ctx, "missing")
	if (sqlErr == nil) != (remoteErr == nil) || errors.Is(sqlErr, session.ErrSessionNotFound) != errors.Is(remoteErr, session.ErrSessionNotFound) {
		t.Fatalf("Discard of a missing session: sqlite = %v, remote = %v, want the same outcome", sqlErr, remoteErr)
	}

	if err := a.Discard(ctx, "s1"); err != nil {
		t.Fatalf("Discard after the lease release: %v", err)
	}
	if _, err := a.Metadata(ctx, "s1"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("Metadata of the discarded session error = %v, want not found", err)
	}
}
