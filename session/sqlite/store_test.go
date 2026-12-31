package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// testClock is a clock a test moves.
//
// The clock is shared between the test and the lease's heartbeat, so it
// is guarded: the heartbeat reads it while the test advances it.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

// Now returns the clock's time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// expire joins the real heartbeat before moving time past expiry. The
// owner keeps its token so a late tick or release sees the takeover.
func (c *testClock) expire(a *LeaseAuthority) {
	a.stopOnce.Do(func() { close(a.stop) })
	<-a.done
	c.Advance(a.ttl + time.Second)
}

// newTestStore returns a store over a temporary database, and the
// database's path.
//
// The store is closed when the test ends.
func newTestStore(t *testing.T) (string, *Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return path, store
}

// newTestStoreAt returns a store over the database at path.
//
// The store is closed when the test ends.
func newTestStoreAt(t *testing.T, path string) *Store {
	t.Helper()
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// createdRecord returns the header of a session.
func createdRecord(id string) *core.SessionCreatedRecord {
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         string(session.ModeLogged),
			CreatedAt:    "2026-10-20T00:00:00Z",
			WorkingDir:   "/tmp",
			Tools:        []core.ToolInfo{{Name: "bash", Class: core.ClassSideEffecting}, {Name: "read", Class: core.ClassReadOnly}},
			Build:        core.BuildInfo{Name: "poo", Version: "0.1.0"},
			Model:        core.SessionModel{ModelID: "m"},
			ContextLimit: 32768,
			ToolsMode:    "native",
		},
	}
}

// runStarted returns a run's first record.
func runStarted(runID string) *core.RunStartedRecord {
	return &core.RunStartedRecord{
		RecordMeta: core.NewRecordMeta("run.started"),
		RunID:      runID,
		StartedAt:  "2026-10-20T00:00:00Z",
		ModelID:    "m",
		ToolsMode:  "native",
	}
}

// toolCall returns a tool call's record.
func toolCall(runID string, turn int, handle, tool string) *core.ToolCallRecord {
	return &core.ToolCallRecord{
		RecordMeta: core.NewRecordMeta("tool.call"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		Tool:       tool,
		Arguments:  json.RawMessage(`{}`),
	}
}

// toolResult returns a tool result's record.
func toolResult(runID string, turn int, handle, tool string, outcome core.Outcome) *core.ToolResultRecord {
	return &core.ToolResultRecord{
		RecordMeta: core.NewRecordMeta("tool.result"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		Tool:       tool,
		Outcome:    outcome,
		Text:       "done",
	}
}

// runSettled returns a run's settle record.
func runSettled(runID string) *core.RunSettledRecord {
	return &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      runID,
		Reason:     core.ReasonEndTurn,
		Detail:     core.SettleDetail{Source: "model"},
		SettledAt:  "2026-10-20T00:00:02Z",
	}
}

// recordNames returns the names of some records, in order.
func recordNames(recs []core.Record) []string {
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.Meta().Record)
	}
	return out
}

// TestASessionRoundTripsThroughTheStore covers the contract: a session
// is created, its records are appended, and a new store over the same
// database reads it back.
func TestASessionRoundTripsThroughTheStore(t *testing.T) {
	path, store := newTestStore(t)
	ctx := context.Background()

	id, err := store.Create(ctx, createdRecord("s1"))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if id != "s1" {
		t.Errorf("the session's id is %q, want s1", id)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Append(ctx, toolCall("r1", 1, "r1", "bash")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Append(ctx, toolResult("r1", 1, "r1", "bash", core.OutcomeOK)); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	// A new store over the same database reads the session back.
	other := newTestStoreAt(t, path)
	loaded, err := other.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	names := recordNames(loaded.Records)
	want := []string{"session.created", "run.started", "tool.call", "tool.result", "run.settled"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("the session holds %v, want %v", names, want)
	}
	if loaded.Metadata.SessionID != "s1" {
		t.Errorf("the session's id is %q, want s1", loaded.Metadata.SessionID)
	}
	if loaded.Metadata.Mode != session.ModeLogged {
		t.Errorf("the session's mode is %q, want logged", loaded.Metadata.Mode)
	}
	if loaded.Metadata.ContextLimit != 32768 {
		t.Errorf("the context limit is %d, want 32768", loaded.Metadata.ContextLimit)
	}
	if loaded.RecoveredTail {
		t.Error("the load reports a recovered tail, want none")
	}
}

// TestASessionsMetadataIsReadWithoutOpeningIt covers the header read: a
// store returns the header a session was created with while the session's
// owner holds its lease. The read takes no authority, so a second store
// over the same database answers it without taking, releasing, or fencing
// the owner's lease.
func TestASessionsMetadataIsReadWithoutOpeningIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: time.Now()}
	// The owner's lease outlives the test, so only the probe can end it.
	store, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 3 * time.Hour, OwnerID: "owner", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}

	reader, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 3 * time.Hour, OwnerID: "probe", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the reading store: %v", err)
	}
	t.Cleanup(func() { reader.Close() })

	meta, err := reader.Metadata(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the session's metadata: %v", err)
	}
	if meta.SessionID != "s1" {
		t.Errorf("the session's id is %q, want s1", meta.SessionID)
	}
	if meta.Mode != session.ModeLogged {
		t.Errorf("the session's mode is %q, want logged", meta.Mode)
	}
	if meta.ContextLimit != 32768 {
		t.Errorf("the context limit is %d, want 32768", meta.ContextLimit)
	}
	if len(meta.Tools) != 2 || meta.Tools[0].Name != "bash" || meta.Tools[1].Name != "read" {
		t.Errorf("the session's tools are %v, want bash and read", meta.Tools)
	}

	// The probe took no authority: the live lease still refuses a second
	// load, and the owner can still write.
	if _, err := reader.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Errorf("the load after the probe returned %v, want the session locked", err)
	}
	if err := store.open.owner.CheckHeld(); err != nil {
		t.Errorf("the owner's lease after the probe is %v, want it held", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Errorf("the owner's append after the probe returned %v, want it to hold", err)
	}
}

