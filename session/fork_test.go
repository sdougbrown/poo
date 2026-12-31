package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// testBuild is the binary the fork tests run as.
var testBuild = core.BuildInfo{Name: "poo-test", Version: "test"}

// appendRecords appends records to a store and returns their sequence
// numbers, as the store stamped them.
func appendRecords(t *testing.T, store *FileStore, recs ...core.Record) []int64 {
	t.Helper()
	seqs := make([]int64, 0, len(recs))
	for _, rec := range recs {
		if err := store.Append(context.Background(), rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
		seqs = append(seqs, rec.Meta().Seq)
	}
	return seqs
}

// oneRun returns the records of a run that settles after one turn.
func oneRun(runID, question string) []core.Record {
	msg := func(role core.Role, text, id string) core.Record {
		return &core.MessageRecord{
			RecordMeta: core.NewRecordMeta("message"),
			RunID:      runID,
			Turn:       1,
			Role:       role,
			Content:    []core.ContentBlock{{Kind: core.ContentText, Text: text}},
			MessageID:  id,
		}
	}
	return []core.Record{
		runStarted(runID),
		msg(core.RoleUser, question, ""),
		msg(core.RoleAssistant, "the answer", "m-"+runID),
		&core.RunSettledRecord{
			RecordMeta: core.NewRecordMeta("run.settled"),
			RunID:      runID,
			Reason:     core.ReasonFinished,
			Turns:      1,
			SettledAt:  "2026-10-20T00:00:01Z",
		},
	}
}

// recordedSession returns a store holding a session of two settled runs,
// and the sequence number each run settled at.
func recordedSession(t *testing.T) (string, *FileStore, []int64) {
	t.Helper()
	dir, store := newTestStore(t)
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	var settles []int64
	for _, run := range oneRun("r1", "the first question") {
		settles = append(settles, appendRecords(t, store, run)...)
	}
	for _, run := range oneRun("r2", "the second question") {
		settles = append(settles, appendRecords(t, store, run)...)
	}
	return dir, store, []int64{settles[3], settles[7]}
}

// TestAForkCopiesTheSessionUpToTheCut covers the copy. The fork's records
// are the source's up to the cut, its header names the source and the cut,
// and its history is the source's.
func TestAForkCopiesTheSessionUpToTheCut(t *testing.T) {
	dir, _, settles := recordedSession(t)
	cut := settles[0]

	forked, err := Fork(context.Background(), dir, "s1", cut, testBuild)
	if err != nil {
		t.Fatalf("forking: %v", err)
	}
	if forked.SessionID == "" || forked.SessionID == "s1" {
		t.Fatalf("the fork's id is %q, want a new one", forked.SessionID)
	}
	if forked.Lineage == nil {
		t.Fatal("the fork's header records no lineage")
	}
	if forked.Lineage.SessionID != "s1" || forked.Lineage.Seq != cut {
		t.Errorf("the lineage is %+v, want the source s1 at the cut %d", *forked.Lineage, cut)
	}
	// The fork is this binary's session: its header names the build that
	// forked it, not the source's.
	if forked.Build != testBuild {
		t.Errorf("the fork's build is %+v, want the forking binary's %+v", forked.Build, testBuild)
	}

	source := logRecords(t, filepath.Join(dir, "s1.jsonl"))
	forked2 := logRecords(t, filepath.Join(dir, forked.SessionID+".jsonl"))
	if len(forked2) != int(cut) {
		t.Fatalf("the fork holds %d records, want %d", len(forked2), cut)
	}
	header, ok := forked2[0].(*core.SessionCreatedRecord)
	if !ok || header.SessionID != forked.SessionID {
		t.Fatalf("the fork's header is %+v, want the session %q", forked2[0], forked.SessionID)
	}
	// Every copied record is the source's own: the same bytes, so the same
	// sequence number and timestamp.
	for i := 1; i < len(forked2); i++ {
		if !reflect.DeepEqual(forked2[i], source[i]) {
			t.Errorf("the record %d is %+v, want the source's %+v", i, forked2[i], source[i])
		}
	}
	// The history projection of the fork is the source's up to the cut.
	if got, want := core.ProjectHistory(forked2, 0, 0), core.ProjectHistory(source[:cut], 0, 0); !reflect.DeepEqual(got, want) {
		t.Errorf("the fork's history is %+v, want the source's %+v", got, want)
	}
}

// TestAForkLeavesTheSourceAlone covers the source: it is read without its
// authority, so a session the store holds open forks, and its file does
// not change.
func TestAForkLeavesTheSourceAlone(t *testing.T) {
	dir, _, settles := recordedSession(t)
	path := filepath.Join(dir, "s1.jsonl")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	// The store holds s1 open, and the fork still reads it.
	if _, err := Fork(context.Background(), dir, "s1", settles[0], testBuild); err != nil {
		t.Fatalf("forking a session the store holds open: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the fork changed the source's log")
	}
}

// TestAForkAndItsSourceAreIndependent covers the two sessions: each keeps
// its own records, and a write to one is not a write to the other.
func TestAForkAndItsSourceAreIndependent(t *testing.T) {
	dir, store, settles := recordedSession(t)
	ctx := context.Background()
	forked, err := Fork(ctx, dir, "s1", settles[1], testBuild)
	if err != nil {
		t.Fatalf("forking: %v", err)
	}
	forkPath := filepath.Join(dir, forked.SessionID+".jsonl")
	sourcePath := filepath.Join(dir, "s1.jsonl")
	forkBefore, err := os.ReadFile(forkPath)
	if err != nil {
		t.Fatalf("reading the fork: %v", err)
	}

	// The source takes another run.
	appendRecords(t, store, oneRun("r3", "a later question")...)
	forkAfter, err := os.ReadFile(forkPath)
	if err != nil {
		t.Fatalf("reading the fork: %v", err)
	}
	if !bytes.Equal(forkBefore, forkAfter) {
		t.Error("a run in the source changed the fork")
	}

	// And the fork takes one of its own.
	sourceBefore, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store: %v", err)
	}
	defer forkStore.Close()
	if _, err := forkStore.Load(ctx, forked.SessionID); err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	appendRecords(t, forkStore, oneRun("r4", "a question of the fork")...)
	sourceAfter, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}
	if !bytes.Equal(sourceBefore, sourceAfter) {
		t.Error("a run in the fork changed the source")
	}
}

