package session_test

import (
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
}