// TestMetadataReportsAMissingOrInvalidSession covers the header read's
// failures: a session the store does not hold is the store's not-found
// failure, and an id that would name outside the store is refused.
func TestMetadataReportsAMissingOrInvalidSession(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Metadata(ctx, "missing"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Errorf("the missing session's metadata read is %v, want %v", err, session.ErrSessionNotFound)
	}
	if _, err := store.Metadata(ctx, "../outside"); !errors.Is(err, session.ErrInvalidSessionID) {
		t.Errorf("the invalid session's metadata read is %v, want %v", err, session.ErrInvalidSessionID)
	}
}

// TestARunBoundaryAndASideEffectingResultAreSynced covers the
// durability rule: a run's boundaries and a side-effecting tool's
// result are on disk before the write returns.
func TestARunBoundaryAndASideEffectingResultAreSynced(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	before := store.open.syncs

	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if store.open.syncs != before+1 {
		t.Errorf("the run's start was synced %d times, want one", store.open.syncs-before)
	}

	// A read-only tool's result is not synced on its own.
	if err := store.Append(ctx, toolResult("r1", 1, "r1", "read", core.OutcomeOK)); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if store.open.syncs != before+1 {
		t.Errorf("the read-only result was synced, want no sync")
	}

	// A side-effecting tool's result is.
	if err := store.Append(ctx, toolResult("r1", 1, "r2", "bash", core.OutcomeOK)); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if store.open.syncs != before+2 {
		t.Errorf("the side-effecting result was synced %d times, want one more", store.open.syncs-before)
	}
	for _, tc := range []struct {
		tool  string
		class core.ToolKind
		want  int
	}{
		{"bash", core.ClassReadOnly, 2}, {"read", core.ClassSideEffecting, 3},
	} {
		result := toolResult("r1", 1, "r3", tc.tool, core.OutcomeOK)
		result.Class = tc.class
		if err := store.Append(ctx, result); err != nil {
			t.Fatal(err)
		}
		if store.open.syncs != before+tc.want {
			t.Errorf("%s: %d syncs, want %d", tc.class, store.open.syncs-before, tc.want)
		}
	}
}

// TestAToolStartAndAResumptionAreSynced covers the durability rule's
// additions: a side-effecting call's start and a run's resumption are on
// disk before the write returns.
func TestAToolStartAndAResumptionAreSynced(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	before := store.open.syncs

	if err := store.Append(ctx, &core.ToolStartedRecord{
		RecordMeta: core.NewRecordMeta("tool.started"),
		RunID:      "r1",
		Turn:       1,
		Handle:     "r1",
		CallID:     "c1",
		Tool:       "bash",
	}); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if store.open.syncs != before+1 {
		t.Errorf("the call's start was synced %d times, want one", store.open.syncs-before)
	}

	if err := store.Append(ctx, &core.RunResumedRecord{
		RecordMeta:        core.NewRecordMeta("run.resumed"),
		RunID:             "r1",
		ResumptionAttempt: 1,
		FromPhase:         core.StateExecuting,
		Turn:              1,
	}); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if store.open.syncs != before+2 {
		t.Errorf("the resumption was synced %d times, want two", store.open.syncs-before)
	}
}

// TestAPendingRunIsReported covers the pending read: a run that started
// and never settled is reported as pending.
func TestAPendingRunIsReported(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Append(ctx, toolCall("r1", 1, "r1", "bash")); err != nil {
		t.Fatalf("appending: %v", err)
	}

	pend, err := store.Pending(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the pending operations: %v", err)
	}
	if len(pend.Runs) != 1 {
		t.Fatalf("the session holds %d pending runs, want 1", len(pend.Runs))
	}
	if pend.Runs[0].RunID != "r1" {
		t.Errorf("the pending run is %q, want r1", pend.Runs[0].RunID)
	}
	if len(pend.Runs[0].Calls) != 1 {
		t.Errorf("the pending run holds %d calls, want 1", len(pend.Runs[0].Calls))
	}
}

