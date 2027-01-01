package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// forkFeedQueued returns an undelivered feed input for a fork test.
func forkFeedQueued(inputID, text string) *core.InputQueuedRecord {
	return &core.InputQueuedRecord{
		RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")),
		SessionID:  "s1",
		InputID:    inputID,
		Mode:       core.InputModeFeed,
		Text:       text,
		QueuedAt:   "2026-10-20T00:00:02Z",
	}
}

// forkRestoreOptions returns the restore options matching a testHeader
// session, with queued results held instead of waking a run.
func forkRestoreOptions(id string) core.Options {
	model := testModel()
	opts := testOptions(id, echoTool{}, pootest.NewTransport())
	opts.Models = map[string]core.ModelInfo{model.Name: model}
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	return opts
}

// jobResultIDs returns the input IDs of a set of job results.
func jobResultIDs(results []core.JobResult) []string {
	out := make([]string, 0, len(results))
	for _, result := range results {
		out = append(out, result.InputID)
	}
	return out
}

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

// TestForkOfClosedSessionDoesNotInheritTombstone covers forking a closed
// source: the normal cut validation applies, the copied lifecycle records
// normalize to schedule-free restored records at the source's sequence
// numbers and timestamps, the child is active and loadable, and the
// source stays closed.
func TestForkOfClosedSessionDoesNotInheritTombstone(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	var settledSeq int64
	for _, rec := range oneRun("r1", "the question") {
		seqs := appendRecords(t, store, rec)
		if _, ok := rec.(*core.RunSettledRecord); ok {
			settledSeq = seqs[0]
		}
	}
	wakes := testWakes()
	seqs := appendRecords(t, store, hibernatedRecord(wakes...), closedRecord("kill"))
	hibernateSeq, closedSeq := seqs[0], seqs[1]

	// The default cut ends at the settled run, before the hibernation.
	byDefault, err := Fork(ctx, dir, "s1", 0, testBuild)
	if err != nil {
		t.Fatalf("forking at the default cut: %v", err)
	}
	if byDefault.Lineage == nil || byDefault.Lineage.Seq != settledSeq {
		t.Errorf("the default fork's lineage is %+v, want the cut %d", byDefault.Lineage, settledSeq)
	}
	// A named cut at the hibernation record copies it normalized.
	atHibernate, err := Fork(ctx, dir, "s1", hibernateSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the hibernation record: %v", err)
	}
	if atHibernate.Lineage == nil || atHibernate.Lineage.Seq != hibernateSeq {
		t.Errorf("the hibernation-cut fork's lineage is %+v, want the cut %d", atHibernate.Lineage, hibernateSeq)
	}
	// A named cut at the closed record copies both lifecycle records.
	forked, err := Fork(ctx, dir, "s1", closedSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the closed record: %v", err)
	}
	if forked.Lineage == nil || forked.Lineage.Seq != closedSeq {
		t.Errorf("the lineage is %+v, want the cut %d", forked.Lineage, closedSeq)
	}

	sourceRecs := logRecords(t, filepath.Join(dir, "s1.jsonl"))
	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store: %v", err)
	}
	t.Cleanup(func() { forkStore.Close() })
	loaded, err := forkStore.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	var restoredEvents []*core.SessionRestoredRecord
	for i, rec := range loaded.Records {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the child record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		switch r := rec.(type) {
		case *core.SessionHibernatedRecord:
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		case *core.SessionClosedRecord:
			t.Fatalf("the fork inherited a session.closed record: %+v", rec)
		case *core.SessionRestoredRecord:
			restoredEvents = append(restoredEvents, r)
		}
		if i > 0 && i < len(sourceRecs) && rec.Meta().TS != sourceRecs[i].Meta().TS {
			t.Errorf("the child record %d has timestamp %q, want the source's %q", i, rec.Meta().TS, sourceRecs[i].Meta().TS)
		}
	}
	if len(restoredEvents) != 2 {
		t.Fatalf("the fork holds %d restored records, want 2", len(restoredEvents))
	}
	if restoredEvents[0].Meta().Seq != hibernateSeq || restoredEvents[0].At != "2026-10-20T12:00:00Z" {
		t.Errorf("the hibernation's normalized record is %+v, want seq %d at the hibernation time", restoredEvents[0], hibernateSeq)
	}
	if restoredEvents[1].Meta().Seq != closedSeq || restoredEvents[1].At != "2026-10-20T12:12:00Z" {
		t.Errorf("the close's normalized record is %+v, want seq %d at the close time", restoredEvents[1], closedSeq)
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
			if listing.State != StateActive || listing.Closed() {
				t.Errorf("the fork is listed as %+v, want active", listing)
			}
			if len(listing.Wakes) != 0 {
				t.Errorf("the fork inherited wakes %+v, want none", listing.Wakes)
			}
		case "s1":
			if listing.State != StateClosed || !listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the source is listed as %+v, want closed with no wakes", listing)
			}
		}
	}
	if !found {
		t.Error("the fork is missing from the listing")
	}
	// The source is untouched and an ordinary load still refuses it.
	if got := len(logRecords(t, filepath.Join(dir, "s1.jsonl"))); got != len(sourceRecs) {
		t.Errorf("the source has %d records after the forks, want %d", got, len(sourceRecs))
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	if _, err := forkStore.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("the ordinary load of the source returned %v, want the closed session", err)
	}
}

