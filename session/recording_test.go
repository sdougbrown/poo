package session_test

import (
	"context"
	"errors"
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
