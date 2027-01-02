// Package storetest holds the store contract every session store backend
// runs.
//
// The contract is the behavior a caller of session.Store relies on. A
// session round-trips, and metadata reads take no authority. A live
// lease refuses a second worker. An expired lease is taken over with a
// warning and fences its former owner. Listings and prunes follow the
// shared projection and policy, and warnings reach Loaded.Warnings.
// Every case runs against the file store, the SQLite store and the
// remote store with an in-process service, so the three backends cannot
// drift.
//
// The package imports only the standard library, the core package and
// the session package. The backends' own tests supply the factories, so
// this package never links a store implementation or the network.
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

const (
	// LeaseTTL is the lease TTL every contract store opens with.
	LeaseTTL = 50 * time.Millisecond
	// HeartbeatInterval is long enough that no heartbeat ticks during a
	// test. A lease expires only when the shared clock advances, and a
	// fenced store observes its loss through ObserveLoss.
	HeartbeatInterval = time.Hour
)

// Clock is a fake clock the contract suite moves.
//
// The clock is guarded because a store's heartbeat goroutine reads it
// while the test advances it.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a clock starting at a fixed whole second, so a
// takeover warning names the same expiry time whatever the backend.
func NewClock() *Clock {
	return &Clock{t: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
}

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// StoreOptions set a store's recovery comparison inputs beyond the
// shared clock and lease options.
type StoreOptions struct {
	// Build names the binary the store compares a session's build
	// against.
	Build core.BuildInfo
	// SettingsHash is the settings hash the store compares a session's
	// against.
	SettingsHash string
}

// Factory starts one backend's contract run. RunContract calls Fresh once
// per subtest, so each subtest gets a fresh medium, a shared fake clock
// and its own owner identities.
type Factory interface {
	// Fresh returns a medium over a fresh backend store for one subtest.
	Fresh(t *testing.T) Medium
}

// Medium is one subtest's backend: a fresh store medium, a shared fake
// clock and the deterministic lease controls the contract needs.
type Medium interface {
	// Now returns the shared fake clock's current time.
	Now() time.Time
	// Advance moves the shared fake clock forward.
	Advance(d time.Duration)
	// Open opens a store over the medium for ownerID. The store opens
	// sessions with LeaseOptions{TTL: LeaseTTL, HeartbeatInterval:
	// HeartbeatInterval, OwnerID: ownerID, Now: Now} and is closed when
	// the test ends.
	Open(t *testing.T, ownerID string, opts ...StoreOptions) session.Store
	// ObserveLoss drives a fenced store's lease renewal and waits for
	// its loss notification. A backend whose lease learns of a takeover
	// from its own renewal needs it before the fenced-write assertions.
	ObserveLoss(t *testing.T, store session.Store)
	// ImmediateStaleRejection reports whether a stale owner's write is
	// refused without the store first observing its loss through a
	// renewal.
	ImmediateStaleRejection() bool
}

// RunContract runs every portable store scenario against the backend f.
func RunContract(t *testing.T, f Factory) {
	t.Helper()

	t.Run("a session round-trips through the store", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		id, err := a.Create(ctx, createdRecord("s1"))
		if err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if id != "s1" {
			t.Errorf("the session's id is %q, want s1", id)
		}
		for _, rec := range []core.Record{runStarted("r1"), toolCall("r1", 1, "r1", "bash"), toolResult("r1", 1, "r1", "bash", core.OutcomeOK), runSettled("r1")} {
			if err := a.Append(ctx, rec); err != nil {
				t.Fatalf("appending %s: %v", rec.Meta().Record, err)
			}
		}
		if err := a.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}

		b := f.Open(t, "owner-b")
		loaded, err := b.Load(ctx, "s1")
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
		if loaded.Metadata.Build.Name != "poo" {
			t.Errorf("the build is %q, want poo", loaded.Metadata.Build.Name)
		}
		if loaded.RecoveredTail {
			t.Error("the load reports a recovered tail, want none")
		}
		if len(loaded.Jobs) != 0 {
			t.Errorf("the load queues %d job results, want none", len(loaded.Jobs))
		}
		if len(loaded.Warnings) != 0 {
			t.Errorf("a clean load warns %q, want nothing", loaded.Warnings)
		}
	})

	t.Run("metadata is read without opening the session", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}

		probe := f.Open(t, "probe")
		meta, err := probe.Metadata(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the metadata: %v", err)
		}
		if meta.SessionID != "s1" || meta.Mode != session.ModeLogged || meta.ContextLimit != 32768 {
			t.Errorf("metadata = %+v, want s1 logged with context limit 32768", meta)
		}
		if len(meta.Tools) != 2 || meta.Tools[0].Name != "bash" || meta.Tools[1].Name != "read" {
			t.Errorf("the session's tools are %v, want bash and read", meta.Tools)
		}
		if _, err := probe.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
			t.Errorf("the probe's load returned %v, want the session locked", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Errorf("the owner's append after the probe returned %v, want it to hold", err)
		}
	})

	t.Run("metadata reports a missing or invalid session", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Metadata(ctx, "missing"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("the missing session's metadata read is %v, want %v", err, session.ErrSessionNotFound)
		}
		if _, err := a.Metadata(ctx, "../outside"); !errors.Is(err, session.ErrInvalidSessionID) {
			t.Errorf("the invalid session's metadata read is %v, want %v", err, session.ErrInvalidSessionID)
		}
		if _, err := a.Load(ctx, "missing"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("loading a missing session returned %v, want %v", err, session.ErrSessionNotFound)
		}
	})

	t.Run("a pending run is reported", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		for _, rec := range []core.Record{runStarted("r1"), toolCall("r1", 1, "r1", "bash")} {
			if err := a.Append(ctx, rec); err != nil {
				t.Fatalf("appending %s: %v", rec.Meta().Record, err)
			}
		}
		recs, err := a.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if want := []string{"session.created", "run.started", "tool.call"}; strings.Join(recordNames(recs), ",") != strings.Join(want, ",") {
			t.Errorf("the session holds %v, want %v", recordNames(recs), want)
		}

		probe := f.Open(t, "probe")
		pend, err := probe.Pending(ctx, "s1")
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
	})

	t.Run("the listing names the session", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending: %v", err)
		}
		summaries, err := a.List(ctx)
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
		if !summaries[0].Locked {
			t.Error("the live-leased session is listed unlocked, want locked")
		}
	})

	t.Run("the listing carries the session name", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		for _, name := range []string{"first", "second"} {
			if err := a.Append(ctx, sessionNamed(name)); err != nil {
				t.Fatalf("appending the name %q: %v", name, err)
			}
		}
		summaries, err := a.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(summaries) != 1 || summaries[0].Name != "second" {
			t.Fatalf("the listing is %+v, want one session named second", summaries)
		}
		if err := a.Append(ctx, sessionNamed("")); err != nil {
			t.Fatalf("clearing the name: %v", err)
		}
		summaries, err = a.List(ctx)
		if err != nil {
			t.Fatalf("listing after the clear: %v", err)
		}
		if summaries[0].Name != "" {
			t.Errorf("the cleared session is listed as %q, want no name", summaries[0].Name)
		}
	})

	t.Run("the listing carries the last settled run", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r5")); err != nil {
			t.Fatalf("appending the run start: %v", err)
		}
		if err := a.Append(ctx, &core.RunSettledRecord{
			RecordMeta: core.NewRecordMeta("run.settled"),
			RunID:      "r5",
			Reason:     core.ReasonEndTurn,
			Detail:     core.SettleDetail{Source: "model"},
			SettledAt:  "2026-10-20T12:00:02Z",
		}); err != nil {
			t.Fatalf("appending the settled run: %v", err)
		}
		summaries, err := a.List(ctx)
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
		if want := time.Date(2026, 10, 20, 12, 0, 2, 0, time.UTC); !got.LastSettledAt.Equal(want) {
			t.Errorf("the last settled at is %s, want %s", got.LastSettledAt, want)
		}
	})

	t.Run("duplicate creation is refused after the original owner releases", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}
		b := f.Open(t, "owner-b")
		_, err := b.Create(ctx, createdRecord("s1"))
		if err == nil {
			t.Fatal("the second creation succeeded, want it refused")
		}
		requireCode(t, err, session.CodeSessionExists)
	})

	t.Run("a clean lease release leaves no takeover warning", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending: %v", err)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("releasing the lease: %v", err)
		}
		b := f.Open(t, "owner-b")
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("loading the released session: %v", err)
		}
		if len(loaded.Warnings) != 0 {
			t.Errorf("the load after a clean release warns %q, want nothing", loaded.Warnings)
		}
		if err := b.Append(ctx, runSettled("r1")); err != nil {
			t.Errorf("the new owner's append returned %v, want nil", err)
		}
	})

	t.Run("a live lease refuses a second worker", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		b := f.Open(t, "owner-b")
		_, err := b.Load(ctx, "s1")
		if !errors.Is(err, session.ErrSessionLocked) {
			t.Fatalf("the second load returned %v, want the session locked", err)
		}
		requireCode(t, err, session.CodeSessionLocked)
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("the owner's append returned %v, want it to hold", err)
		}
		recs, err := a.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if names := recordNames(recs); strings.Join(names, ",") != "session.created,run.started" {
			t.Errorf("the session holds %v, want the header and run.started", names)
		}
	})

	t.Run("an expired lease is taken over with a warning and fences the former owner", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		start := f.Now()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		f.Advance(LeaseTTL + 10*time.Millisecond)

		b := f.Open(t, "owner-b")
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("taking over the session: %v", err)
		}
		want := session.LeaseTakeoverWarning("owner-a", start.Add(LeaseTTL))
		if !contains(loaded.Warnings, want) {
			t.Fatalf("warnings = %q, want the takeover warning %q", loaded.Warnings, want)
		}
		if err := b.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("the new owner's append: %v", err)
		}
		before, err := b.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}

		// The former owner's write is refused. A backend whose lease
		// learns of the takeover from its own renewal needs the renewal
		// first. One whose stale token is refused immediately proves the
		// refusal without a renewal.
		var fenced error
		if f.ImmediateStaleRejection() {
			fenced = a.Append(ctx, note("late"))
		} else {
			f.ObserveLoss(t, a)
			fenced = a.Append(ctx, note("late"))
		}
		if !errors.Is(fenced, session.ErrLeaseLost) {
			t.Fatalf("the former owner's append returned %v, want the lease lost", fenced)
		}
		f.ObserveLoss(t, a)
		watcher, ok := a.(core.LeaseLostWatch)
		if !ok {
			t.Fatalf("the fenced owner (%T) reports no lease-lost channel", a)
		}
		if lost := watcher.LeaseLost(); lost == nil {
			t.Fatal("the fenced owner reports no lease-lost channel")
		} else {
			select {
			case <-lost:
			default:
				t.Error("the fenced owner's lease-lost channel is open, want it closed")
			}
		}
		if err := a.Flush(ctx); !errors.Is(err, session.ErrLeaseLost) {
			t.Errorf("the fenced owner's flush returned %v, want the lease lost", err)
		}
		after, err := b.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records after the fenced write: %v", err)
		}
		if len(after) != len(before) {
			t.Errorf("the fenced owner wrote %d records, want none", len(after)-len(before))
		}
		// The fenced owner's stale release leaves the new owner's lease
		// live.
		if err := a.Close(); err != nil {
			t.Fatalf("the fenced owner's close returned %v, want nil", err)
		}
		if err := b.Append(ctx, runSettled("r1")); err != nil {
			t.Fatalf("the new owner's append after the stale release: %v", err)
		}
		c := f.Open(t, "owner-c")
		if _, err := c.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
			t.Errorf("loading after the stale release returned %v, want the session locked", err)
		}
	})

	t.Run("a prune with no policy fails", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if _, err := a.Prune(ctx, session.Policy{}); !errors.Is(err, session.ErrNoPolicy) {
			t.Errorf("the prune returned %v, want no policy", err)
		}
	})

	t.Run("a prune skips a live-leased session and deletes it after the lease expires", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending: %v", err)
		}

		// The age rule marks the session while its lease is still live.
		f.Advance(10 * time.Millisecond)
		result, err := a.Prune(ctx, session.Policy{MaxAge: time.Millisecond})
		if err != nil {
			t.Fatalf("pruning the live-leased session: %v", err)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want none while the lease is live", result.Deleted)
		}
		if len(result.Skipped) != 1 || result.Skipped[0].ID != "s1" {
			t.Errorf("the prune skipped %+v, want s1", result.Skipped)
		}

		// Once the lease has expired, the session is deleted.
		f.Advance(LeaseTTL)
		result, err = a.Prune(ctx, session.Policy{MaxAge: time.Millisecond})
		if err != nil {
			t.Fatalf("pruning the expired session: %v", err)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "s1" {
			t.Errorf("the prune deleted %+v, want s1", result.Deleted)
		}
		summaries, err := a.List(ctx)
		if err != nil {
			t.Fatalf("listing after the prune: %v", err)
		}
		if len(summaries) != 0 {
			t.Errorf("the store still lists %+v, want none", summaries)
		}
	})

	t.Run("a dry-run prune lists and deletes nothing", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending: %v", err)
		}
		f.Advance(2 * time.Hour)

		result, err := a.Prune(ctx, session.Policy{MaxAge: time.Hour, DryRun: true})
		if err != nil {
			t.Fatalf("the dry-run prune: %v", err)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "s1" {
			t.Errorf("the dry-run prune lists %+v, want s1", result.Deleted)
		}
		summaries, err := a.List(ctx)
		if err != nil {
			t.Fatalf("listing after the dry run: %v", err)
		}
		if len(summaries) != 1 {
			t.Errorf("the dry run deleted the session: the store lists %+v", summaries)
		}

		result, err = a.Prune(ctx, session.Policy{MaxAge: time.Hour})
		if err != nil {
			t.Fatalf("the prune: %v", err)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "s1" {
			t.Errorf("the prune deleted %+v, want s1", result.Deleted)
		}
		summaries, err = a.List(ctx)
		if err != nil {
			t.Fatalf("listing after the prune: %v", err)
		}
		if len(summaries) != 0 {
			t.Errorf("the store still lists %+v, want none", summaries)
		}
	})

	t.Run("a durable session continues through the planner", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		header := createdRecord("s1")
		header.Mode = string(session.ModeDurable)
		if _, err := a.Create(ctx, header); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		call := toolCall("r1", 1, "r1", "bash")
		call.Class = core.ClassReadOnly
		for _, rec := range []core.Record{runStarted("r1"), call} {
			if err := a.Append(ctx, rec); err != nil {
				t.Fatalf("appending %s: %v", rec.Meta().Record, err)
			}
		}
		if err := a.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}

		b := f.Open(t, "owner-b")
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("loading the durable session: %v", err)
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
	})

	t.Run("warnings propagate on load", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		header := createdRecord("s1")
		header.SettingsHash = "settings-hash-a"
		if _, err := a.Create(ctx, header); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending: %v", err)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}

		b := f.Open(t, "owner-b", StoreOptions{Build: core.BuildInfo{Name: "poo", Version: "0.2.0"}, SettingsHash: "settings-hash-b"})
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("loading under the other build and settings: %v", err)
		}
		for _, want := range []string{
			"the session was made by poo 0.1.0, and this build is poo 0.2.0",
			"the settings changed since the session was created",
		} {
			if !contains(loaded.Warnings, want) {
				t.Errorf("warnings = %q, want %q", loaded.Warnings, want)
			}
		}
		if err := b.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}

		c := f.Open(t, "owner-c", StoreOptions{Build: header.Build, SettingsHash: header.SettingsHash})
		clean, err := c.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("loading under the matching build and settings: %v", err)
		}
		if len(clean.Warnings) != 0 {
			t.Errorf("a matching load warns %q, want nothing", clean.Warnings)
		}
	})

	t.Run("record sequences and timestamps continue across a load", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		for _, rec := range []core.Record{runStarted("r1"), runSettled("r1")} {
			if err := a.Append(ctx, rec); err != nil {
				t.Fatalf("appending %s: %v", rec.Meta().Record, err)
			}
		}
		f.Advance(10 * time.Millisecond)
		if err := a.Append(ctx, note("later")); err != nil {
			t.Fatalf("appending the note: %v", err)
		}
		at := f.Now().UTC().Format(time.RFC3339Nano)
		recs, err := a.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if len(recs) != 4 {
			t.Fatalf("the session holds %d records, want 4", len(recs))
		}
		if want := []string{"session.created", "run.started", "run.settled", "message"}; strings.Join(recordNames(recs), ",") != strings.Join(want, ",") {
			t.Errorf("the session holds %v, want %v", recordNames(recs), want)
		}
		if got := recs[3].Meta().TS; got != at {
			t.Errorf("the note's timestamp is %q, want the store clock %q", got, at)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}

		b := f.Open(t, "owner-b")
		if _, err := b.Load(ctx, "s1"); err != nil {
			t.Fatalf("loading the session: %v", err)
		}
		f.Advance(10 * time.Millisecond)
		appendedAt := f.Now().UTC().Format(time.RFC3339Nano)
		if err := b.Append(ctx, runStarted("r2")); err != nil {
			t.Fatalf("appending after the load: %v", err)
		}
		recs, err = b.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the continued records: %v", err)
		}
		if len(recs) != 5 {
			t.Fatalf("the session holds %d records, want 5", len(recs))
		}
		if want := []string{"session.created", "run.started", "run.settled", "message", "run.started"}; strings.Join(recordNames(recs), ",") != strings.Join(want, ",") {
			t.Errorf("the continued session holds %v, want %v", recordNames(recs), want)
		}
		if got := recs[3].Meta().TS; got != at {
			t.Errorf("the restored note's timestamp is %q, want its original store clock %q", got, at)
		}
		if got := recs[4].Meta().TS; got != appendedAt {
			t.Errorf("the appended run's timestamp is %q, want the advanced store clock %q", got, appendedAt)
		}
		for i, rec := range recs {
			if want := int64(i + 1); rec.Meta().Seq != want {
				t.Errorf("record %d is stamped %d, want %d", i, rec.Meta().Seq, want)
			}
		}
	})

	t.Run("an append and a record read with no open session are refused", func(t *testing.T) {
		f := f.Fresh(t)
		ctx := context.Background()
		a := f.Open(t, "owner-a")
		if _, err := a.ReadRecords(ctx); err == nil {
			t.Fatal("the read succeeded on a store with no open session")
		} else {
			requireCode(t, err, session.CodeStoreError)
		}
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := a.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending: %v", err)
		}
		if err := a.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}
		if err := a.Append(ctx, runStarted("r2")); err == nil {
			t.Fatal("the append after the close was accepted")
		} else {
			requireCode(t, err, session.CodeStoreError)
		}
	})
}

// createdRecord returns the header of a logged session.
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

// note returns a message record that names no run.
func note(text string) *core.MessageRecord {
	return &core.MessageRecord{
		RecordMeta: core.NewRecordMeta("message"),
		Turn:       1,
		Role:       "assistant",
		Content:    []core.ContentBlock{{Kind: core.ContentText, Text: text}},
	}
}

// sessionNamed returns a record that names the session.
func sessionNamed(name string) *core.SessionNamedRecord {
	return &core.SessionNamedRecord{
		RecordMeta: core.NewRecordMeta("session.named"),
		Name:       name,
		NamedAt:    "2026-10-20T00:00:01Z",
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

// contains reports whether values holds want.
func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// requireCode fails unless err carries code.
func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want code %q", code)
	}
	got, ok := session.CodeOf(err)
	if !ok || got != code {
		t.Fatalf("error = %v (code %q), want code %q", err, got, code)
	}
}
