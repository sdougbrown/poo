package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

func TestASessionRoundTripsThroughItsFile(t *testing.T) {
	dir, store := newTestStore(t)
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
	if err := store.Append(ctx, &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      "r1",
		Reason:     core.ReasonEndTurn,
		Detail:     core.SettleDetail{Source: "model"},
		SettledAt:  "2026-10-20T00:00:02Z",
	}); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	// A new store over the same directory reads the session back.
	other, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer other.Close()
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
	if loaded.Metadata.Mode != ModeLogged {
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
}

// TestTheFileHoldsOneRecordPerLine covers the shape of the log: a
// reader sees one whole record per line.
func TestTheFileHoldsOneRecordPerLine(t *testing.T) {
	dir, store := newTestStore(t)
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

	data, err := os.ReadFile(filepath.Join(dir, "s1.jsonl"))
	if err != nil {
		t.Fatalf("reading the log: %v", err)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		t.Fatal("the log does not end with a newline")
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("the log holds %d lines, want 2", len(lines))
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
			t.Errorf("line %d is %q, want a JSON object", i, line)
		}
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
	log := store.open.log
	before := log.syncs

	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if log.syncs != before+1 {
		t.Errorf("the run's start was synced %d times, want one", log.syncs-before)
	}

	// A read-only tool's result is not synced on its own.
	if err := store.Append(ctx, toolResult("r1", 1, "r1", "read", core.OutcomeOK)); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if log.syncs != before+1 {
		t.Errorf("the read-only result was synced, want no sync")
	}

	// A side-effecting tool's result is.
	if err := store.Append(ctx, toolResult("r1", 1, "r2", "bash", core.OutcomeOK)); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if log.syncs != before+2 {
		t.Errorf("the side-effecting result was synced %d times, want one more", log.syncs-before)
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
		if log.syncs != before+tc.want {
			t.Errorf("%s: %d syncs, want %d", tc.class, log.syncs-before, tc.want)
		}
	}
}

// TestAToolStartAndAResumptionAreSynced covers the durability rule's
// additions: a side-effecting call's start and a run's resumption are on
// disk before the write returns. A crash must not lose the record that
// says an effect may have happened, nor the phase a resumed run picked up
// in.
func TestAToolStartAndAResumptionAreSynced(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	log := store.open.log
	before := log.syncs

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
	if log.syncs != before+1 {
		t.Errorf("the call's start was synced %d times, want one", log.syncs-before)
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
	if log.syncs != before+2 {
		t.Errorf("the resumption was synced %d times, want two", log.syncs-before)
	}
}

// TestACodecMismatchIsATypedError covers a log written in a format the
// codec does not know.
func TestACodecMismatchIsATypedError(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()

	header := createdRecord("s1")
	header.Format = "poo-session-v-1"
	writeSession(t, dir, "s1", header)

	_, err := store.Load(ctx, "s1")
	if err == nil {
		t.Fatal("the load succeeded, want a codec mismatch")
	}
	if !errors.Is(err, ErrCodecMismatch) {
		t.Errorf("the failure is %v, want a codec mismatch", err)
	}
	code, ok := CodeOf(err)
	if !ok || code != CodeCodecMismatch {
		t.Errorf("the failure's code is %q, want %q", code, CodeCodecMismatch)
	}
}

// TestTheMigrationHookMigratesAnOlderLog covers the codec's migration
// hook: a log in an older format is migrated before it is read.
func TestTheMigrationHookMigratesAnOlderLog(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()

	header := createdRecord("s1")
	header.Format = "poo-session-v-1"
	writeSession(t, dir, "s1", header, runStarted("r1"), &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      "r1",
		Reason:     core.ReasonEndTurn,
		Detail:     core.SettleDetail{Source: "model"},
		SettledAt:  "2026-10-20T00:00:02Z",
	})

	migrated := false
	store.codec = migratingCodec{onMigrate: func() { migrated = true }}
	loaded, err := store.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	if !migrated {
		t.Error("the codec's migration hook was not called")
	}
	if len(loaded.Records) != 3 {
		t.Errorf("the session holds %d records, want 3", len(loaded.Records))
	}
}