// TestAForkKeepsItsLineageOnReload covers the reload: the lineage is in the
// session's header, so a store that opens the fork again reads it.
func TestAForkKeepsItsLineageOnReload(t *testing.T) {
	dir, _, settles := recordedSession(t)
	ctx := context.Background()
	forked, err := Fork(ctx, dir, "s1", settles[0], testBuild)
	if err != nil {
		t.Fatalf("forking: %v", err)
	}
	meta, err := MetadataOf(dir, forked.SessionID)
	if err != nil {
		t.Fatalf("reading the fork's header: %v", err)
	}
	if meta.Lineage == nil || *meta.Lineage != *forked.Lineage {
		t.Errorf("the reloaded lineage is %+v, want %+v", meta.Lineage, forked.Lineage)
	}

	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store: %v", err)
	}
	defer store.Close()
	loaded, err := store.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	if loaded.Metadata.Lineage == nil || *loaded.Metadata.Lineage != *forked.Lineage {
		t.Errorf("the loaded lineage is %+v, want %+v", loaded.Metadata.Lineage, forked.Lineage)
	}
}

// TestAForkInsideARunIsRefused covers the cut: a run that has not settled
// is not a boundary.
func TestAForkInsideARunIsRefused(t *testing.T) {
	dir, _, settles := recordedSession(t)
	// The second run's start is after the first run settled.
	_, err := Fork(context.Background(), dir, "s1", settles[0]+2, testBuild)
	code, ok := CodeOf(err)
	if !ok || code != CodeForkCut {
		t.Fatalf("the fork returned %v, want the %q code", err, CodeForkCut)
	}
}

// TestAForkAtAPendingAskIsRefused covers the ask: a call waiting for its
// answer is not a boundary either.
func TestAForkAtAPendingAskIsRefused(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	seqs := appendRecords(t, store,
		runStarted("r1"),
		&core.ToolCallRecord{
			RecordMeta: core.NewRecordMeta("tool.call"),
			RunID:      "r1",
			Turn:       1,
			Handle:     "r1",
			CallID:     "call-1",
			Tool:       "bash",
		},
		&core.PermissionAskedRecord{
			RecordMeta: core.NewRecordMeta("permission.asked"),
			RunID:      "r1",
			AskID:      "ask-1",
			Handle:     "r1",
			CallID:     "call-1",
			Tool:       "bash",
		},
	)
	_, err := Fork(ctx, dir, "s1", seqs[len(seqs)-1], testBuild)
	code, ok := CodeOf(err)
	if !ok || code != CodeForkCut {
		t.Fatalf("the fork returned %v, want the %q code", err, CodeForkCut)
	}
}

// TestAForkDefaultsToTheLastSettledRun covers the default cut: a session
// with a run in flight forks at its last settled turn.
func TestAForkDefaultsToTheLastSettledRun(t *testing.T) {
	dir, store, settles := recordedSession(t)
	appendRecords(t, store, runStarted("r3"))

	forked, err := Fork(context.Background(), dir, "s1", 0, testBuild)
	if err != nil {
		t.Fatalf("forking: %v", err)
	}
	if forked.Lineage == nil || forked.Lineage.Seq != settles[1] {
		t.Fatalf("the lineage is %+v, want the cut %d", forked.Lineage, settles[1])
	}
	if got, want := len(logRecords(t, filepath.Join(dir, forked.SessionID+".jsonl"))), int(settles[1]); got != want {
		t.Errorf("the fork holds %d records, want %d", got, want)
	}
}