// TestAListingNamesTheSession covers the listing: a session's summary
// carries its id, its working directory, and its last activity.
func TestAListingNamesTheSession(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	summaries, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("the store lists %d sessions, want 1", len(summaries))
	}
	if summaries[0].ID != "s1" {
		t.Errorf("the listing's id is %q, want s1", summaries[0].ID)
	}
	if summaries[0].WorkingDir != "/tmp" {
		t.Errorf("the listing's working directory is %q, want /tmp", summaries[0].WorkingDir)
	}
	if summaries[0].Runs != 1 {
		t.Errorf("the listing holds %d runs, want 1", summaries[0].Runs)
	}
}

// TestAPruneDeletesAMarkedSession covers the prune: a session that is
// old enough is deleted, and a prune with no policy fails.
func TestAPruneDeletesAMarkedSession(t *testing.T) {
	path, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	// A prune with no policy fails.
	if _, err := store.Prune(ctx, session.Policy{}); !errors.Is(err, session.ErrNoPolicy) {
		t.Errorf("the prune returned %v, want no policy", err)
	}
	// The lease is held by the open store, and a live lease is never
	// pruned: release it before the age rule can delete the session.
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	pruner := newTestStoreAt(t, path)
	// A session that is old enough is deleted: the prune's now is far
	// past the session's last record, and the age rule marks it.
	result, err := pruner.Prune(ctx, session.Policy{MaxAge: time.Hour, Now: time.Now().Add(2 * time.Hour)})
	if err != nil {
		t.Fatalf("pruning: %v", err)
	}
	if len(result.Deleted) != 1 || result.Deleted[0].ID != "s1" {
		t.Errorf("the prune deleted %+v, want the one session s1", result.Deleted)
	}
}

// TestReadRecordsReturnsThemInOrder covers the read side: the records
// are read back in the order they were written.
func TestReadRecordsReturnsThemInOrder(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Append(ctx, toolCall("r1", 1, "r1", "bash")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	recs, err := store.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	names := recordNames(recs)
	want := []string{"session.created", "run.started", "tool.call"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("the session holds %v, want %v", names, want)
	}
}

// TestAnAppendAfterTheStoreCloseIsRefused covers the store's backstop:
// a write after the close is refused.
func TestAnAppendAfterTheStoreCloseIsRefused(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	if err := store.Append(ctx, runStarted("r2")); err == nil {
		t.Fatal("the append after the close was accepted")
	}
}

// TestADurableSessionCrashContinuesViaThePlanner covers the durable
// recovery: a session that was left unsettled is planned for a
// continuation, which the load returns as the session's plan.
func TestADurableSessionCrashContinuesViaThePlanner(t *testing.T) {
	path, store := newTestStore(t)
	ctx := context.Background()

	header := createdRecord("s1")
	header.Mode = string(session.ModeDurable)
	if _, err := store.Create(ctx, header); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	// A read-only action on a side-effecting tool must replay as a read.
	call := toolCall("r1", 1, "r1", "bash")
	call.Class = core.ClassReadOnly
	for _, rec := range []core.Record{runStarted("r1"), call} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	// A new store over the same database loads the session and plans
	// the continuation.
	other := newTestStoreAt(t, path)
	loaded, err := other.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	if loaded.Metadata.Mode != session.ModeDurable {
		t.Errorf("the loaded mode is %q, want %q", loaded.Metadata.Mode, session.ModeDurable)
	}
	if loaded.Continuation == nil {
		t.Fatal("the load planned no continuation, want the run to continue")
	}
	if calls := loaded.Continuation.ReplayCalls; len(calls) != 1 || calls[0].Reason != session.PlanReasonReadOnly || calls[0].Class != core.ClassReadOnly {
		t.Errorf("want one read-only replay, got %+v", calls)
	}
	if loaded.Continuation.RunID != "r1" {
		t.Errorf("the continuation is for %q, want r1", loaded.Continuation.RunID)
	}
}

// TestALiveLeaseBlocksASecondOpen covers the acquire's refusal: a
// session another process holds is refused with ErrSessionLocked.
func TestALiveLeaseBlocksASecondOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: time.Now()}
	store, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}

	other, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	_, err = other.Load(context.Background(), "s1")
	if !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("the second load returned %v, want the session locked", err)
	}
	code, ok := session.CodeOf(err)
	if !ok || code != session.CodeSessionLocked {
		t.Errorf("the failure's code is %q, want %q", code, session.CodeSessionLocked)
	}
}

// TestADefaultStoreRefusesASecondOpen covers the default authority: a
// store opened with no lease options still opens its session with a
// lease, so a second store over the same database is refused the
// session, and the owner keeps writing through it.
func TestADefaultStoreRefusesASecondOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	ctx := context.Background()
	owner, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { owner.Close() })
	if _, err := owner.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}

	other, err := New(path)
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	if _, err := other.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("the second load returned %v, want the session locked", err)
	}

	// The owner still holds the session, and its writes still land: the
	// refusal did not fence the owner's lease.
	if err := owner.open.owner.CheckHeld(); err != nil {
		t.Fatalf("the owner's lease is %v, want it held", err)
	}
	if err := owner.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("the owner's append returned %v, want it to hold", err)
	}
	recs, err := owner.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	names := recordNames(recs)
	want := []string{"session.created", "run.started"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("the session holds %v, want %v", names, want)
	}
}

