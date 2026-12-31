package session_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

func TestRecordingTimestamps(t *testing.T) {
	if c, l := session.RecordTimestamps(nil); c != "" || l != "" {
		t.Fatalf("empty records = (%q, %q), want empty", c, l)
	}

	// Header without CreatedAt and record without TS.
	noHeaderTS := []core.Record{
		&core.SessionCreatedRecord{RecordMeta: core.RecordMeta{Record: "session.created"}},
		&core.SessionNamedRecord{RecordMeta: core.RecordMeta{Record: "session.named"}, Name: "a"},
	}
	if c, l := session.RecordTimestamps(noHeaderTS); c != "" || l != "" {
		t.Fatalf("no-ts records = (%q, %q), want empty", c, l)
	}

	loaded := []core.Record{
		&core.SessionCreatedRecord{
			RecordMeta:      core.RecordMeta{Record: "session.created", TS: "2026-01-01T00:00:00Z"},
			SessionMetadata: core.SessionMetadata{CreatedAt: "2026-01-01T00:00:00Z"},
		},
		&core.SessionNamedRecord{
			RecordMeta: core.RecordMeta{Record: "session.named", TS: "2026-01-01T00:05:00Z"},
			Name:       "loaded",
		},
	}
	loadedCreated, loadedLast := session.RecordTimestamps(loaded)
	if loadedCreated != "2026-01-01T00:00:00Z" || loadedLast != "2026-01-01T00:05:00Z" {
		t.Fatalf("loaded = (%q, %q)", loadedCreated, loadedLast)
	}

	var rec session.Recording
	// Loaded-only: no fresh writes yet.
	if c, l := rec.TimestampsWith(loadedCreated, loadedLast); c != loadedCreated || l != loadedLast {
		t.Fatalf("loaded-only = (%q, %q), want (%q, %q)", c, l, loadedCreated, loadedLast)
	}

	// Append a record without TS: fresh lastActivity remains empty and falls back to loadedLast.
	if err := rec.Append(t.Context(), &core.SessionNamedRecord{RecordMeta: core.RecordMeta{Record: "session.named"}, Name: "no-ts"}); err != nil {
		t.Fatal(err)
	}
	if c, l := rec.TimestampsWith(loadedCreated, loadedLast); c != loadedCreated || l != loadedLast {
		t.Fatalf("empty-fresh-ts = (%q, %q), want (%q, %q)", c, l, loadedCreated, loadedLast)
	}

	// Append a fresh record with TS: fresh lastActivity wins while loadedCreated stays.
	const freshTS = "2026-01-01T00:10:00Z"
	if err := rec.Append(t.Context(), &core.SessionNamedRecord{RecordMeta: core.RecordMeta{Record: "session.named", TS: freshTS}, Name: "updated"}); err != nil {
		t.Fatal(err)
	}
	if c, l := rec.Timestamps(); c != "" || l != freshTS {
		t.Fatalf("fresh Timestamps() = (%q, %q), want (\"\", %q)", c, l, freshTS)
	}
	if c, l := rec.TimestampsWith(loadedCreated, loadedLast); c != loadedCreated || l != freshTS {
		t.Fatalf("combined = (%q, %q), want (%q, %q)", c, l, loadedCreated, freshTS)
	}

	// Fresh-only recording with its own created header.
	var fresh session.Recording
	const createdTS = "2026-02-01T00:00:00Z"
	if err := fresh.Append(t.Context(), &core.SessionCreatedRecord{
		RecordMeta:      core.RecordMeta{Record: "session.created", TS: createdTS},
		SessionMetadata: core.SessionMetadata{CreatedAt: createdTS},
	}); err != nil {
		t.Fatal(err)
	}
	if c, l := fresh.TimestampsWith("", ""); c != createdTS || l != createdTS {
		t.Fatalf("fresh-only = (%q, %q), want (%q, %q)", c, l, createdTS, createdTS)
	}

	// A loaded history newer than the recording's last fresh write wins, as
	// it does after an explicit reopen records a newer event.
	var older session.Recording
	if err := older.Append(t.Context(), &core.SessionNamedRecord{
		RecordMeta: core.RecordMeta{Record: "session.named", TS: "2026-01-01T00:05:00Z"},
		Name:       "older",
	}); err != nil {
		t.Fatal(err)
	}
	if c, l := older.TimestampsWith(loadedCreated, "2026-01-01T00:20:00Z"); c != loadedCreated || l != "2026-01-01T00:20:00Z" {
		t.Fatalf("stale fresh = (%q, %q), want the newer loaded activity (%q, %q)", c, l, loadedCreated, "2026-01-01T00:20:00Z")
	}
}