// TestAForkWithNothingSettledIsRefused covers the default cut of a session
// that never settled a run.
func TestAForkWithNothingSettledIsRefused(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRecords(t, store, runStarted("r1"))
	_, err := Fork(ctx, dir, "s1", 0, testBuild)
	code, ok := CodeOf(err)
	if !ok || code != CodeForkCut {
		t.Fatalf("the fork returned %v, want the %q code", err, CodeForkCut)
	}
}

// TestAForkOfAHeaderOnlySessionIsRefused covers the smallest named cut. A
// session that holds only its header has nothing to fork, so the cut is
// refused rather than served as an empty session.
func TestAForkOfAHeaderOnlySessionIsRefused(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	_, err := Fork(ctx, dir, "s1", 1, testBuild)
	code, ok := CodeOf(err)
	if !ok || code != CodeForkCut {
		t.Fatalf("the fork returned %v, want the %q code", err, CodeForkCut)
	}
}

// TestAForkOfASessionThatIsNotThere covers the missing source.
func TestAForkOfASessionThatIsNotThere(t *testing.T) {
	dir, _ := newTestStore(t)
	_, err := Fork(context.Background(), dir, "nope", 0, testBuild)
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("the fork returned %v, want no such session", err)
	}
}

// TestForkRefusesAClosedSession covers decision C: a fork of a source whose
// latest lifecycle record is session.closed is refused before any cut with
// the typed session_closed failure, and no new session is written.
func TestForkRefusesAClosedSession(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	seqs := appendRecords(t, store, hibernatedRecord(testWakes()...), closedRecord("kill"))
	closedSeq := seqs[1]

	for _, cut := range []int64{0, 1, closedSeq, -1} {
		_, err := Fork(ctx, dir, "s1", cut, testBuild)
		if !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("the fork at cut %d returned %v, want the closed session", cut, err)
		}
		if code, ok := CodeOf(err); !ok || code != CodeSessionClosed {
			t.Errorf("the fork at cut %d has code %q, want %q", cut, code, CodeSessionClosed)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the sessions directory: %v", err)
	}
	sessions := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".jsonl" {
			sessions++
		}
	}
	if sessions != 1 {
		t.Errorf("the refused forks left %d session logs, want only the source", sessions)
	}
}

// TestForkOfHibernatedSourceDoesNotInheritSchedule covers the fork
// normalization: a fork of a hibernated source whose cut includes the
// hibernation record is a live session with no wake schedule and no
// hibernation marker.
func TestForkOfHibernatedSourceDoesNotInheritSchedule(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	wakes := testWakes()
	seqs := appendRecords(t, store, hibernatedRecord(wakes...))
	hibernateSeq := seqs[0]

	// The default cut ends at the settled run, before the hibernation.
	byDefault, err := Fork(ctx, dir, "s1", 0, testBuild)
	if err != nil {
		t.Fatalf("forking at the default cut: %v", err)
	}
	// A named cut at the hibernation record copies it normalized.
	forked, err := Fork(ctx, dir, "s1", hibernateSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the hibernation record: %v", err)
	}
	if forked.Lineage == nil || forked.Lineage.Seq != hibernateSeq {
		t.Errorf("the lineage is %+v, want the cut %d", forked.Lineage, hibernateSeq)
	}

	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store: %v", err)
	}
	t.Cleanup(func() { forkStore.Close() })
	loaded, err := forkStore.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	var woken *core.SessionWokenRecord
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionHibernatedRecord); ok {
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		}
		if r, ok := rec.(*core.SessionWokenRecord); ok {
			woken = r
		}
	}
	if woken == nil {
		t.Fatal("the fork does not hold the normalized session.woken record")
	}
	if woken.Meta().Seq != hibernateSeq {
		t.Errorf("the normalized record is stamped seq %d, want %d", woken.Meta().Seq, hibernateSeq)
	}
	if woken.At != "2026-10-20T12:00:00Z" {
		t.Errorf("the normalized record's at is %q, want the hibernation time", woken.At)
	}

	listings, err := forkStore.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	found := false
	for _, listing := range listings {
		switch listing.ID {
		case forked.SessionID:
			found = true
			if listing.Hibernated {
				t.Error("the fork is listed hibernated, want live")
			}
			if len(listing.Wakes) != 0 {
				t.Errorf("the fork inherited wakes %+v, want none", listing.Wakes)
			}
		case byDefault.SessionID:
			if listing.Hibernated || len(listing.Wakes) != 0 {
				t.Errorf("the default-cut fork inherited %+v", listing)
			}
		}
	}
	if !found {
		t.Error("the fork is missing from the listing")
	}
	// The source is untouched: it stays hibernated with its schedule.
	source, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing the source: %v", err)
	}
	var sourceListing *Listing
	for i := range source {
		if source[i].ID == "s1" {
			sourceListing = &source[i]
		}
	}
	if sourceListing == nil || !sourceListing.Hibernated || !reflect.DeepEqual(sourceListing.Wakes, wakes) {
		t.Errorf("the source's listing is %+v, want hibernated with %+v", sourceListing, wakes)
	}
}