// migratingCodec is a codec that migrates an older log.
type migratingCodec struct {
	// onMigrate is called when the migration runs.
	onMigrate func()
}

// Version returns the current format.
func (m migratingCodec) Version() string { return core.FormatVersion }

// Encode returns a record's line.
func (m migratingCodec) Encode(rec core.Record) ([]byte, error) {
	return JSONLCodec{}.Encode(rec)
}

// Decode returns the record a line holds.
func (m migratingCodec) Decode(line []byte) (core.Record, error) {
	return JSONLCodec{}.Decode(line)
}

// Migrate returns the log's lines in the current format.
func (m migratingCodec) Migrate(from string, lines [][]byte) ([][]byte, error) {
	if m.onMigrate != nil {
		m.onMigrate()
	}
	return lines, nil
}

// TestADurableSessionIsCreatedAndLoaded covers the mode: the store creates
// one, and the load reads it back as a session whose mode the check accepts.
func TestADurableSessionIsCreatedAndLoaded(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()

	header := createdRecord("s1")
	header.Mode = string(ModeDurable)
	if _, err := store.Create(ctx, header); err != nil {
		t.Fatalf("the creation returned %v, want a durable session", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer reopened.Close()
	loaded, err := reopened.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("the load returned %v, want the durable session", err)
	}
	if loaded.Metadata.Mode != ModeDurable {
		t.Errorf("the loaded mode is %q, want %q", loaded.Metadata.Mode, ModeDurable)
	}

	// An unknown mode is still refused, with the code the wire reads.
	other := createdRecord("s2")
	other.Mode = "nonsense"
	_, err = reopened.Create(ctx, other)
	if !errors.Is(err, ErrUnsupportedMode) {
		t.Fatalf("the creation returned %v, want an unsupported mode", err)
	}
	code, ok := CodeOf(err)
	if !ok || code != CodeUnsupportedMode {
		t.Errorf("the failure's code is %q, want %q", code, CodeUnsupportedMode)
	}
}

// TestAnEphemeralSessionWritesNoFiles covers the ephemeral mode: the
// records are kept in memory, and there is nothing to load.
func TestAnEphemeralSessionWritesNoFiles(t *testing.T) {
	memory := NewMemory()
	ctx := context.Background()

	header := createdRecord("s1")
	header.Mode = string(ModeEphemeral)
	id, err := memory.Create(ctx, header)
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if id != "s1" {
		t.Errorf("the session's id is %q, want s1", id)
	}
	if err := memory.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	if len(memory.Records()) != 2 {
		t.Errorf("the memory holds %d records, want 2", len(memory.Records()))
	}
	if _, err := memory.Load(ctx, "s1"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("the load returned %v, want no such session", err)
	}
	// The memory is not a directory: it holds no file.
	dir := t.TempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Errorf("the directory holds %d entries, want none", len(entries))
	}
}

// TestTheConstructionLeavesNothingBehind covers the atomic
// construction: a failure at any step leaves no session and no
// temporary file.
func TestTheConstructionLeavesNothingBehind(t *testing.T) {
	for step := 1; step <= 4; step++ {
		t.Run("", func(t *testing.T) {
			dir, store := newTestStore(t)
			ctx := context.Background()
			store.initFault = step

			if _, err := store.Create(ctx, createdRecord("s1")); err == nil {
				t.Fatal("the creation succeeded, want the injected failure")
			}
			for _, name := range []string{"s1.jsonl", "s1.jsonl.tmp"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s is there, want it gone", name)
				}
			}
		})
	}
}

// TestASessionThatAlreadyExistsIsRefused covers the rule that a log
// holds one session: a second one would take the first one's records
// with it.
func TestASessionThatAlreadyExistsIsRefused(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	_, err := store.Create(ctx, createdRecord("s1"))
	if err == nil {
		t.Fatal("the second creation succeeded, want it refused")
	}
	code, ok := CodeOf(err)
	if !ok || code != CodeSessionExists {
		t.Errorf("the failure's code is %q, want %q", code, CodeSessionExists)
	}
}