// TestForkOfClosedSessionStillValidatesCut covers the ordinary cut rules
// on a closed source: a cut holding unsettled killed work and a log with
// no settled run still fail with fork_cut, and no new session is written.
func TestForkOfClosedSessionStillValidatesCut(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	seqs := appendRecords(t, store, runStarted("r1"),
		runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
		hibernatedRecord(testWakes()...), closedRecord("kill"))
	closedSeq := seqs[len(seqs)-1]

	for _, cut := range []int64{0, 1, closedSeq, -1} {
		_, err := Fork(ctx, dir, "s1", cut, testBuild)
		if code, ok := CodeOf(err); !ok || code != CodeForkCut {
			t.Fatalf("the fork at cut %d returned %v, want the %q code", cut, err, CodeForkCut)
		}
	}

	// A settled run before a later killed run: the default cut is valid
	// but an explicit cut holding the killed run is refused.
	if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("the source load returned %v, want the closed session", err)
	}
	other := t.TempDir()
	second, err := NewStore(other)
	if err != nil {
		t.Fatalf("opening a second store: %v", err)
	}
	t.Cleanup(func() { second.Close() })
	if _, err := second.Create(ctx, createdRecord("s2")); err != nil {
		t.Fatalf("creating the second session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, second, rec)
	}
	seqs = appendRecords(t, second, runStarted("r2"),
		runWaiting("r2", 1, planNow.Add(10*time.Minute), "10m0s"),
		hibernatedRecord(testWakes()...), closedRecord("kill"))
	closedSeq = seqs[len(seqs)-1]
	if _, err := Fork(ctx, other, "s2", 0, testBuild); err != nil {
		t.Fatalf("the default cut of a closed source with a settled run returned %v, want success", err)
	}
	if _, err := Fork(ctx, other, "s2", closedSeq, testBuild); err == nil {
		t.Fatal("the explicit cut holding killed work succeeded, want fork_cut")
	} else if code, ok := CodeOf(err); !ok || code != CodeForkCut {
		t.Fatalf("the explicit cut holding killed work returned %v, want the %q code", err, CodeForkCut)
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

// TestForkOfReopenedSessionDoesNotReviveKilledWork covers the fork of a
// reopened closed source: the explicit cut at the reopen record is valid,
// the copied history keeps the reopen as a recovery boundary, and the
// child neither inherits the killed work as pending nor reopens the
// source.
func TestForkOfReopenedSessionDoesNotReviveKilledWork(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	seqs := appendRecords(t, store, runStarted("r1"),
		runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
		hibernatedRecord(testWakes()...), closedRecord("kill"))
	closedSeq := seqs[len(seqs)-1]

	// A cut ending at the close still sees the killed run as pending.
	if _, err := Fork(ctx, dir, "s1", closedSeq, testBuild); err != nil {
		if code, ok := CodeOf(err); !ok || code != CodeForkCut {
			t.Fatalf("the cut at the close returned %v, want the %q code", err, CodeForkCut)
		}
	} else {
		t.Fatal("the cut at the close succeeded, want fork_cut for the killed run")
	}

	reopenedSource, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the source: %v", err)
	}
	reopenedSeq := reopenedSource.Records[len(reopenedSource.Records)-1].Meta().Seq
	if _, ok := reopenedSource.Records[len(reopenedSource.Records)-1].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened source's last record is %T, want session.reopened", reopenedSource.Records[len(reopenedSource.Records)-1])
	}

	forked, err := Fork(ctx, dir, "s1", reopenedSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the reopen record: %v", err)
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
	var reopened int
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionClosedRecord); ok {
			t.Fatalf("the fork inherited a session.closed record: %+v", rec)
		}
		if _, ok := rec.(*core.SessionHibernatedRecord); ok {
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		}
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			reopened++
		}
	}
	if reopened != 1 {
		t.Errorf("the fork holds %d reopen records, want the copied boundary", reopened)
	}
	if pending := PendingOf(forked.SessionID, loaded.Records); !pending.IsEmpty() {
		t.Errorf("the fork revives killed work as pending: %+v", pending)
	}
	for _, rec := range logRecords(t, filepath.Join(dir, forked.SessionID+".jsonl")) {
		if r, ok := rec.(*core.RunSettledRecord); ok && r.RunID == "r1" {
			t.Errorf("the fork recovered the killed run: %+v", r)
		}
	}
	listings, err := forkStore.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	for _, listing := range listings {
		switch listing.ID {
		case forked.SessionID:
			if listing.State != StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the fork is listed as %+v, want active with no wakes", listing)
			}
		case "s1":
			if listing.State != StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the reopened source is listed as %+v, want active with no wakes", listing)
			}
		}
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
	var restored *core.SessionRestoredRecord
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionHibernatedRecord); ok {
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		}
		if r, ok := rec.(*core.SessionRestoredRecord); ok {
			restored = r
		}
	}
	if restored == nil {
		t.Fatal("the fork does not hold the normalized session.restored record")
	}
	if restored.Meta().Seq != hibernateSeq {
		t.Errorf("the normalized record is stamped seq %d, want %d", restored.Meta().Seq, hibernateSeq)
	}
	if restored.At != "2026-10-20T12:00:00Z" {
		t.Errorf("the normalized record's at is %q, want the hibernation time", restored.At)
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
			if listing.State != StateActive || listing.Closed() {
				t.Error("the fork is listed hibernated or closed, want active")
			}
			if len(listing.Wakes) != 0 {
				t.Errorf("the fork inherited wakes %+v, want none", listing.Wakes)
			}
		case byDefault.SessionID:
			if listing.State != StateActive || len(listing.Wakes) != 0 {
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
	if sourceListing == nil || sourceListing.State != StateHibernated || !reflect.DeepEqual(sourceListing.Wakes, wakes) {
		t.Errorf("the source's listing is %+v, want hibernated with %+v", sourceListing, wakes)
	}
}

// TestForkOfTimerSubscriptionDropsTheSourceSchedule covers the timer
// normalization: a copied timer subscription becomes historical, so the
// fork carries no recoverable source timer, while its own later timer
// subscription and its non-timer subscriptions stay recoverable.
func TestForkOfTimerSubscriptionDropsTheSourceSchedule(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	header := createdRecord("s1")
	header.Mode = string(ModeDurable)
	if _, err := store.Create(ctx, header); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	sourceTimer := feedSubscribed(core.TimerFeedName, "timer[schedule=5m]", "schedule=5m", "")
	sourceInbox := feedSubscribed("inbox", "i1", "all", "")
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	// The source subscribes before its hibernation, and the cut includes
	// both subscriptions and the hibernation record.
	seqs := appendRecords(t, store, sourceTimer, sourceInbox, hibernatedRecord(testWakes()...))
	hibernateSeq := seqs[len(seqs)-1]

	fork, err := Fork(ctx, dir, "s1", hibernateSeq, testBuild)
	if err != nil {
		t.Fatalf("forking the hibernated source: %v", err)
	}
	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the fork: %v", err)
	}
	t.Cleanup(func() { forkStore.Close() })
	loaded, err := forkStore.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	if pending := PendingOf(fork.SessionID, loaded.Records); len(pending.Subscriptions) != 1 ||
		pending.Subscriptions[0].Feed != "inbox" || pending.Subscriptions[0].Instance != "i1" {
		t.Fatalf("the fork's recoverable subscriptions are %+v, want only the inbox instance", pending.Subscriptions)
	}
	for _, rec := range loaded.Records {
		if timer, ok := rec.(*core.FeedSubscribedRecord); ok && timer.Feed == core.TimerFeedName {
			t.Fatalf("the fork kept a recoverable timer subscription: %+v", timer)
		}
	}

	// A later interrupted child run, with its own timer subscription,
	// recovers only the child's timer and the non-timer subscriptions.
	childTimer := feedSubscribed(core.TimerFeedName, "timer[schedule=1m]", "schedule=1m", "")
	for _, rec := range []core.Record{childTimer, runStarted("r2")} {
		if err := forkStore.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s to the fork: %v", rec.Meta().Record, err)
		}
	}
	if err := forkStore.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the reload: %v", err)
	}
	t.Cleanup(func() { reloaded.Close() })
	again, err := reloaded.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("reloading the interrupted fork: %v", err)
	}
	if again.Continuation == nil {
		t.Fatalf("the interrupted fork planned no continuation")
	}
	feeds := map[string]bool{}
	for _, sub := range again.Continuation.Subscriptions {
		feeds[sub.Feed+" "+sub.Instance] = true
	}
	if len(feeds) != 2 || !feeds["inbox i1"] || !feeds["timer timer[schedule=1m]"] {
		t.Errorf("the continuation's subscriptions are %+v, want the inbox instance and the child's own timer", again.Continuation.Subscriptions)
	}

	// The source is untouched: it keeps its timer subscription and
	// hibernated schedule.
	var sourceTimerFound bool
	for _, rec := range logRecords(t, filepath.Join(dir, "s1.jsonl")) {
		if sub, ok := rec.(*core.FeedSubscribedRecord); ok && sub.Feed == core.TimerFeedName && sub.Instance == sourceTimer.Instance {
			sourceTimerFound = true
		}
	}
	if !sourceTimerFound {
		t.Error("the fork changed the source's timer subscription")
	}
	if got := LifecycleOf(logRecords(t, filepath.Join(dir, "s1.jsonl"))); got != LifecycleHibernated {
		t.Errorf("the source's lifecycle is %q after the fork, want hibernated", got)
	}
}

