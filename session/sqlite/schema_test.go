package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// v1Record is one records row written into a schema v1 database.
type v1Record struct {
	sessionID string
	record    string
	payload   string
	createdAt string
}

// writeV1DB creates a schema v1 database at path with the given sessions
// and records, without running the v2 migration.
func writeV1DB(t *testing.T, path string, sessions map[string]session.Metadata, records []v1Record) {
	t.Helper()
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatalf("opening the v1 database: %v", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatalf("opening the v1 database: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("beginning the v1 schema: %v", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("creating schema_migrations: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (version) VALUES (1)`); err != nil {
		t.Fatalf("recording version 1: %v", err)
	}
	if err := applyV1(tx); err != nil {
		t.Fatalf("applying schema v1: %v", err)
	}
	for id, meta := range sessions {
		metadataJSON, err := json.Marshal(meta)
		if err != nil {
			t.Fatalf("encoding the session metadata: %v", err)
		}
		createdAt := meta.CreatedAt.UTC().Format(time.RFC3339Nano)
		if _, err := tx.Exec(`INSERT INTO sessions (id, format, mode, created_at, updated_at, metadata_json) VALUES (?, ?, ?, ?, ?, ?)`,
			id, meta.Format, string(meta.Mode), createdAt, createdAt, string(metadataJSON)); err != nil {
			t.Fatalf("inserting the session %s: %v", id, err)
		}
	}
	for _, r := range records {
		if _, err := tx.Exec(`INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
			r.sessionID, r.record, r.payload, r.createdAt); err != nil {
			t.Fatalf("inserting the record %s: %v", r.record, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("committing the v1 database: %v", err)
	}
}

// rawDB opens the database file directly for inspecting a migration's result.
func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatalf("opening the raw database: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("opening the raw database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// hasColumn reports whether a table holds a column.
func hasColumn(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("reading the columns of %s: %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scanning the columns of %s: %v", table, err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading the columns of %s: %v", table, err)
	}
	return false
}

// objectExists reports whether the database holds an object of kind and name.
func objectExists(t *testing.T, db *sql.DB, kind, name string) bool {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?`, kind, name).Scan(&count); err != nil {
		t.Fatalf("looking up %s %s: %v", kind, name, err)
	}
	return count > 0
}

func TestAV1DatabaseMigratesToV2(t *testing.T) {
	ctx := context.Background()
	codec := session.NewCodec()
	at := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	// validV1Session writes a session whose payloads carry sequences 1..3.
	validV1Session := func(t *testing.T, path, id string) (header, runStart, runSettledPayload string) {
		t.Helper()
		created := createdRecord(id)
		created.CreatedAt = at.Format(time.RFC3339Nano)
		header = string(encodeLine(t, codec, created, 1, at))
		runStart = string(encodeLine(t, codec, runStarted("r1"), 2, at))
		runSettledPayload = string(encodeLine(t, codec, runSettled("r1"), 3, at))
		writeV1DB(t, path, map[string]session.Metadata{id: session.MetadataOfRecord(created)}, []v1Record{
			{id, "session.created", header, at.Format(time.RFC3339Nano)},
			{id, "run.started", runStart, at.Format(time.RFC3339Nano)},
			{id, "run.settled", runSettledPayload, at.Format(time.RFC3339Nano)},
		})
		return header, runStart, runSettledPayload
	}

	t.Run("backfills and serves reads", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		header, runStart, runSettledPayload := validV1Session(t, path, "s1")

		db, err := Open(path)
		if err != nil {
			t.Fatalf("opening the migrated database: %v", err)
		}
		defer db.Close()
		var version int
		if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
			t.Fatalf("reading the schema version: %v", err)
		}
		if version != 2 {
			t.Errorf("schema version = %d, want 2", version)
		}
		if got := sessionSeqs(t, db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Errorf("backfilled session_seq = %v, want [1 2 3]", got)
		}
		if !objectExists(t, db, "index", "idx_records_session_session_seq") {
			t.Error("the unique session_seq index is missing")
		}
		if !objectExists(t, db, "table", "batches") {
			t.Error("the batches table is missing")
		}

		svc, err := NewService(path, WithServiceClock(func() time.Time { return at }))
		if err != nil {
			t.Fatalf("opening the service: %v", err)
		}
		defer svc.Close()
		records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
		if err != nil {
			t.Fatalf("reading migrated records: %v", err)
		}
		want := [][]byte{[]byte(header), []byte(runStart), []byte(runSettledPayload)}
		if len(records) != len(want) {
			t.Fatalf("migrated records = %d, want %d", len(records), len(want))
		}
		for i := range want {
			if !bytes.Equal(records[i], want[i]) {
				t.Errorf("migrated record %d = %q, want %q", i, records[i], want[i])
			}
		}

		store, err := New(path,
			WithClock(func() time.Time { return at }),
			WithLeaseOptions(LeaseOptions{TTL: time.Hour, HeartbeatInterval: time.Hour, OwnerID: "after", Now: func() time.Time { return at }}))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		defer store.Close()
		if _, err := store.Load(ctx, "s1"); err != nil {
			t.Fatalf("loading after migration: %v", err)
		}
		if err := store.Append(ctx, runStarted("r2")); err != nil {
			t.Fatalf("appending after migration: %v", err)
		}
		if got := sessionSeqs(t, db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
			t.Errorf("session_seq after append = %v, want [1 2 3 4]", got)
		}
	})

	t.Run("interleaved sessions", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		createdA := createdRecord("s1")
		createdA.CreatedAt = at.Format(time.RFC3339Nano)
		createdB := createdRecord("s2")
		createdB.CreatedAt = at.Format(time.RFC3339Nano)
		writeV1DB(t, path,
			map[string]session.Metadata{
				"s1": session.MetadataOfRecord(createdA),
				"s2": session.MetadataOfRecord(createdB),
			},
			[]v1Record{
				{"s1", "session.created", string(encodeLine(t, codec, createdA, 1, at)), at.Format(time.RFC3339Nano)},
				{"s2", "session.created", string(encodeLine(t, codec, createdB, 1, at)), at.Format(time.RFC3339Nano)},
				{"s1", "run.started", string(encodeLine(t, codec, runStarted("r1"), 2, at)), at.Format(time.RFC3339Nano)},
				{"s2", "run.started", string(encodeLine(t, codec, runStarted("r2"), 2, at)), at.Format(time.RFC3339Nano)},
			})
		db, err := Open(path)
		if err != nil {
			t.Fatalf("opening the migrated database: %v", err)
		}
		defer db.Close()
		for _, id := range []string{"s1", "s2"} {
			if got := sessionSeqs(t, db, id); !reflect.DeepEqual(got, []int64{1, 2}) {
				t.Errorf("%s session_seq = %v, want [1 2]", id, got)
			}
		}
	})

	for _, tc := range []struct {
		name    string
		payload []string
	}{
		{"missing sequence", []string{`{"record":"run.started","ts":"2026-12-31T00:00:00Z"}`}},
		{"zero sequence", []string{`{"record":"run.started","seq":0,"ts":"2026-12-31T00:00:00Z"}`}},
		{"gapped sequence", []string{`{"record":"run.started","seq":3,"ts":"2026-12-31T00:00:00Z"}`}},
		{"out-of-order sequence", []string{
			`{"record":"run.started","seq":2,"ts":"2026-12-31T00:00:00Z"}`,
			`{"record":"run.settled","seq":1,"ts":"2026-12-31T00:00:00Z"}`,
		}},
		{"duplicate sequence", []string{
			`{"record":"run.started","seq":2,"ts":"2026-12-31T00:00:00Z"}`,
			`{"record":"run.settled","seq":2,"ts":"2026-12-31T00:00:00Z"}`,
		}},
		{"invalid payload", []string{`not json`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			header := string(encodeLine(t, codec, createdRecord("s1"), 1, at))
			records := []v1Record{{"s1", "session.created", header, at.Format(time.RFC3339Nano)}}
			for i, payload := range tc.payload {
				records = append(records, v1Record{"s1", "run.started", payload, at.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)})
			}
			writeV1DB(t, path, nil, records)
			if _, err := Open(path); !errors.Is(err, ErrSchema) {
				t.Fatalf("opening the corrupt v1 database returned %v, want ErrSchema", err)
			}
			// The failed migration rolled back to v1.
			db := rawDB(t, path)
			var version int
			if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
				t.Fatalf("reading the schema version: %v", err)
			}
			if version != 1 {
				t.Errorf("schema version after a failed migration = %d, want 1", version)
			}
			if hasColumn(t, db, "records", "session_seq") {
				t.Error("a failed migration left the session_seq column behind")
			}
			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&count); err != nil {
				t.Fatalf("counting records: %v", err)
			}
			if count != len(records) {
				t.Errorf("records after a failed migration = %d, want the %d original rows", count, len(records))
			}
			if !objectExists(t, db, "table", "records") || objectExists(t, db, "table", "batches") {
				t.Error("a failed migration left the v2 tables behind")
			}
		})
	}

	for _, tc := range []struct {
		name   string
		rowSeq int64
	}{
		{"zero row sequence", 0},
		{"negative row sequence", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			header := string(encodeLine(t, codec, createdRecord("s1"), 1, at))
			writeV1DB(t, path, nil, []v1Record{{"s1", "session.created", header, at.Format(time.RFC3339Nano)}})
			db := rawDB(t, path)
			if _, err := db.Exec(`UPDATE records SET seq = ? WHERE session_id = ?`, tc.rowSeq, "s1"); err != nil {
				t.Fatalf("setting the record row sequence to %d: %v", tc.rowSeq, err)
			}
			if _, err := Open(path); !errors.Is(err, ErrSchema) {
				t.Fatalf("opening the v1 database with a record row at seq %d returned %v, want ErrSchema", tc.rowSeq, err)
			}
			var version int
			if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
				t.Fatalf("reading the schema version: %v", err)
			}
			if version != 1 {
				t.Errorf("schema version after the failed migration = %d, want 1", version)
			}
			if hasColumn(t, db, "records", "session_seq") {
				t.Error("a failed migration left the session_seq column behind")
			}
			var stored int64
			if err := db.QueryRow(`SELECT seq FROM records WHERE session_id = ?`, "s1").Scan(&stored); err != nil {
				t.Fatalf("reading the record row sequence: %v", err)
			}
			if stored != tc.rowSeq {
				t.Errorf("the record row sequence after the failed migration = %d, want %d", stored, tc.rowSeq)
			}
		})
	}

	t.Run("legacy insert omitting the column is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		validV1Session(t, path, "s1")
		db, err := Open(path)
		if err != nil {
			t.Fatalf("opening the migrated database: %v", err)
		}
		defer db.Close()
		payload, _ := json.Marshal(&core.RecordMeta{Record: "run.started", Seq: 4, TS: at.Format(time.RFC3339Nano)})
		if _, err := db.Exec(`INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
			"s1", "run.started", string(payload), at.Format(time.RFC3339Nano)); err == nil {
			t.Error("an insert omitting session_seq succeeded, want it refused")
		}
		if _, err := db.Exec(`INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, 0)`,
			"s1", "run.started", string(payload), at.Format(time.RFC3339Nano)); err == nil {
			t.Error("an insert with session_seq 0 succeeded, want it refused")
		}
		if got := sessionSeqs(t, db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Errorf("session_seq after refused legacy inserts = %v, want [1 2 3]", got)
		}
	})

	for _, tc := range []struct {
		name  string
		value any
	}{
		{"fractional", 2.5},
		{"nonnumeric text", "bad"},
	} {
		t.Run("non-integer session_seq "+tc.name+" insert is refused", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			validV1Session(t, path, "s1")
			db, err := Open(path)
			if err != nil {
				t.Fatalf("opening the migrated database: %v", err)
			}
			defer db.Close()
			payload, _ := json.Marshal(&core.RecordMeta{Record: "run.started", Seq: 4, TS: at.Format(time.RFC3339Nano)})
			if _, err := db.Exec(`INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, ?)`,
				"s1", "run.started", string(payload), at.Format(time.RFC3339Nano), tc.value); err == nil {
				t.Errorf("an insert with session_seq %v succeeded, want it refused", tc.value)
			}
			if got := sessionSeqs(t, db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Errorf("session_seq after refused insert = %v, want [1 2 3]", got)
			}
		})
		t.Run("non-integer session_seq "+tc.name+" update is refused", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			validV1Session(t, path, "s1")
			db, err := Open(path)
			if err != nil {
				t.Fatalf("opening the migrated database: %v", err)
			}
			defer db.Close()
			if _, err := db.Exec(`UPDATE records SET session_seq = ? WHERE session_id = ? AND session_seq = 1`,
				tc.value, "s1"); err == nil {
				t.Errorf("an update setting session_seq to %v succeeded, want it refused", tc.value)
			}
			if got := sessionSeqs(t, db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Errorf("session_seq after refused update = %v, want [1 2 3]", got)
			}
		})
	}
}