// TestRecordingSupportsLifecycleReportsWrappedStore covers the effective
// capability probe through the wrapper and through nested recordings.
func TestRecordingSupportsLifecycleReportsWrappedStore(t *testing.T) {
	if (&session.Recording{Store: session.NewMemory()}).SupportsLifecycle() {
		t.Fatal("a recording over an ephemeral store reported lifecycle support")
	}
	if (&session.Recording{}).SupportsLifecycle() {
		t.Fatal("an empty recording reported lifecycle support")
	}
	nested := &session.Recording{Store: &session.Recording{Store: session.NewMemory()}}
	if nested.SupportsLifecycle() {
		t.Fatal("a nested recording over an ephemeral store reported lifecycle support")
	}
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	rec := &session.Recording{Store: store}
	if !rec.SupportsLifecycle() {
		t.Fatal("a recording over a file store reported no lifecycle support")
	}
	if !(&session.Recording{Store: rec}).SupportsLifecycle() {
		t.Fatal("a nested recording over a supported file store reported no lifecycle support")
	}
}

// TestRecordingForwardsLifecycleCapabilities covers the wrapper. A recording
// over a capable store forwards session ending and lifecycle writes. It keeps
// the record it wrote. Over a store without the capability, it fails
// explicitly.
func TestRecordingForwardsLifecycleCapabilities(t *testing.T) {
	ctx := context.Background()
	header := func(id string) *core.SessionCreatedRecord {
		return &core.SessionCreatedRecord{
			RecordMeta: core.NewRecordMeta("session.created"),
			SessionMetadata: core.SessionMetadata{
				Format:       core.FormatVersion,
				SessionID:    id,
				Mode:         string(session.ModeLogged),
				CreatedAt:    "2026-10-20T00:00:00Z",
				WorkingDir:   "/tmp",
				Build:        core.BuildInfo{Name: "poo", Version: "0.1.0"},
				Model:        core.SessionModel{ModelID: "m"},
				ContextLimit: 32768,
				ToolsMode:    "native",
			},
		}
	}
	hibernate := &core.SessionHibernatedRecord{
		RecordMeta: core.NewRecordMeta("session.hibernated"),
		At:         "2026-10-20T12:00:00Z",
	}
	closed := &core.SessionClosedRecord{
		RecordMeta: core.NewRecordMeta("session.closed"),
		At:         "2026-10-20T12:01:00Z",
		Source:     "kill",
	}

	dir := t.TempDir()
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	if _, err := store.Create(ctx, header("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	rec := &session.Recording{Store: store}
	if _, ok := any(rec).(session.LifecycleWriter); !ok {
		t.Fatal("the recording hides the store's LifecycleWriter")
	}
	if _, ok := any(rec).(session.SessionEnder); !ok {
		t.Fatal("the recording hides the store's SessionEnder")
	}
	if _, ok := any(rec).(session.SessionReopener); !ok {
		t.Fatal("the recording hides the store's SessionReopener")
	}
	if err := rec.Append(ctx, hibernate); err != nil {
		t.Fatalf("recording the hibernation: %v", err)
	}
	if err := rec.AppendLifecycle(ctx, closed); err != nil {
		t.Fatalf("appending the wake or close through the recording: %v", err)
	}
	records := rec.Records()
	if len(records) != 2 {
		t.Fatalf("the recording holds %d records, want 2", len(records))
	}
	if _, ok := records[1].(*core.SessionClosedRecord); !ok {
		t.Errorf("the recording's last record is %T, want session.closed", records[1])
	}
	store.Close()

	// A recording over a store with no open session forwards EndSession.
	other, err := session.NewStore(dir)
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	defer other.Close()
	ender := &session.Recording{Store: other}
	if err := ender.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("ending through the recording: %v", err)
	}
	if _, err := other.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the load after the recorded kill returned %v, want the closed session", err)
	}

	// A store without the capabilities refuses instead of acknowledging.
	bare := &session.Recording{Store: session.NewMemory()}
	if err := bare.EndSession(ctx, "s1", "kill"); err == nil {
		t.Error("the recording acknowledged an end over a store that cannot end")
	}
	if err := bare.AppendLifecycle(ctx, closed); err == nil {
		t.Error("the recording acknowledged a lifecycle write over a store that cannot write one")
	}
	if _, err := bare.Reopen(ctx, "s1"); err == nil {
		t.Error("the recording acknowledged a reopen over a store that cannot reopen")
	}
}

// memorySnapshot is an independent by-value snapshot of a lifecycle record.
type memorySnapshot struct {
	record string
	seq    int64
	ts     string
	origin core.Origin
	at     string
	source string
	wakes  []core.WakeDeadline
}

// memorySnapshotOf copies rec's metadata and lifecycle payload by value.
func memorySnapshotOf(rec core.Record) memorySnapshot {
	s := memorySnapshot{
		record: rec.Meta().Record,
		seq:    rec.Meta().Seq,
		ts:     rec.Meta().TS,
		origin: rec.Meta().Origin,
	}
	switch r := rec.(type) {
	case *core.SessionHibernatedRecord:
		s.at = r.At
		s.wakes = append([]core.WakeDeadline(nil), r.Wakes...)
	case *core.SessionRestoredRecord:
		s.at = r.At
	case *core.SessionClosedRecord:
		s.at = r.At
		s.source = r.Source
	case *core.SessionReopenedRecord:
		s.at = r.At
	}
	return s
}