// TestADefaultStoresLeaseRenewsAndReleases covers the default lease's
// lifecycle: a store opened with no lease options owns the session by a
// lease, a renewal extends it, and the close releases it and ends the
// heartbeat.
func TestADefaultStoresLeaseRenewsAndReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	// The clock is far from wall time, so a lease stamped from
	// time.Now rather than the store's clock fails the expiry
	// assertion instead of passing it.
	clk := &testClock{t: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}
	store, err := New(path, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	authority := store.open.owner
	if authority == nil {
		t.Fatal("the default store opened the session with no owner, want a lease")
	}
	if authority.ttl != session.DefaultLeaseTTL {
		t.Errorf("the default lease's TTL is %s, want %s", authority.ttl, session.DefaultLeaseTTL)
	}
	if err := authority.CheckHeld(); err != nil {
		t.Fatalf("the default store's lease is %v, want it held", err)
	}
	// The session's lease is live, and it expires when its TTL runs out.
	if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
		t.Fatalf("the default lease is live = %v, %v, want it live", live, err)
	}
	clk.expire(authority)
	if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || live {
		t.Fatalf("the lease is live = %v, %v after its TTL, want it expired", live, err)
	}
	// A renewal is the tick the heartbeat runs: it puts the lease back on
	// its full TTL.
	authority.heartbeatTick()
	if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
		t.Fatalf("the renewed lease is live = %v, %v, want it live", live, err)
	}
	// The renewal stamps the expiry from the store's clock too: one
	// stamped from wall time would be far past the clock the store reads
	// leases on.
	var expiresAt string
	if err := store.db.QueryRow(`SELECT expires_at FROM leases WHERE session_id = ?`, "s1").Scan(&expiresAt); err != nil {
		t.Fatalf("reading the renewed lease's expiry: %v", err)
	}
	renewedExpires, err := time.Parse(time.RFC3339Nano, expiresAt)
	if err != nil {
		t.Fatalf("parsing the renewed lease's expiry: %v", err)
	}
	if want := clk.Now().Add(session.DefaultLeaseTTL); !renewedExpires.Equal(want) {
		t.Errorf("the renewed lease expires at %s, want %s: the renewal runs on the store's clock", renewedExpires, want)
	}
	// The close releases the lease and ends the heartbeat.
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store returned %v, want nil", err)
	}
	select {
	case <-authority.done:
	default:
		t.Error("the heartbeat outlived the close")
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopening the database: %v", err)
	}
	defer reopened.Close()
	if live, err := LeaseLocked(reopened, "s1", clk.Now()); err != nil || live {
		t.Errorf("the lease is live = %v, %v after the close, want it released", live, err)
	}
}

// TestACloseWaitsForATickInFlight covers the release's wait: a close
// does not return while a heartbeat tick can still write, and it returns
// once the tick is done.
func TestACloseWaitsForATickInFlight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path, WithLeaseOptions(LeaseOptions{HeartbeatInterval: 5 * time.Millisecond}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	authority := store.open.owner

	// The tick is held before it touches the database, so the close has
	// nothing to wait for but the tick itself.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	authority.mu.Lock()
	authority.tickHook = func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	authority.mu.Unlock()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat did not enter the hooked tick within 5s")
	}

	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("the close returned %v while a tick was in flight, want it to wait", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("the close returned %v after the tick ended, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the close did not return after the tick ended")
	}
}

// TestAnExpiredLeaseIsTakenOverWithAWarning covers the takeover: a
// lease that has expired is taken over, and the takeover carries a
// warning naming the previous owner and its expiry.
func TestAnExpiredLeaseIsTakenOverWithAWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: time.Now()}
	store, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	clk.expire(store.open.owner)

	// A second owner takes over.
	other, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	if _, err := other.Load(context.Background(), "s1"); err != nil {
		t.Fatalf("taking over the session: %v", err)
	}
	if other.open.owner.Warning() == "" {
		t.Error("the takeover carries no warning, want one naming the previous owner")
	}
	if !strings.Contains(other.open.owner.Warning(), "owner1") {
		t.Errorf("the warning is %q, want it to name owner1", other.open.owner.Warning())
	}
}