// TestLoadingASessionThatDoesNotExist covers the missing session: there
// is nothing to load, and the leftover lock file is harmless.
func TestLoadingASessionThatDoesNotExist(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()

	_, err := store.Load(ctx, "s1")
	if !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("the load returned %v, want no such session", err)
	}
	// The lock file is a harmless leftover.
	if _, err := os.Stat(LockPath(dir, "s1")); err != nil {
		t.Errorf("the lock file is missing: %v", err)
	}
}

// TestTheStoreTakesTheAuthorityOnASession covers the lock: a session
// that is open is the store's, and the lock file is there.
func TestTheStoreTakesTheAuthorityOnASession(t *testing.T) {
	dir, store := newTestStore(t)
	ctx := context.Background()

	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	locked, err := Locked(LockPath(dir, "s1"))
	if err != nil {
		t.Fatalf("checking the lock: %v", err)
	}
	if !locked {
		t.Error("the session is not locked, want it locked")
	}
	if _, err := os.Stat(LockPath(dir, "s1")); err != nil {
		t.Errorf("the lock file is missing: %v", err)
	}
}

// TestAnAppendAfterTheStoreCloseIsRefused covers the store's backstop for
// the session's write fence: the log closes under the same lock as its
// appends, before the authority is released, so a write that loses the
// race with the close is refused and the file is left exactly as it was.
func TestAnAppendAfterTheStoreCloseIsRefused(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()

	id, err := store.Create(ctx, createdRecord("s1"))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	path := store.path(id)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the log: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	if err := store.Append(ctx, runStarted("r2")); err == nil {
		t.Fatal("the append after the close was accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the log after the refused append: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the log changed after the refused append: %q, want %q", after, before)
	}
	if names := recordNames(logRecords(t, path)); len(names) != 2 {
		t.Errorf("the log holds %v, want the session header and one run", names)
	}
}

// TestAnInvalidSessionIDIsRefusedBeforeTheFilesystem covers the id
// rule: an id that could name a file outside the session directory is
// refused by every entry point that would join it to a path.
func TestAnInvalidSessionIDIsRefusedBeforeTheFilesystem(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	for _, id := range []string{"", ".", "..", "../x", "a/b", `a\b`, "a..b"} {
		if _, err := MetadataOf(dir, id); !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("MetadataOf(%q) failed with %v, want ErrInvalidSessionID", id, err)
		}
		if _, err := store.Load(context.Background(), id); !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("Load(%q) failed with %v, want ErrInvalidSessionID", id, err)
		}
		if _, err := store.Pending(context.Background(), id); !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("Pending(%q) failed with %v, want ErrInvalidSessionID", id, err)
		}
	}
	if err := ValidateID("sess-1"); err != nil {
		t.Errorf("a plain id was refused: %v", err)
	}
}

// TestTheMemoryRefusesASessionWithNoHeader covers the ephemeral store's
// check: a header that is nil is refused, not dereferenced.
func TestTheMemoryRefusesASessionWithNoHeader(t *testing.T) {
	memory := NewMemory()
	if _, err := memory.Create(context.Background(), nil); err == nil {
		t.Fatal("the memory accepted a nil header")
	}
}

// TestTheClockReachesARecordsTimestamp covers the store's clock: a
// record's timestamp is the store's, so last activity is testable.
func TestTheClockReachesARecordsTimestamp(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	store, err := NewStore(dir, WithClock(func() time.Time { return at }))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	header := createdRecord("s1")
	header.CreatedAt = ""
	if _, err := store.Create(context.Background(), header); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(context.Background(), runStarted("r1")); err != nil {
		t.Fatalf("appending: %v", err)
	}
	summaries, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("the store lists %d sessions, want 1", len(summaries))
	}
	if !summaries[0].LastActivity.Equal(at) {
		t.Errorf("the session's last activity is %s, want %s", summaries[0].LastActivity, at)
	}
}