// TestForkOfClosedSessionDropsKilledPendingResults covers killing a
// closed source's undelivered feed input and ended job result: the cut
// is accepted and the child keeps the records as history with
// input.dropped dispositions, so neither a fresh load nor a restore
// queues the killed generation's results. The source stays closed and
// unchanged, timers and non-timers keep their normalization, and later
// child-local results recover in order.
func TestForkOfClosedSessionDropsKilledPendingResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, testHeader("s1", echoTool{})); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	wakes := testWakes()
	sourceTimer := feedSubscribed(core.TimerFeedName, "timer[schedule=5m]", "schedule=5m", "")
	sourceInbox := feedSubscribed("inbox", "i1", "all", "")
	seqs := appendRecords(t, store,
		forkFeedQueued("s1-feed", "undelivered feed"),
		jobStarted("j1", "h1", "echo", "r1"),
		jobEnded("j1", "h1", "echo", "r1", "s1-job", "undelivered job result"),
		sourceTimer, sourceInbox,
		hibernatedRecord(wakes...), closedRecord("kill"))
	hibernateSeq, closedSeq := seqs[len(seqs)-2], seqs[len(seqs)-1]
	sourcePath := filepath.Join(dir, "s1.jsonl")
	sourceBefore, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("reading the source: %v", err)
	}

	forked, err := Fork(ctx, dir, "s1", closedSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the closed record: %v", err)
	}
	if forked.Lineage == nil || forked.Lineage.SessionID != "s1" || forked.Lineage.Seq != closedSeq {
		t.Errorf("the lineage is %+v, want s1 at %d", forked.Lineage, closedSeq)
	}
	sourceAfter, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("re-reading the source: %v", err)
	}
	if !bytes.Equal(sourceBefore, sourceAfter) {
		t.Error("the fork changed the source's log")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}

	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the fork store: %v", err)
	}
	loaded, err := forkStore.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	if got := jobResultIDs(loaded.Jobs); len(got) != 0 {
		t.Fatalf("the fork load queues killed-generation results %v, want none", got)
	}
	sourceRecs := logRecords(t, sourcePath)
	var keptFeed, keptEnded, timerHistorical, inboxActive bool
	var restoredEvents []*core.SessionRestoredRecord
	var drops []*core.InputDroppedRecord
	for i, rec := range loaded.Records {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the child record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		if i > 0 && int64(i) < closedSeq && rec.Meta().TS != sourceRecs[i].Meta().TS {
			t.Errorf("the child record %d has timestamp %q, want the source's %q", i, rec.Meta().TS, sourceRecs[i].Meta().TS)
		}
		switch r := rec.(type) {
		case *core.InputQueuedRecord:
			if r.InputID == "s1-feed" && r.Text == "undelivered feed" {
				keptFeed = true
			}
		case *core.JobEndedRecord:
			if r.InputID == "s1-job" && r.Text == "undelivered job result" {
				keptEnded = true
			}
		case *core.SessionHibernatedRecord:
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		case *core.SessionClosedRecord:
			t.Fatalf("the fork inherited a session.closed record: %+v", rec)
		case *core.SessionRestoredRecord:
			restoredEvents = append(restoredEvents, r)
		case *core.InputDroppedRecord:
			drops = append(drops, r)
		case *core.FeedSubscribedRecord:
			if r.Feed == core.TimerFeedName {
				t.Fatalf("the fork kept a recoverable timer subscription: %+v", r)
			}
			if r.Feed == "inbox" && r.Instance == "i1" {
				inboxActive = true
			}
		case *core.FeedUnsubscribedRecord:
			if r.Feed == core.TimerFeedName && r.Instance == sourceTimer.Instance {
				timerHistorical = true
			}
		}
	}
	if !keptFeed || !keptEnded {
		t.Error("the fork dropped the killed generation's historical records")
	}
	if len(restoredEvents) != 2 {
		t.Fatalf("the fork holds %d restored records, want 2", len(restoredEvents))
	}
	if restoredEvents[0].Meta().Seq != hibernateSeq || restoredEvents[0].At != "2026-10-20T12:00:00Z" {
		t.Errorf("the hibernation's normalized record is %+v, want seq %d at the hibernation time", restoredEvents[0], hibernateSeq)
	}
	if restoredEvents[1].Meta().Seq != closedSeq || restoredEvents[1].At != "2026-10-20T12:12:00Z" {
		t.Errorf("the close's normalized record is %+v, want seq %d at the close time", restoredEvents[1], closedSeq)
	}
	if !timerHistorical || !inboxActive {
		t.Errorf("timer historical %v, inbox active %v; want both", timerHistorical, inboxActive)
	}
	if len(drops) != 2 {
		t.Fatalf("the fork holds %d input.dropped records, want 2: %+v", len(drops), drops)
	}
	wantDrops := []struct {
		id   string
		mode core.InputMode
	}{
		{"s1-feed", core.InputModeFeed},
		{"s1-job", core.InputModeJob},
	}
	cutTS := sourceRecs[closedSeq-1].Meta().TS
	for i, drop := range drops {
		if drop.InputID != wantDrops[i].id || drop.Mode != wantDrops[i].mode {
			t.Errorf("the dropped disposition %d is %+v, want %s/%s", i, drop, wantDrops[i].id, wantDrops[i].mode)
		}
		if drop.Meta().Seq != closedSeq+1+int64(i) {
			t.Errorf("the dropped disposition %d has seq %d, want %d", i, drop.Meta().Seq, closedSeq+1+int64(i))
		}
		if drop.Reason != core.ReasonInterrupted {
			t.Errorf("the dropped disposition %d has reason %q, want %q", i, drop.Reason, core.ReasonInterrupted)
		}
		if drop.Meta().TS == "" || drop.Meta().TS != drop.DroppedAt {
			t.Errorf("the dropped disposition %d has ts %q and dropped_at %q, want the same nonempty time", i, drop.Meta().TS, drop.DroppedAt)
		}
		if cutTS != "" && drop.Meta().TS != cutTS {
			t.Errorf("the dropped disposition %d has ts %q, want the cut's %q", i, drop.Meta().TS, cutTS)
		}
	}
	if sub := PendingOf(forked.SessionID, loaded.Records).Subscriptions; len(sub) != 1 ||
		sub[0].Feed != "inbox" || sub[0].Instance != "i1" {
		t.Errorf("the fork's recoverable subscriptions are %+v, want only the inbox instance", sub)
	}

	listings, err := forkStore.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	foundChild := false
	for _, listing := range listings {
		switch listing.ID {
		case forked.SessionID:
			foundChild = true
			if listing.State != StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the fork is listed as %+v, want active with no wakes", listing)
			}
		case "s1":
			if listing.State != StateClosed || !listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the source is listed as %+v, want closed with no wakes", listing)
			}
		}
	}
	if !foundChild {
		t.Error("the fork is missing from the listing")
	}

	// A fresh store reloads the child with the same history and no
	// queued killed-generation results.
	if err := forkStore.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the reload: %v", err)
	}
	t.Cleanup(func() { reloaded.Close() })
	again, err := reloaded.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("reloading the fork: %v", err)
	}
	if got := jobResultIDs(again.Jobs); len(got) != 0 {
		t.Fatalf("the fork reload queues killed-generation results %v, want none", got)
	}
	if len(again.Records) != len(loaded.Records) {
		t.Errorf("the fork reload holds %d records, want the %d written by the fork", len(again.Records), len(loaded.Records))
	}
	if _, err := reloaded.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("the ordinary load of the source returned %v, want the closed session", err)
	}

	// The actual restore queues neither killed-generation result.
	restoredSession, restored, err := core.Restore(forkRestoreOptions(forked.SessionID), loaded.Records)
	if err != nil {
		t.Fatalf("restoring the fork: %v", err)
	}
	if got := jobResultIDs(restored.Jobs); len(got) != 0 {
		t.Fatalf("the restore queues killed-generation results %v, want none", got)
	}
	if err := restoredSession.Close(); err != nil {
		t.Fatalf("closing the restored fork: %v", err)
	}

	// A later child-local feed input and job result recover in order.
	reloadedChild, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the child history: %v", err)
	}
	if _, err := reloadedChild.Load(ctx, forked.SessionID); err != nil {
		t.Fatalf("loading the child for appends: %v", err)
	}
	for _, rec := range []core.Record{
		forkFeedQueued("child-feed", "the child's feed"),
		jobStarted("j2", "h2", "echo", "r2"),
		jobEnded("j2", "h2", "echo", "r2", "child-job", "the child's job result"),
	} {
		if err := reloadedChild.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s to the child: %v", rec.Meta().Record, err)
		}
	}
	if err := reloadedChild.Close(); err != nil {
		t.Fatalf("closing the child store: %v", err)
	}
	last, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the child reload: %v", err)
	}
	t.Cleanup(func() { last.Close() })
	childLoaded, err := last.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("loading the child: %v", err)
	}
	wantIDs := []string{"child-feed", "child-job"}
	if got := jobResultIDs(childLoaded.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("the child load queues %v, want its own %v", got, wantIDs)
	}
	childSession, childRestored, err := core.Restore(forkRestoreOptions(forked.SessionID), childLoaded.Records)
	if err != nil {
		t.Fatalf("restoring the child: %v", err)
	}
	defer childSession.Close()
	if got := jobResultIDs(childRestored.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("the child restore queues %v, want its own %v", got, wantIDs)
	}
}

