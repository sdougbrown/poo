// Package sqlite is an opt-in, pure-Go SQLite-backed session store.
//
// It implements the session.Store contract over a single SQLite
// database: sessions, their records, and their leases are rows, and every
// write is a transaction. The store is the opt-in alternative to the
// file-backed store: a caller that wants a single-file store, indexed
// queries, and SQLite-backed leases opens one over a path.
//
// The package is self-contained: nothing in the core poo or the session
// package imports it. A caller wires it in by opening a store and handing
// it to a core session, the way it would hand one the file-backed store.
package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sqlite3 "modernc.org/sqlite"
	sqlite3lib "modernc.org/sqlite/lib"
)

// The schema's version. A migration is applied when the database's
// recorded version is older than this one.
const schemaVersion = 2

// backfillPageSize is how many records the v2 migration reads before it
// writes their session_seq values. A bounded page keeps the migration's
// memory flat on a large database and closes one cursor before the next
// query.
const backfillPageSize = 512

// The busy timeout, in milliseconds. A write that finds the database
// locked waits this long before it fails, so a brief reader does not
// refuse a writer.
const busyTimeoutMS = 5000

// openRetryInterval is how long an open waits between attempts while
// another opener converts a fresh database to WAL mode.
const openRetryInterval = 2 * time.Millisecond

// ErrSchema is the failure a schema migration reports.
var ErrSchema = errors.New("session/sqlite: the schema could not be migrated")