// TestLocalWritesFenceOnTheLeaseClock covers the fence's clock. Local
// create, append and recovery writes check lease expiry on the lease
// authority's clock. Record timestamps stay on the store clock.
func TestLocalWritesFenceOnTheLeaseClock(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	newStore := func(t *testing.T, storeClk, leaseClk *testClock) *Store {
		t.Helper()
		path := filepath.Join(t.TempDir(), "test.db")
		store, err := New(path,
			WithClock(storeClk.Now),
			WithLeaseOptions(LeaseOptions{TTL: 10 * time.Second, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: leaseClk.Now}))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		return store
	}

	t.Run("lease clock ahead fences append", func(t *testing.T) {
		storeClk := &testClock{t: start}
		leaseClk := &testClock{t: start}
		store := newStore(t, storeClk, leaseClk)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		// The lease clock passes the TTL while the store clock still
		// reads inside it.
		leaseClk.Advance(11 * time.Second)
		if err := store.Append(ctx, runStarted("r1")); !errors.Is(err, session.ErrLeaseLost) {
			t.Errorf("the append on an expired lease clock returned %v, want the lease lost", err)
		}
		recs, err := store.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if len(recs) != 1 {
			t.Errorf("the session holds %d records, want only the header", len(recs))
		}
	})

	t.Run("lease clock ahead fences recovery", func(t *testing.T) {
		storeClk := &testClock{t: start}
		leaseClk := &testClock{t: start}
		store := newStore(t, storeClk, leaseClk)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		sink, err := store.makeSink(ctx, "s1", store.open.owner)
		if err != nil {
			t.Fatalf("making the recovery sink: %v", err)
		}
		leaseClk.Advance(11 * time.Second)
		if err := sink.Append(ctx, runStarted("r1")); !errors.Is(err, session.ErrLeaseLost) {
			t.Errorf("the recovery append on an expired lease clock returned %v, want the lease lost", err)
		}
		recs, err := store.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if len(recs) != 1 {
			t.Errorf("the session holds %d records, want only the header", len(recs))
		}
	})

	t.Run("store clock ahead keeps the lease live", func(t *testing.T) {
		leaseClk := &testClock{t: start}
		storeClk := &testClock{t: start}
		store := newStore(t, storeClk, leaseClk)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		// The store clock passes the TTL while the lease clock stays
		// inside it, so the writes hold and their timestamps follow the
		// store clock.
		storeClk.Advance(time.Hour)
		wantTS := storeClk.Now().UTC().Format(time.RFC3339Nano)
		if err := store.Append(ctx, runStarted("r1")); err != nil {
			t.Errorf("the append on a live lease clock returned %v, want nil", err)
		}
		sink, err := store.makeSink(ctx, "s1", store.open.owner)
		if err != nil {
			t.Fatalf("making the recovery sink: %v", err)
		}
		if err := sink.Append(ctx, runStarted("r2")); err != nil {
			t.Errorf("the recovery append on a live lease clock returned %v, want nil", err)
		}
		recs, err := store.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if len(recs) != 3 {
			t.Fatalf("the session holds %d records, want 3", len(recs))
		}
		for i, rec := range recs[1:] {
			if rec.Meta().TS != wantTS {
				t.Errorf("record %d carries timestamp %q, want the store clock %q", i+1, rec.Meta().TS, wantTS)
			}
		}
	})

	t.Run("create fences on the lease clock", func(t *testing.T) {
		storeClk := &testClock{t: start}
		leaseClk := &testClock{t: start}
		store := newStore(t, storeClk, leaseClk)
		entered := make(chan struct{})
		gate := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gate) }) }
		beforeWriteTransaction = func() {
			close(entered)
			<-gate
		}
		t.Cleanup(func() {
			release()
			beforeWriteTransaction = nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := store.Create(ctx, createdRecord("s1"))
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			release()
			t.Fatal("the create did not reach the transaction hook")
		}
		// The lease clock passes the TTL after the lease is acquired.
		// The header transaction then checks it, while the store clock
		// still reads inside the TTL.
		leaseClk.Advance(11 * time.Second)
		release()
		if err := <-done; !errors.Is(err, session.ErrLeaseLost) {
			t.Errorf("the create on an expired lease clock returned %v, want the lease lost", err)
		}
		var sessions, records int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
			t.Fatalf("counting sessions: %v", err)
		}
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&records); err != nil {
			t.Fatalf("counting records: %v", err)
		}
		if sessions != 0 || records != 0 {
			t.Errorf("the fenced create left %d sessions and %d records, want none", sessions, records)
		}
	})

	t.Run("create stamps on the store clock", func(t *testing.T) {
		leaseClk := &testClock{t: start}
		storeClk := &testClock{t: start}
		store := newStore(t, storeClk, leaseClk)
		// The store clock is past the TTL while the lease clock is not:
		// the lease stays live, and the header timestamp is the store's.
		storeClk.Advance(time.Hour)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("the create on a live lease clock returned %v, want nil", err)
		}
		recs, err := store.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if want := storeClk.Now().UTC().Format(time.RFC3339Nano); recs[0].Meta().TS != want {
			t.Errorf("the header timestamp = %q, want the store clock %q", recs[0].Meta().TS, want)
		}
		var expiresAt string
		if err := store.db.QueryRow(`SELECT expires_at FROM leases WHERE session_id = ?`, "s1").Scan(&expiresAt); err != nil {
			t.Fatalf("reading the lease expiry: %v", err)
		}
		if want := leaseClk.Now().Add(10 * time.Second).Format(time.RFC3339Nano); expiresAt != want {
			t.Errorf("the lease expiry = %q, want the lease clock's %q", expiresAt, want)
		}
	})
}