// TestForkDefaultCutBeforeKilledResultsHasNoDrops covers the default cut
// of the same closed source: the cut ends at the settled run before the
// killed results, so the child holds no dropped dispositions.
func TestForkDefaultCutBeforeKilledResultsHasNoDrops(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	appendRecords(t, store,
		forkFeedQueued("s1-feed", "undelivered feed"),
		jobStarted("j1", "h1", "echo", "r1"),
		jobEnded("j1", "h1", "echo", "r1", "s1-job", "undelivered job result"),
		hibernatedRecord(testWakes()...), closedRecord("kill"))
	forked, err := Fork(ctx, dir, "s1", 0, testBuild)
	if err != nil {
		t.Fatalf("forking at the default cut: %v", err)
	}
	loaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the fork: %v", err)
	}
	t.Cleanup(func() { loaded.Close() })
	child, err := loaded.Load(ctx, forked.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	if len(child.Jobs) != 0 {
		t.Errorf("the default-cut fork queues %v, want none", jobResultIDs(child.Jobs))
	}
	for _, rec := range child.Records {
		if _, ok := rec.(*core.InputDroppedRecord); ok {
			t.Errorf("the default-cut fork holds a dropped disposition: %+v", rec)
		}
	}
}

// assertForkQueuesPendingResults loads a fork, checks its load and
// restore queue wantIDs in order with no synthetic dropped
// dispositions, and checks a fresh reload does the same.
func assertForkQueuesPendingResults(t *testing.T, dir, id string, wantIDs []string, forbidDrops bool) {
	t.Helper()
	ctx := context.Background()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the fork: %v", err)
	}
	loaded, err := store.Load(ctx, id)
	if err != nil {
		store.Close()
		t.Fatalf("loading the fork: %v", err)
	}
	if got := jobResultIDs(loaded.Jobs); !reflect.DeepEqual(got, wantIDs) {
		store.Close()
		t.Fatalf("the fork load queues %v, want %v", got, wantIDs)
	}
	if forbidDrops {
		assertNoDroppedResults(t, loaded.Records)
	}
	restoredSession, restored, err := core.Restore(forkRestoreOptions(id), loaded.Records)
	if err != nil {
		store.Close()
		t.Fatalf("restoring the fork: %v", err)
	}
	restoredIDs := jobResultIDs(restored.Jobs)
	if err := restoredSession.Close(); err != nil {
		store.Close()
		t.Fatalf("closing the restored fork: %v", err)
	}
	if !reflect.DeepEqual(restoredIDs, wantIDs) {
		store.Close()
		t.Fatalf("the fork restore queues %v, want %v", restoredIDs, wantIDs)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the reload: %v", err)
	}
	t.Cleanup(func() { reloaded.Close() })
	again, err := reloaded.Load(ctx, id)
	if err != nil {
		t.Fatalf("reloading the fork: %v", err)
	}
	if got := jobResultIDs(again.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("the fork reload queues %v, want %v", got, wantIDs)
	}
	if forbidDrops {
		assertNoDroppedResults(t, again.Records)
	}
	if len(again.Records) != len(loaded.Records) {
		t.Errorf("the fork reload holds %d records, want the %d written by the fork", len(again.Records), len(loaded.Records))
	}
}