// Open opens the SQLite database at path, sets WAL mode and the busy
// timeout, and runs the schema migrations.
//
// The database is private to its owner: it holds the user's conversation,
// so the database file and the WAL files the driver keeps beside it are
// created 0600 before the driver touches them, and a database an older run
// left readable is narrowed.
//
// The database is opened with WAL journaling, so a reader never blocks a
// writer and a writer never blocks a reader. The busy timeout lets a
// writer wait out a brief reader instead of failing at once. Every
// transaction the caller begins is an immediate one: it takes the write
// lock at the start, so a read-then-write is atomic. Commits are fully
// synced: the store promises a needs-sync record is on the disk before
// the append returns, and WAL's own default would leave that to the
// next checkpoint.
//
// Open may be called concurrently, including from other processes: a
// fresh database is migrated once, and an opener that races another's
// journal-mode change waits it out.
func Open(path string) (*sql.DB, error) {
	if err := ensurePrivate(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	// The connections are not held to one: a listing reads with one
	// while it summarizes each session through another, and a lease's
	// heartbeat writes with its own. The write serialization is the
	// database's — one immediate transaction at a time, waited out by
	// the busy timeout — and WAL keeps the readers out of the writer's
	// way.
	if err := openConnection(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// dsn is the SQLite URI for the database at path.
//
// The path is escaped as a file URI path. A directory or filename
// containing ?, #, % or a space therefore names one literal file instead
// of URI parameters. The pragmas ride in the query.
//
// provider/auth's opencodeDSN escapes opencode's database path by its own
// percent-encoding. The two never share a caller, but an escaping fix
// made here checks that one too.
func dsn(path string) string {
	p := filepath.ToSlash(path)
	if strings.HasPrefix(p, "/") {
		p = "/" + strings.TrimLeft(p, "/")
	}
	u := url.URL{
		Scheme:   "file",
		Path:     p,
		OmitHost: true,
	}
	q := u.Query()
	q.Set("_journal_mode", "WAL")
	q.Set("_busy_timeout", strconv.Itoa(busyTimeoutMS))
	q.Set("_txlock", "immediate")
	q.Set("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	return u.String()
}

// openConnection opens the database's first connection.
//
// The connection applies the DSN's journal mode, and SQLite changes a
// fresh database's journal mode without invoking the busy handler: an
// opener that races another opener's conversion is refused at once
// instead of waiting the busy timeout. The wait is retried here, for that
// same timeout, so opener races on a fresh database all come up.
func openConnection(db *sql.DB) error {
	deadline := time.Now().Add(busyTimeoutMS * time.Millisecond)
	for {
		err := db.Ping()
		if err == nil {
			return nil
		}
		if !isBusy(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(openRetryInterval)
	}
}

// isBusy reports whether an error is SQLite refusing a lock.
func isBusy(err error) bool {
	var sqliteErr *sqlite3.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() & 0xff {
	case sqlite3lib.SQLITE_BUSY, sqlite3lib.SQLITE_LOCKED:
		return true
	}
	return false
}

// beforePrivateOpen is called between the check and the open of each
// private file. It is nil in production: a test sets it to plant an
// entry in that window, which is how the open's own refusal is exercised.
// It is a test hook, called between the check and the open; the package's
// tests are not parallel.
var beforePrivateOpen func(path string)

// ensurePrivate makes the database's files private to their owner.
//
// The driver would create a missing database with its own mode, so each
// file the database and its WAL journal use is created here instead:
// 0600, and not truncated when it already exists. A zero-length WAL is a
// fresh one to the driver. A file an older run left readable is narrowed.
//
// The path is the literal database path: the driver receives it as a
// file URI, so only the database file and its siblings are touched here.
// An existing entry that is not a regular file is refused. Each file is
// opened without following a link and narrowed through its descriptor: a
// symlink planted in a directory another user can write would otherwise
// be chmod'd and written through.
func ensurePrivate(path string) error {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := makePrivate(p); err != nil {
			return err
		}
	}
	return nil
}

// migrate runs the schema migrations the database has not had.
//
// The version is read and the migrations applied inside one immediate
// transaction, so a concurrent open serializes on the write lock.
// The second reader sees the version the first wrote and applies nothing.
// A failure leaves the schema whole: either the database is at the new
// version, or it is at the old one, never half.
func migrate(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The version is read under the transaction's write lock, so the read
	// the migration decides on is the one every other writer sees.
	var current int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	if current >= schemaVersion {
		return tx.Commit()
	}
	if current < 1 {
		if err := applyV1(tx); err != nil {
			return err
		}
	}
	if current < 2 {
		if err := applyV2(tx); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, schemaVersion); err != nil {
		// A version row that landed another way is not a failure: the
		// migration is done when the version is current.
		tx.Rollback()
		if readErr := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); readErr != nil {
			return err
		}
		if current >= schemaVersion {
			return nil
		}
		return err
	}
	return tx.Commit()
}

// applyV1 creates the schema's first version: the sessions, the records,
// and the leases, and the records' indexes.
func applyV1(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			format TEXT,
			mode TEXT,
			created_at TEXT,
			updated_at TEXT,
			metadata_json TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS records (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT,
			type TEXT,
			payload TEXT,
			created_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_records_session_seq ON records (session_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_records_session_type ON records (session_id, type)`,
		`CREATE TABLE IF NOT EXISTS leases (
			session_id TEXT PRIMARY KEY,
			owner_id TEXT,
			pid INTEGER,
			host TEXT,
			token TEXT,
			acquired_at TEXT,
			heartbeat_at TEXT,
			expires_at TEXT
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// applyV2 adds the session-local sequence, the append-batch table, and
// the guards that keep older writers out of the v2 rows.
//
// The backfill reads the records in global row order in bounded pages.
// It validates each payload's sequence per session: a session's first
// record is sequence 1, and every later record continues its previous
// sequence. A global row sequence that is not positive, or a payload
// sequence that is missing, zero, duplicate, out-of-order or gapped,
// fails the migration as ErrSchema. The transaction's rollback leaves the
// database at version 1.
//
// The triggers refuse records written without the session_seq column.
// A writer that predates the column fails its insert instead of leaving a
// row outside the session's sequence.
func applyV2(tx *sql.Tx) error {
	var nonpositive int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM records WHERE seq <= 0`).Scan(&nonpositive); err != nil {
		return fmt.Errorf("%w: %w", ErrSchema, err)
	}
	if nonpositive > 0 {
		return fmt.Errorf("%w: %w", ErrSchema, fmt.Errorf("%d record row(s) carry a nonpositive sequence", nonpositive))
	}
	if _, err := tx.Exec(`ALTER TABLE records ADD COLUMN session_seq INTEGER`); err != nil {
		return fmt.Errorf("%w: %w", ErrSchema, err)
	}
	lastBySession := map[string]int64{}
	cursor := int64(0)
	for {
		rows, err := tx.Query(`SELECT seq, session_id, payload FROM records WHERE seq > ? ORDER BY seq LIMIT ?`, cursor, backfillPageSize)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSchema, err)
		}
		type backfillRow struct {
			seq        int64
			sessionID  string
			payload    string
			sessionSeq int64
		}
		var page []backfillRow
		for rows.Next() {
			var r backfillRow
			if err := rows.Scan(&r.seq, &r.sessionID, &r.payload); err != nil {
				rows.Close()
				return fmt.Errorf("%w: %w", ErrSchema, err)
			}
			page = append(page, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("%w: %w", ErrSchema, err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("%w: %w", ErrSchema, err)
		}
		if len(page) == 0 {
			break
		}
		for i := range page {
			r := &page[i]
			var envelope struct {
				Seq int64 `json:"seq"`
			}
			if err := json.Unmarshal([]byte(r.payload), &envelope); err != nil {
				return fmt.Errorf("%w: record %d: %w", ErrSchema, r.seq, err)
			}
			if envelope.Seq <= 0 {
				return fmt.Errorf("%w: %w", ErrSchema, fmt.Errorf("record %d carries no positive sequence", r.seq))
			}
			want := lastBySession[r.sessionID] + 1
			if envelope.Seq != want {
				return fmt.Errorf("%w: %w", ErrSchema, fmt.Errorf("record %d of session %s carries sequence %d, want %d", r.seq, r.sessionID, envelope.Seq, want))
			}
			lastBySession[r.sessionID] = envelope.Seq
			r.sessionSeq = envelope.Seq
			cursor = r.seq
		}
		for _, r := range page {
			if _, err := tx.Exec(`UPDATE records SET session_seq = ? WHERE seq = ?`, r.sessionSeq, r.seq); err != nil {
				return fmt.Errorf("%w: %w", ErrSchema, err)
			}
		}
	}
	stmts := []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_records_session_session_seq ON records (session_id, session_seq)`,
		`CREATE TABLE IF NOT EXISTS batches (
			session_id TEXT NOT NULL,
			batch_id TEXT NOT NULL,
			first_seq INTEGER NOT NULL,
			last_seq INTEGER NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY (session_id, batch_id)
		)`,
		`CREATE TRIGGER IF NOT EXISTS records_session_seq_insert
		 BEFORE INSERT ON records
		 WHEN typeof(NEW.session_seq) <> 'integer' OR NEW.session_seq <= 0
		 BEGIN
			SELECT RAISE(ABORT, 'records.session_seq must be a positive integer');
		 END`,
		`CREATE TRIGGER IF NOT EXISTS records_session_seq_update
		 BEFORE UPDATE OF session_seq ON records
		 WHEN typeof(NEW.session_seq) <> 'integer' OR NEW.session_seq <= 0
		 BEGIN
			SELECT RAISE(ABORT, 'records.session_seq must be a positive integer');
		 END`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%w: %w", ErrSchema, err)
		}
	}
	return nil
}