// TestLocalLivenessReadsTheLeaseClock covers listing, discard and prune
// liveness: they read the lease authority's clock, the same clock
// acquisition and writes read. Record timestamps and default retention
// stay on the store clock.
func TestLocalLivenessReadsTheLeaseClock(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	leaseClk := &testClock{t: start}
	storeClk := &testClock{t: start}
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path,
		WithClock(storeClk.Now),
		WithLeaseOptions(LeaseOptions{TTL: 10 * time.Second, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: leaseClk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	// The store clock moves a day ahead while the lease clock stays
	// inside the live 10-second lease.
	storeClk.Advance(24 * time.Hour)

	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].ID != "s1" || !list[0].Locked {
		t.Errorf("list = %+v, want s1 locked", list)
	}
	if err := store.Discard(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Errorf("discarding the live-leased session returned %v, want the session locked", err)
	}
	result, err := store.Prune(ctx, session.Policy{MaxAge: time.Hour})
	if err != nil {
		t.Fatalf("pruning: %v", err)
	}
	if len(result.Deleted) != 0 {
		t.Errorf("prune deleted %+v, want none", result.Deleted)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].ID != "s1" {
		t.Errorf("prune skipped %+v, want s1", result.Skipped)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Errorf("the subsequent append returned %v, want nil", err)
	}
	recs, err := store.ReadRecords(ctx)
	if err != nil || len(recs) != 2 {
		t.Errorf("records after the append = %d, %v; want the header and run.started", len(recs), err)
	}
}

// TestAFencedOwnersAppendFailsWithLeaseLost covers the fencing: a write
// through a store whose lease was taken over fails with ErrLeaseLost,
// and it writes nothing.
func TestAFencedOwnersAppendFailsWithLeaseLost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: time.Now()}
	store, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	first := store.open.owner
	clk.expire(first)
	// A second owner takes over.
	other, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	if _, err := other.Load(context.Background(), "s1"); err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	first.heartbeatTick()
	if !first.isLost() {
		t.Fatal("the former owner's heartbeat missed the takeover")
	}
	// The fenced former owner's writes fail, and they write nothing.
	if err := store.Append(context.Background(), runStarted("r1")); !errors.Is(err, session.ErrLeaseLost) {
		t.Errorf("the fenced append returned %v, want the lease lost", err)
	}
	if err := store.Flush(context.Background()); !errors.Is(err, session.ErrLeaseLost) {
		t.Errorf("the fenced flush returned %v, want the lease lost", err)
	}
	// The fenced write wrote nothing: the session holds only the header.
	recs, err := store.ReadRecords(context.Background())
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	if len(recs) != 1 {
		t.Errorf("the session holds %d records, want only the header", len(recs))
	}
}

// TestAForeignTokenReleaseNeverDeletesAnotherAcquisitionsLease covers
// the release's promise: a release of a fenced former owner never
// deletes a new owner's lease.
func TestAForeignTokenReleaseNeverDeletesAnotherAcquisitionsLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: time.Now()}
	store, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	clk.expire(store.open.owner)
	// A second owner takes over.
	other, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	if _, err := other.Load(context.Background(), "s1"); err != nil {
		t.Fatalf("taking over the session: %v", err)
	}
	// The fenced former owner releases late.
	if err := store.Close(); err != nil {
		t.Fatalf("the late release returned %v, want nil", err)
	}
	// The new owner's lease is intact: it can still write.
	if err := other.Append(context.Background(), runStarted("r1")); err != nil {
		t.Errorf("the new owner's append returned %v, want it to hold", err)
	}
}

// TestAPruneSkipsALiveLeasedSessionAndTakesAnExpiredOne covers the
// prune's lease liveness: a live-leased session is skipped, and an
// expired-leased session is deleted.
func TestAPruneSkipsALiveLeasedSessionAndTakesAnExpiredOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	pruneNow := time.Now()
	// The sessions are old through the store's own clock: the store
	// stamps a session's records itself, so an old session is one the
	// store's clock says was created two hours ago.
	aged := pruneNow.Add(-2 * time.Hour)
	clk := &testClock{t: aged}

	// The live-leased session: a lease whose TTL still has an hour to
	// run, so it stays live at the prune's now. The store's own clock
	// ages it too, because the store stamps a session's records itself.
	live, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 3 * time.Hour, OwnerID: "live", Now: clk.Now}), WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the live store: %v", err)
	}
	t.Cleanup(func() { live.Close() })
	if _, err := live.Create(context.Background(), createdRecord("live")); err != nil {
		t.Fatalf("creating the live session: %v", err)
	}

	// The expired-leased session: a short TTL on the same aged clock,
	// so the lease expired long before the prune's now.
	expClk := &testClock{t: aged}
	exp, err := New(path, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "expired", Now: expClk.Now}), WithClock(expClk.Now))
	if err != nil {
		t.Fatalf("opening the expired store: %v", err)
	}
	t.Cleanup(func() { exp.Close() })
	if _, err := exp.Create(context.Background(), createdRecord("expired")); err != nil {
		t.Fatalf("creating the expired session: %v", err)
	}
	// The expired owner dies: the heartbeat stops, but the lease
	// remains, and it is expired (pruneNow is past its expiry).
	exp.open.owner.markLost()

	// Prune: the live-leased session is skipped, and the
	// expired-leased session is deleted.
	pruneStore, err := New(path, WithClock(func() time.Time { return pruneNow }))
	if err != nil {
		t.Fatalf("opening the prune store: %v", err)
	}
	t.Cleanup(func() { pruneStore.Close() })
	result, err := pruneStore.Prune(context.Background(), session.Policy{MaxAge: time.Hour, Now: pruneNow})
	if err != nil {
		t.Fatalf("pruning: %v", err)
	}
	deleted := false
	for _, sum := range result.Deleted {
		if sum.ID == "expired" {
			deleted = true
		}
	}
	if !deleted {
		t.Errorf("the expired session was not deleted, want it deleted")
	}
	skipped := false
	for _, sum := range result.Skipped {
		if sum.ID == "live" {
			skipped = true
		}
	}
	if !skipped {
		t.Errorf("the live session was not skipped, want it skipped")
	}
}