// assertNoDroppedResults fails when records hold a synthetic dropped
// disposition for an undelivered result.
func assertNoDroppedResults(t *testing.T, recs []core.Record) {
	t.Helper()
	for _, rec := range recs {
		if drop, ok := rec.(*core.InputDroppedRecord); ok {
			t.Errorf("the fork holds a synthetic dropped disposition: %+v", drop)
		}
	}
}

// TestForkOfOrdinarySessionPreservesPendingResults covers a source with
// no lifecycle record: its undelivered results are live work, so the
// fork copies them without synthetic drops and both a fresh load and a
// restore queue them in order.
func TestForkOfOrdinarySessionPreservesPendingResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, testHeader("s1", echoTool{})); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	seqs := appendRecords(t, store,
		forkFeedQueued("live-feed", "undelivered feed"),
		jobStarted("j1", "h1", "echo", "r1"),
		jobEnded("j1", "h1", "echo", "r1", "live-job", "undelivered job result"))
	lastSeq := seqs[len(seqs)-1]
	forked, err := Fork(ctx, dir, "s1", lastSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the pending pair: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	assertForkQueuesPendingResults(t, dir, forked.SessionID, []string{"live-feed", "live-job"}, true)
}

// TestForkExplicitPrefixBeforeClosePreservesPendingResults covers an
// explicit cut that ends at a pending pair before the source's later
// close: the accepted prefix has no closure, so its results stay live
// and the child holds no dropped dispositions.
func TestForkExplicitPrefixBeforeClosePreservesPendingResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, testHeader("s1", echoTool{})); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	seqs := appendRecords(t, store,
		forkFeedQueued("pending-feed", "before the close"),
		jobStarted("j1", "h1", "echo", "r1"),
		jobEnded("j1", "h1", "echo", "r1", "pending-job", "before the close"))
	cutSeq := seqs[len(seqs)-1]
	appendRecords(t, store, hibernatedRecord(testWakes()...), closedRecord("kill"))
	forked, err := Fork(ctx, dir, "s1", cutSeq, testBuild)
	if err != nil {
		t.Fatalf("forking before the close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	assertForkQueuesPendingResults(t, dir, forked.SessionID, []string{"pending-feed", "pending-job"}, true)
}

// TestForkOfReopenedSessionPreservesCurrentGenerationResults covers the
// copied reopen boundary on a live reopened source: the preceding
// generation stays historical behind it, and the post-reopen results
// stay live work that a load and a restore queue in order without any
// synthetic dropped dispositions.
func TestForkOfReopenedSessionPreservesCurrentGenerationResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, testHeader("s1", echoTool{})); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	appendRecords(t, store,
		forkFeedQueued("pre-feed", "before the close"),
		jobStarted("j-pre", "h-pre", "echo", "r1"),
		jobEnded("j-pre", "h-pre", "echo", "r1", "pre-job", "before the close"),
		hibernatedRecord(testWakes()...), closedRecord("kill"))
	reopenedSource, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the source: %v", err)
	}
	reopenedSeq := reopenedSource.Records[len(reopenedSource.Records)-1].Meta().Seq
	if _, ok := reopenedSource.Records[len(reopenedSource.Records)-1].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened source's last record is %T, want session.reopened", reopenedSource.Records[len(reopenedSource.Records)-1])
	}
	postSeq := appendRecords(t, store,
		forkFeedQueued("post-feed", "after the reopen"),
		jobStarted("j-post", "h-post", "echo", "r1"),
		jobEnded("j-post", "h-post", "echo", "r1", "post-job", "after the reopen"))
	lastSeq := postSeq[len(postSeq)-1]

	// A cut at the reopen record holds no current-generation results.
	atReopen, err := Fork(ctx, dir, "s1", reopenedSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the reopen record: %v", err)
	}
	// A cut holding the post-reopen work keeps the preceding generation
	// historical and the current generation's results live.
	atEnd, err := Fork(ctx, dir, "s1", lastSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the end: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the reopen-cut fork: %v", err)
	}
	first, err := forkStore.Load(ctx, atReopen.SessionID)
	if err != nil {
		forkStore.Close()
		t.Fatalf("loading the reopen-cut fork: %v", err)
	}
	if len(first.Jobs) != 0 {
		t.Errorf("the reopen-cut fork queues %v, want none", jobResultIDs(first.Jobs))
	}
	assertNoDroppedResults(t, first.Records)
	if err := forkStore.Close(); err != nil {
		t.Fatalf("closing the reopen-cut store: %v", err)
	}
	endStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the end-cut fork: %v", err)
	}
	second, err := endStore.Load(ctx, atEnd.SessionID)
	if err != nil {
		endStore.Close()
		t.Fatalf("loading the end-cut fork: %v", err)
	}
	wantIDs := []string{"post-feed", "post-job"}
	if got := jobResultIDs(second.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("the end-cut fork queues %v, want %v", got, wantIDs)
	}
	assertNoDroppedResults(t, second.Records)
	var reopened int
	for _, rec := range second.Records {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			reopened++
		}
	}
	if reopened != 1 {
		t.Errorf("the end-cut fork holds %d reopen records, want the copied boundary", reopened)
	}
	if err := endStore.Close(); err != nil {
		t.Fatalf("closing the end-cut store: %v", err)
	}
	assertForkQueuesPendingResults(t, dir, atEnd.SessionID, wantIDs, true)
}