// mutateMemoryLifecycle changes every mutable field of a lifecycle record.
func mutateMemoryLifecycle(rec core.Record) {
	meta := rec.Meta()
	meta.Record = "session.other"
	meta.Seq = 99
	meta.TS = "mutated"
	meta.Origin = core.OriginTool
	switch r := rec.(type) {
	case *core.SessionHibernatedRecord:
		r.At = "mutated"
		if len(r.Wakes) > 0 {
			r.Wakes[0].Instance = "mutated"
		}
		r.Wakes = append(r.Wakes, core.WakeDeadline{Kind: core.WakeKindWait, At: "extra"})
	case *core.SessionRestoredRecord:
		r.At = "mutated"
	case *core.SessionClosedRecord:
		r.At = "mutated"
		r.Source = "mutated"
	case *core.SessionReopenedRecord:
		r.At = "mutated"
	}
}

// TestRecordingMemoryLifecycleSnapshots covers a recording without a wrapped
// store. Historical lifecycle outcomes stay independent across Records,
// RecordsWith and the local ReadRecords fallback, while ordinary records keep
// their existing handling.
func TestRecordingMemoryLifecycleSnapshots(t *testing.T) {
	ctx := context.Background()
	var rec session.Recording
	ordinary := &core.SessionNamedRecord{
		RecordMeta: core.RecordMeta{Record: "session.named", Seq: 1, TS: "2026-10-20T12:00:00Z", Origin: core.OriginUser},
		Name:       "ordinary",
	}
	hib := &core.SessionHibernatedRecord{
		RecordMeta: core.RecordMeta{Record: "session.hibernated", Seq: 2, TS: "2026-10-20T12:01:00Z", Origin: core.OriginModel},
		At:         "2026-10-20T12:01:00Z",
		Wakes: []core.WakeDeadline{
			{Kind: core.WakeKindWait, At: "2026-10-20T12:10:00Z"},
			{Kind: core.WakeKindTimer, Instance: "watch", At: "2026-10-20T12:05:00Z", Schedule: "@every 5m"},
		},
	}
	restored := &core.SessionRestoredRecord{
		RecordMeta: core.RecordMeta{Record: "session.restored", Seq: 3, TS: "2026-10-20T12:02:00Z", Origin: core.OriginUser},
		At:         "2026-10-20T12:02:00Z",
	}
	closed := &core.SessionClosedRecord{
		RecordMeta: core.RecordMeta{Record: "session.closed", Seq: 4, TS: "2026-10-20T12:03:00Z", Origin: core.OriginTool},
		At:         "2026-10-20T12:03:00Z",
		Source:     "kill",
	}
	reopened := &core.SessionReopenedRecord{
		RecordMeta: core.RecordMeta{Record: "session.reopened", Seq: 5, TS: "2026-10-20T12:04:00Z", Origin: core.OriginModel},
		At:         "2026-10-20T12:04:00Z",
	}
	for _, record := range []core.Record{ordinary, hib, restored, closed, reopened} {
		if err := rec.Append(ctx, record); err != nil {
			t.Fatalf("appending %s: %v", record.Meta().Record, err)
		}
	}
	wants := []memorySnapshot{
		memorySnapshotOf(hib),
		memorySnapshotOf(restored),
		memorySnapshotOf(closed),
		memorySnapshotOf(reopened),
	}
	mutateMemoryLifecycle(hib)
	mutateMemoryLifecycle(restored)
	mutateMemoryLifecycle(closed)
	mutateMemoryLifecycle(reopened)
	check := func(label string, recs []core.Record) {
		t.Helper()
		if len(recs) != 5 {
			t.Fatalf("%s holds %d records, want 5", label, len(recs))
		}
		if recs[0] != ordinary {
			t.Errorf("%s returned %T at index 0, want the original ordinary record object", label, recs[0])
		}
		for i, want := range wants {
			if got := memorySnapshotOf(recs[i+1]); !reflect.DeepEqual(got, want) {
				t.Errorf("%s record %d is %+v, want the original %+v", label, i+1, got, want)
			}
		}
	}
	check("Records after caller mutation", rec.Records())
	check("RecordsWith after caller mutation", rec.RecordsWith(nil))
	read, err := rec.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the local records: %v", err)
	}
	check("ReadRecords after caller mutation", read)
	for _, egress := range []struct {
		name string
		get  func() []core.Record
	}{
		{"Records", rec.Records},
		{"RecordsWith", func() []core.Record { return rec.RecordsWith(nil) }},
		{"ReadRecords", func() []core.Record {
			records, err := rec.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("reading the local records: %v", err)
			}
			return records
		}},
	} {
		got := egress.get()
		for _, record := range got[1:] {
			mutateMemoryLifecycle(record)
		}
		check("Records after "+egress.name+" mutation", rec.Records())
	}
}