// TestTheDatabaseFilesArePrivate covers the database's permissions: the
// database and the WAL files the driver keeps beside it hold the user's
// conversation, so they are private to the owner, like the file store's
// logs.
func TestTheDatabaseFilesArePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX permission bits")
	}
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("reading %s: %v", p, err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s has mode %04o, want 0600", filepath.Base(p), got)
		}
	}
}

// TestTheStoreNamesItsDirectory covers the seam: the store's sessions
// live in the database's directory, so StoreDir answers for a sqlite store
// the way it does for the file store, and the wire and the fault logs read
// the one seam.
func TestTheStoreNamesItsDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if got := session.StoreDir(store); got != filepath.Dir(path) {
		t.Errorf("the store's directory is %q, want %q", got, filepath.Dir(path))
	}
}

// TestASymlinkedSiblingIsRefused covers the private files' refusal: a
// WAL sibling that is a symlink would make the store chmod and write
// through to a file it does not own, so the open refuses it.
func TestASymlinkedSiblingIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("not the store's"), 0o644); err != nil {
		t.Fatalf("writing the victim file: %v", err)
	}
	// The victim's mode is set, not inherited: a wide mode is what a
	// chmod through the link would narrow, whatever the umask.
	wantMode := os.FileMode(0o644)
	if err := os.Chmod(victim, wantMode); err != nil {
		t.Fatalf("setting the victim's mode: %v", err)
	}
	if err := os.Symlink(victim, path+"-wal"); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	if _, err := New(path); err == nil {
		t.Fatal("the store opened over a symlinked sibling, want an error")
	}
	data, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("reading the victim file: %v", err)
	}
	if string(data) != "not the store's" {
		t.Errorf("the victim holds %q, want it untouched", data)
	}
	after, err := os.Stat(victim)
	if err != nil {
		t.Fatalf("reading the victim's mode: %v", err)
	}
	if runtime.GOOS != "windows" {
		if got := after.Mode().Perm(); got != wantMode {
			t.Errorf("the victim has mode %04o, want its own %04o", got, wantMode)
		}
	}
}

// TestADatabasePathIsOpenedLiterally covers the file URI. A directory
// name carrying ?, #, % or a space names one literal database file, with
// the WAL and synchronous pragmas in effect. A concatenated DSN would
// split the path at the first ? or #, open a sibling of the intended
// directory instead, and lose the pragmas.
func TestADatabasePathIsOpenedLiterally(t *testing.T) {
	for _, name := range []string{"state?one", "state#one", "state%one", "state%23one", "state one"} {
		if runtime.GOOS == "windows" && strings.Contains(name, "?") {
			// ? is illegal in an NTFS file name.
			continue
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("creating the session directory: %v", err)
			}
			path := filepath.Join(dir, "sessions.db")
			db, err := Open(path)
			if err != nil {
				t.Fatalf("opening the database: %v", err)
			}
			defer db.Close()

			var journalMode string
			if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
				t.Fatalf("reading journal_mode: %v", err)
			}
			if journalMode != "wal" {
				t.Errorf("journal_mode is %q, want wal", journalMode)
			}
			var synchronous int
			if err := db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err != nil {
				t.Fatalf("reading synchronous: %v", err)
			}
			if synchronous != 2 {
				t.Errorf("synchronous is %d, want 2 (FULL)", synchronous)
			}

			if _, err := os.Stat(path); err != nil {
				t.Fatalf("statting the literal database path: %v", err)
			}
			rootEntries, err := os.ReadDir(root)
			if err != nil {
				t.Fatalf("reading the parent directory: %v", err)
			}
			if len(rootEntries) != 1 || rootEntries[0].Name() != name {
				t.Errorf("the parent directory holds %v, want only the session directory", rootEntries)
			}
			dirEntries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("reading the session directory: %v", err)
			}
			for _, entry := range dirEntries {
				switch entry.Name() {
				case "sessions.db", "sessions.db-wal", "sessions.db-shm":
				default:
					t.Errorf("the session directory holds unexpected %q", entry.Name())
				}
			}
		})
	}
}

// TestADoubleSlashAbsolutePathOpensItsDatabase covers the URI authority
// edge: a path that begins with // names the same local file, not a URI
// authority, so it opens the literal database instead of failing the file
// URI.
func TestADoubleSlashAbsolutePathOpensItsDatabase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX double-slash absolute path")
	}
	root := t.TempDir()
	path := "/" + filepath.Join(root, "state?one", "sessions.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("creating the session directory: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("opening the database: %v", err)
	}
	defer db.Close()
	if _, err := os.Stat(filepath.Clean(path)); err != nil {
		t.Fatalf("statting the literal database path: %v", err)
	}
}