// TestForkOfReclosedSessionDropsOnlyLatestKilledResults covers a source
// closed again after an explicit reopen: the cut's lifecycle is closed,
// so only the latest generation's killed results get dropped
// dispositions, the preceding generation stays historical, and later
// child-local results recover in order.
func TestForkOfReclosedSessionDropsOnlyLatestKilledResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, testHeader("s1", echoTool{})); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	appendRecords(t, store,
		forkFeedQueued("pre-feed", "before the first close"),
		jobStarted("j-pre", "h-pre", "echo", "r1"),
		jobEnded("j-pre", "h-pre", "echo", "r1", "pre-job", "before the first close"),
		hibernatedRecord(testWakes()...), closedRecord("kill"))
	reopenedSource, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the source: %v", err)
	}
	if _, ok := reopenedSource.Records[len(reopenedSource.Records)-1].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened source's last record is %T, want session.reopened", reopenedSource.Records[len(reopenedSource.Records)-1])
	}
	seqs := appendRecords(t, store,
		forkFeedQueued("post-feed", "after the reopen"),
		jobStarted("j-post", "h-post", "echo", "r1"),
		jobEnded("j-post", "h-post", "echo", "r1", "post-job", "after the reopen"),
		hibernatedRecord(testWakes()...),
		closedRecord("reclose"))
	closedSeq := seqs[len(seqs)-1]
	forked, err := Fork(ctx, dir, "s1", closedSeq, testBuild)
	if err != nil {
		t.Fatalf("forking at the reclose: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	forkStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a store for the fork: %v", err)
	}
	loaded, err := forkStore.Load(ctx, forked.SessionID)
	if err != nil {
		forkStore.Close()
		t.Fatalf("loading the fork: %v", err)
	}
	if len(loaded.Jobs) != 0 {
		t.Errorf("the reclosed fork queues %v, want none", jobResultIDs(loaded.Jobs))
	}
	var drops []*core.InputDroppedRecord
	for _, rec := range loaded.Records {
		if drop, ok := rec.(*core.InputDroppedRecord); ok {
			drops = append(drops, drop)
		}
	}
	if len(drops) != 2 || drops[0].InputID != "post-feed" || drops[1].InputID != "post-job" {
		t.Errorf("the reclosed fork's dispositions are %+v, want only the post-reopen results", drops)
	}
	for _, rec := range []core.Record{
		forkFeedQueued("child-feed", "the child's feed"),
		jobStarted("j2", "h2", "echo", "r1"),
		jobEnded("j2", "h2", "echo", "r1", "child-job", "the child's job result"),
	} {
		if err := forkStore.Append(ctx, rec); err != nil {
			forkStore.Close()
			t.Fatalf("appending %s to the child: %v", rec.Meta().Record, err)
		}
	}
	if err := forkStore.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	assertForkQueuesPendingResults(t, dir, forked.SessionID, []string{"child-feed", "child-job"}, false)
}

// TestLoadOfHibernatedSessionStillQueuesPendingResults covers the
// genuine restore path: hibernation without a fork keeps undelivered
// feed and job results pending for the load and restore.
func TestLoadOfHibernatedSessionStillQueuesPendingResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, testHeader("s1", echoTool{})); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	appendRecords(t, store,
		forkFeedQueued("s1-feed", "undelivered feed"),
		jobStarted("j1", "h1", "echo", "r1"),
		jobEnded("j1", "h1", "echo", "r1", "s1-job", "undelivered job result"),
		hibernatedRecord(testWakes()...))
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	reader, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening a reader: %v", err)
	}
	t.Cleanup(func() { reader.Close() })
	loaded, err := reader.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the hibernated session: %v", err)
	}
	wantIDs := []string{"s1-feed", "s1-job"}
	if got := jobResultIDs(loaded.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("the hibernated load queues %v, want %v", got, wantIDs)
	}
	sess, restored, err := core.Restore(forkRestoreOptions("s1"), loaded.Records)
	if err != nil {
		t.Fatalf("restoring the hibernated session: %v", err)
	}
	defer sess.Close()
	if got := jobResultIDs(restored.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("the hibernated restore queues %v, want %v", got, wantIDs)
	}
}