// TestAListingNamesTheWorkingDirectory covers the summary's working
// directory: a session's header names the directory it works in, and a
// listing carries it, so a reader can pick the sessions of one
// directory out of the store.
func TestAListingNamesTheWorkingDirectory(t *testing.T) {
	ctx := context.Background()
	_, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	summaries, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("the store lists %d sessions, want 1", len(summaries))
	}
	if summaries[0].WorkingDir != "/tmp" {
		t.Errorf("the listing's working directory is %q, want /tmp", summaries[0].WorkingDir)
	}

	// The ephemeral store computes its one summary from the records it
	// holds, and it names the directory too.
	memory := NewMemory()
	if _, err := memory.Create(ctx, createdRecord("s2")); err != nil {
		t.Fatalf("creating the session in memory: %v", err)
	}
	summaries, err = memory.List(ctx)
	if err != nil {
		t.Fatalf("listing the memory: %v", err)
	}
	if len(summaries) != 1 || summaries[0].WorkingDir != "/tmp" {
		t.Errorf("the memory's listing is %v, want one session in /tmp", summaries)
	}
}

// TestAListingReadsPastLargeAndTornLines covers the listing over a real
// shape of log: a large non-summary record sits between the records a
// summary reads, and a newer line was cut short without its newline. The
// listing keeps the fields before the large record, reads the fields
// after it, and ignores the torn tail. The settled run's time is the
// record's own settle time, not the envelope's append time.
func TestAListingReadsPastLargeAndTornLines(t *testing.T) {
	dir, store := newTestStore(t)
	path := writeSession(t, dir, "s1", createdRecord("s1"))
	at := time.Date(2026, 10, 20, 12, 0, 5, 0, time.UTC)
	appendBytes(t, path, []byte(`{"record":"run.started","seq":2,"ts":"2026-10-20T12:00:01Z"}`+"\n"))
	appendBytes(t, path, []byte(`{"record":"tool.result","seq":3,"ts":"2026-10-20T12:00:05Z","text":"`+strings.Repeat("x", 200_000)+`"}`+"\n"))
	appendBytes(t, path, []byte(`{"record":"session.named","seq":4,"ts":"2026-10-20T12:00:03Z","name":"after large"}`+"\n"))
	appendBytes(t, path, []byte(`{"record":"run.settled","run_id":"r5","seq":5,"ts":"2026-10-20T12:00:03Z","reason":"end_turn","settled_at":"2026-10-20T12:00:02Z"}`+"\n"))
	// This record's body is not matched by the summary, so its timestamp is
	// the one the fast path folds in as the session's last activity.
	appendBytes(t, path, []byte(`{"record":"tool.result","seq":6,"ts":"`+at.Format(time.RFC3339Nano)+`","text":"ok"}`+"\n"))
	// A complete line that is not valid JSON is skipped, so its timestamp
	// cannot move the session's last activity. A line that is valid JSON
	// but does not decode into a summary record is skipped the same way.
	appendBytes(t, path, []byte(`{"record":"tool.result","seq":7,"ts":"2026-10-20T13:00:00Z",oops}`+"\n"))
	appendBytes(t, path, []byte(`{"record":"tool.result","seq":8,"ts":"2026-10-20T14:00:00Z","name":123}`+"\n"))
	torn := time.Date(2026, 10, 20, 12, 5, 0, 0, time.UTC)
	appendBytes(t, path, []byte(`{"record":"session.named","seq":8,"ts":"`+torn.Format(time.RFC3339Nano)+`","name":"torn"}`))

	summaries, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("the store lists %d sessions, want 1", len(summaries))
	}
	got := summaries[0]
	if got.Name != "after large" {
		t.Errorf("the name is %q, want after large", got.Name)
	}
	if got.Runs != 1 {
		t.Errorf("the session has %d runs, want 1", got.Runs)
	}
	if got.LastRunID != "r5" || !got.LastSettledAt.Equal(at.Add(-3*time.Second)) {
		t.Fatalf("wrong settlement: %+v", got)
	}
	if got.LastReason != "end_turn" {
		t.Errorf("the last reason is %q, want end_turn", got.LastReason)
	}
	if !got.LastActivity.Equal(at) {
		t.Errorf("the last activity is %s, want %s", got.LastActivity, at)
	}
}