// TestAnExistingDatabasesWidePermissionsAreNarrowed covers a database an
// older run left readable: reopening it corrects the mode.
func TestAnExistingDatabasesWidePermissionsAreNarrowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX permission bits")
	}
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("widening the database's mode: %v", err)
	}

	reopened, err := New(path)
	if err != nil {
		t.Fatalf("reopening the store: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("reading the database's mode: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("the reopened database has mode %04o, want 0600", got)
	}
}

// TestConcurrentOpensMigrateOnce covers the migration's race: several
// stores opened at once on a fresh database all migrate it, and none of
// them fails on the version row.
//
// The race is statistical: the repetition makes a regression near-certain
// to trip it.
func TestConcurrentOpensMigrateOnce(t *testing.T) {
	const (
		databases = 10
		openers   = 8
	)
	ctx := context.Background()
	var path string
	for d := 0; d < databases; d++ {
		path = filepath.Join(t.TempDir(), "test.db")
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, openers)
		stores := make([]*Store, openers)
		for i := 0; i < openers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				stores[i], errs[i] = New(path)
			}(i)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("database %d, opener %d: %v", d, i, err)
			}
			if err := stores[i].Close(); err != nil {
				t.Fatalf("database %d, closing opener %d: %v", d, i, err)
			}
		}
	}

	// The schema is whole: a store opened on the last migrated database
	// creates a session and reads it back.
	store := newTestStoreAt(t, path)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating a session on the migrated database: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending on the migrated database: %v", err)
	}
	recs, err := store.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the migrated database's records: %v", err)
	}
	names := recordNames(recs)
	want := []string{"session.created", "run.started"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("the migrated database holds %v, want %v", names, want)
	}
}

// TestAnAppendAfterALoadContinuesTheSequence covers the open session's
// running sequence: a session loaded with records continues their
// numbering, and every record's stamp is the one the store's count
// produced.
func TestAnAppendAfterALoadContinuesTheSequence(t *testing.T) {
	path, store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	other := newTestStoreAt(t, path)
	if _, err := other.Load(ctx, "s1"); err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	if err := other.Append(ctx, runStarted("r2")); err != nil {
		t.Fatalf("appending after the load: %v", err)
	}
	recs, err := other.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	names := recordNames(recs)
	want := []string{"session.created", "run.started", "run.settled", "run.started"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("the session holds %v, want %v", names, want)
	}
	for i, rec := range recs {
		if got, want := rec.Meta().Seq, int64(i+1); got != want {
			t.Errorf("the record %d is stamped %d, want %d", i, got, want)
		}
	}
}

// TestAListingCarriesTheSessionName covers the SQLite store's
// projection: the listing holds the name the latest session.named record
// set, and an empty record clears it.
func TestAListingCarriesTheSessionName(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, name := range []string{"first", "second"} {
		if err := store.Append(ctx, &core.SessionNamedRecord{
			RecordMeta: core.NewRecordMeta("session.named"),
			Name:       name,
			NamedAt:    "2026-10-20T00:00:01Z",
		}); err != nil {
			t.Fatalf("appending the name %q: %v", name, err)
		}
	}
	summaries, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(summaries) != 1 || summaries[0].Name != "second" {
		t.Fatalf("the listing is %+v, want one session named second", summaries)
	}

	if err := store.Append(ctx, &core.SessionNamedRecord{
		RecordMeta: core.NewRecordMeta("session.named"),
		NamedAt:    "2026-10-20T00:00:02Z",
	}); err != nil {
		t.Fatalf("clearing the name: %v", err)
	}
	summaries, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if summaries[0].Name != "" {
		t.Errorf("the cleared session is listed as %q, want no name", summaries[0].Name)
	}
}

// TestAListingCarriesTheLastSettledRun covers the SQLite store's
// projection: the listing names the session's last settled run, with
// its reason and its settle time. The settle time is the record's
// own, not the envelope's append time.
func TestAListingCarriesTheLastSettledRun(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r5")); err != nil {
		t.Fatalf("appending the run start: %v", err)
	}
	if err := store.Append(ctx, &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      "r5",
		Reason:     core.ReasonEndTurn,
		SettledAt:  "2026-10-20T12:00:02Z",
	}); err != nil {
		t.Fatalf("appending the settled run: %v", err)
	}
	summaries, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("the store lists %d sessions, want 1", len(summaries))
	}
	got := summaries[0]
	if got.LastRunID != "r5" {
		t.Errorf("the last run is %q, want r5", got.LastRunID)
	}
	if got.LastReason != "end_turn" {
		t.Errorf("the last reason is %q, want end_turn", got.LastReason)
	}
	if !got.LastSettledAt.Equal(time.Date(2026, 10, 20, 12, 0, 2, 0, time.UTC)) {
		t.Errorf("the last settled at is %s, want 2026-10-20T12:00:02Z", got.LastSettledAt)
	}
}
