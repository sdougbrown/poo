package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// The store the package ships.
var _ session.Store = (*Store)(nil)

// The optional capabilities the store implements.
var (
	_ session.SessionEnder    = (*Store)(nil)
	_ session.LifecycleWriter = (*Store)(nil)
	_ session.SessionReopener = (*Store)(nil)
)

// The store names its directory, so the seam that asks a store where its
// sessions live (session.StoreDir) answers for this one as for the file
// store.
var _ session.DirStore = (*Store)(nil)

// Store is the SQLite-backed session store.
//
// The store holds one session open at a time: the session it created or
// loaded last. Its Append and Flush write to that session. A caller that
// serves several sessions at once gives each one its own store over the
// same database.
//
// A session's records are rows in the records table, and its lease is a
// row in the leases table. Every write is a transaction, and the queries
// are indexed.
type Store struct {
	// db is the database.
	db *sql.DB
	// path is the database's path.
	path string
	// codec reads and writes the records.
	codec session.Codec
	// recovery is what a load reads to recover a session and to say what
	// changed since it was written: the policy, the durable options, the
	// store's clock, and the build and settings the warnings compare.
	recovery session.Recovery
	// lease is how the store opens a session: every open session's owner
	// is a lease, renewed by a heartbeat, and a dead owner is taken over
	// after the lease expires. A store given no lease options opens
	// sessions with the default lease.
	lease LeaseOptions
	// mu guards the store's state.
	mu sync.Mutex
	// open is the session the store has open, if any.
	open *openSession
	// pruneAfterList runs after a prune reads the listing and before it
	// takes a candidate's deletion authority. It is a test hook.
	pruneAfterList func()
	// lifecycleHooks are the seams the authority-fenced lifecycle write is
	// tested at.
	lifecycleHooks *session.LifecycleHooks
	// lifecycleCommitFault makes a lifecycle write's transaction fail before
	// it commits. It is a test hook.
	lifecycleCommitFault error
	// lifecycleAfterCommitFault makes a lifecycle write report a failure after
	// its transaction committed. It is a test hook.
	lifecycleAfterCommitFault error
	// lifecycleReleaseFault makes EndSession report a failed authority release
	// after the cleanup ran. It is a test hook.
	lifecycleReleaseFault error
}

// openSession is a session the store has open.
type openSession struct {
	// id identifies the session.
	id string
	// owner is the session's authority: the lease it was opened with,
	// held until the store closes.
	owner *LeaseAuthority
	// tools are the tool classes the session was created with, by
	// name. A tool that is not named here has no class, and its
	// results are not synced.
	tools map[string]core.ToolKind
	// seq is the number the session's next record is stamped with. The
	// store keeps it so a write does not count the session's records
	// first.
	seq int64
	// syncs counts the syncs the open session made.
	syncs int
}

// Option configures a store.
type Option func(*Store)

// WithCodec sets the codec the store reads and writes with.
//
// The default is the codec of the current session log format.
func WithCodec(codec session.Codec) Option {
	return func(s *Store) {
		if codec != nil {
			s.codec = codec
		}
	}
}

// WithClock sets the store's clock.
//
// The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.recovery.Now = now
		}
	}
}

// WithBuild names the binary that owns the store.
//
// A session written by another build is loaded with a warning: the
// records are still readable, but the binary that wrote them is not
// this one.
func WithBuild(build core.BuildInfo) Option {
	return func(s *Store) { s.recovery.Build = build }
}

// WithSettingsHash sets the hash of the settings the store was made
// with.
//
// A session written with other settings is loaded with a warning.
func WithSettingsHash(hash string) Option {
	return func(s *Store) { s.recovery.SettingsHash = hash }
}

// WithRecoveryPolicy sets the policy that resolves a loaded session's
// pending operations.
//
// The default is the interrupt policy: it marks everything interrupted.
// The policy resolves a logged or ephemeral session; a durable session's
// pending operations are planned, and DurableOptions say how.
func WithRecoveryPolicy(policy session.RecoveryPolicy) Option {
	return func(s *Store) {
		if policy != nil {
			s.recovery.Policy = policy
		}
	}
}

// WithDurableOptions sets how a durable session's continuation is planned.
//
// The load reads the planner's fallback lookup from the session's own
// header, so a plan reads the class and the idempotency the session
// recorded, whatever the store was opened with. A ToolLookup in the
// options outranks it.
func WithDurableOptions(opts session.DurableOptions) Option {
	return func(s *Store) { s.recovery.Durable = opts }
}

// WithLeaseOptions sets the lease options the store opens sessions
// with.
//
// Leases are not optional: the options tune the lease every session
// opens under. Every open session's owner is a lease: the owner is
// renewed by a heartbeat, and a dead owner is taken over after the lease
// expires. A session that is fenced is refused: its writes fail with
// ErrLeaseLost.
//
// The default is the default lease: the TTL session.DefaultLeaseTTL, the
// heartbeat at the TTL divided by three, the process's id for the owner,
// and the store's clock.
func WithLeaseOptions(opts LeaseOptions) Option {
	return func(s *Store) {
		s.lease = opts
	}
}

// New returns a store over a SQLite database at path.
//
// The database is created when it is missing, and the schema is
// migrated. The store opens with WAL journaling and a busy timeout, and
// every transaction it begins is an immediate one.
//
// Every session the store opens is owned by a lease: a store given no
// lease options opens sessions with the default lease. A session another
// process holds is refused, whatever the store was opened with.
func New(path string, opts ...Option) (*Store, error) {
	s := &Store{
		codec: session.NewCodec(),
		// No policy: the load settles with the interrupt policy on the
		// store's own clock, whatever a caller set it to.
		recovery: session.Recovery{
			Now: time.Now,
		},
		lease: LeaseOptions{TTL: session.DefaultLeaseTTL},
	}
	for _, opt := range opts {
		opt(s)
	}
	db, err := Open(path)
	if err != nil {
		return nil, err
	}
	s.db = db
	s.path = path
	return s, nil
}

// Path returns the database's path.
func (s *Store) Path() string { return s.path }

// Dir returns the directory the store keeps its sessions in.
//
// The database lives in the directory the session's files would live
// in, so a consumer that asks where a session is (the wire's
// session_dir, the feed fault logs beside the session's files) gets an
// answer from this store the way it does from the file store.
func (s *Store) Dir() string { return filepath.Dir(s.path) }

// now returns the store's clock.
func (s *Store) now() time.Time { return s.recovery.Now() }

// Create starts a session in the store.
//
// The session's row and its header record are built in one transaction,
// so a failure leaves no session behind. The session's lease is taken
// before the first record is written, and it is held until the store
// closes.
//
// The created record's mode must be a mode this build supports.
func (s *Store) Create(ctx context.Context, created *core.SessionCreatedRecord) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if created == nil {
		return "", &session.Error{Code: session.CodeStoreError, Message: "the session has no header"}
	}
	if err := session.CheckMode(session.Mode(created.Mode)); err != nil {
		return "", err
	}
	id := created.SessionID
	if id == "" {
		return "", &session.Error{Code: session.CodeStoreError, Message: "the session has no id"}
	}
	if created.Format == "" {
		created.Format = s.codec.Version()
	}
	if created.CreatedAt == "" {
		created.CreatedAt = s.now().UTC().Format(time.RFC3339Nano)
	}

	// The store holds one session at a time: the session it is about to
	// open takes the place of the one it had.
	if err := s.closeOpen(); err != nil {
		return "", err
	}

	owner, err := s.takeOwner(id)
	if err != nil {
		return "", err
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id).Scan(&exists); err != nil {
		owner.Release()
		return "", err
	}
	if exists > 0 {
		owner.Release()
		return "", &session.Error{Code: session.CodeSessionExists, Message: "the session already exists: " + id}
	}
	tx, err := s.db.Begin()
	if err != nil {
		owner.Release()
		return "", err
	}
	defer tx.Rollback()
	if err := s.insertHeader(ctx, tx, created); err != nil {
		tx.Rollback()
		owner.Release()
		return "", err
	}
	// The header is the session's first record, so the count the session's
	// numbering continues from is the one this transaction wrote.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM records WHERE session_id = ?`, id).Scan(&count); err != nil {
		tx.Rollback()
		owner.Release()
		return "", err
	}
	if err := tx.Commit(); err != nil {
		owner.Release()
		return "", err
	}
	s.open = &openSession{
		id:    id,
		owner: owner,
		tools: toolClasses(created.Tools),
		seq:   int64(count) + 1,
	}
	return id, nil
}

func (s *Store) insertHeader(ctx context.Context, tx *sql.Tx, created *core.SessionCreatedRecord) error {
	id := created.SessionID
	meta := session.MetadataOfRecord(created)
	metadataJSON, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	nowT := s.now()
	core.Stamp(created, 1, nowT)
	line, err := s.codec.Encode(created)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, format, mode, created_at, updated_at, metadata_json) VALUES (?, ?, ?, ?, ?, ?)`,
		id, created.Format, created.Mode, created.CreatedAt, nowT.Format(time.RFC3339Nano), string(metadataJSON)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
		id, created.Meta().Record, string(line), nowT.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return nil
}

// Fork copies a settled prefix without taking the source's lease or changing
// the session this store has open.
func (s *Store) Fork(ctx context.Context, id string, atSeq int64, build core.BuildInfo) (session.Metadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := session.ValidateID(id); err != nil {
		return session.Metadata{}, err
	}
	// One SELECT gives us a WAL snapshot without reserving the writer
	// while we decode the history and fold the pending state.
	var seqs []int64
	recs, _, err := s.readRecords(ctx, id, &seqs)
	if err != nil {
		return session.Metadata{}, err
	}
	if len(recs) == 0 {
		return session.Metadata{}, session.ErrSessionNotFound
	}
	header, cut, err := session.PrepareFork(id, recs, atSeq, build)
	if err != nil {
		return session.Metadata{}, err
	}
	if err := session.CheckMode(session.Mode(header.Mode)); err != nil {
		return session.Metadata{}, err
	}
	header.CreatedAt = s.now().UTC().Format(time.RFC3339Nano)
	first, last := seqs[0], seqs[cut-1]
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return session.Metadata{}, err
	}
	defer tx.Rollback()
	// Rows are append-only and seq is never reused, even if the same
	// session ID is recreated. Later appends fall outside this range.
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM records JOIN sessions ON sessions.id = records.session_id
 WHERE session_id = ? AND seq BETWEEN ? AND ?`, id, first, last).Scan(&count); err != nil {
		return session.Metadata{}, err
	}
	if count != cut {
		return session.Metadata{}, session.ErrSessionNotFound
	}
	if err := s.insertHeader(ctx, tx, header); err != nil {
		return session.Metadata{}, err
	}
	// The table's seq orders rows across all sessions. The session's own
	// sequence number and timestamp travel unchanged in the payload; a
	// copied lifecycle record is normalized for the new live session.
	copied := session.CopyPrefix(recs, cut)
	type copiedRow struct{ typ, payload, createdAt string }
	rows, err := tx.QueryContext(ctx, `SELECT type, payload, created_at FROM records
 WHERE session_id = ? AND seq > ? AND seq <= ? ORDER BY seq`, id, first, last)
	if err != nil {
		return session.Metadata{}, err
	}
	var copiedRows []copiedRow
	for rows.Next() {
		var row copiedRow
		if err := rows.Scan(&row.typ, &row.payload, &row.createdAt); err != nil {
			rows.Close()
			return session.Metadata{}, err
		}
		copiedRows = append(copiedRows, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return session.Metadata{}, err
	}
	rows.Close()
	if len(copiedRows) != cut-1 {
		return session.Metadata{}, session.ErrSessionNotFound
	}
	for i, row := range copiedRows {
		typ, payload := row.typ, row.payload
		if rec := copied[i]; rec != recs[i+1] {
			b, err := s.codec.Encode(rec)
			if err != nil {
				return session.Metadata{}, err
			}
			typ, payload = rec.Meta().Record, string(b)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
			header.SessionID, typ, payload, row.createdAt); err != nil {
			return session.Metadata{}, err
		}
	}
	for _, rec := range copied[cut-1:] {
		b, err := s.codec.Encode(rec)
		if err != nil {
			return session.Metadata{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
			header.SessionID, rec.Meta().Record, string(b), rec.Meta().TS); err != nil {
			return session.Metadata{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return session.Metadata{}, err
	}
	return session.MetadataOfRecord(header), nil
}

// Discard removes a failed fork unless another opener holds its lease.
func (s *Store) Discard(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteSession(ctx, id)
}

// Metadata returns the header of a session the store has not opened.
//
// The read takes no authority: it reads the row the session's create
// wrote and does not open the session. A session the store does not hold
// is its not-found failure.
func (s *Store) Metadata(ctx context.Context, id string) (session.Metadata, error) {
	if err := session.ValidateID(id); err != nil {
		return session.Metadata{}, err
	}
	var metadataJSON string
	err := s.db.QueryRowContext(ctx, `SELECT metadata_json FROM sessions WHERE id = ?`, id).Scan(&metadataJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return session.Metadata{}, session.ErrSessionNotFound
		}
		return session.Metadata{}, &session.Error{Code: session.CodeStoreError, Message: "reading the session's header: " + id, Err: err}
	}
	var meta session.Metadata
	if err := json.Unmarshal([]byte(metadataJSON), &meta); err != nil {
		return session.Metadata{}, &session.Error{Code: session.CodeStoreError, Message: "reading the session's header: " + id, Err: err}
	}
	return meta, nil
}

// takeOwner takes the owner on a session: its lease. Every open session
// has one, and a store given no lease options opens sessions with the
// default lease, so a session another process holds is refused whatever
// the store was opened with.
//
// The authority is held for the store's own life — a lease's heartbeat
// ends only at its release — so it takes no context from the open call.
// The lease runs on the store's clock unless its options name one, so a
// store given a clock leases, and prunes, on that one timeline.
func (s *Store) takeOwner(id string) (*LeaseAuthority, error) {
	opts := s.lease
	if opts.Now == nil {
		opts.Now = s.now
	}
	return AcquireLease(s.db, id, opts)
}

// Load reads a session's records, recovers the session, and opens it.
//
// The load takes the lease on the session, so a session another process
// holds is refused with ErrSessionLocked, and the lease that was taken
// for a load that failed is given up before the failure is returned.
//
// The load recovers the session: an unfinished job is ended, and an
// input that never reached the model is dropped. A logged session's
// unsettled run is marked interrupted; a durable session's is planned
// for a continuation, which the load returns as the session's plan. The
// recovery is idempotent, so a load that failed partway is finished by
// the next one, without writing a record twice.
func (s *Store) Load(ctx context.Context, id string) (*session.Loaded, error) {
	return s.loadWithIntent(ctx, id, loadOrdinary)
}

// Reopen explicitly reopens a closed session and loads it.
//
// It takes the session's lease once and reuses the shared load path on that
// same authority. A closed log gets one session.reopened record committed
// through the authority-fenced write transaction. The load continues with
// the updated authoritative records. An active session is an ordinary load
// without another record. A hibernated session follows the ordinary planned
// restoration without an artificial reopen record. A retry after a lost
// commit response continues from the committed state without writing a
// second reopened event. A failure releases the lease and leaves the
// committed durable state as it is.
func (s *Store) Reopen(ctx context.Context, id string) (*session.Loaded, error) {
	return s.loadWithIntent(ctx, id, loadExplicitReopen)
}

// loadIntent is the internal intent of a load.
//
// Ordinary callers use Load; only Reopen carries the explicit reopen
// intent. The unexported type keeps the intent unforgeable from outside
// the package.
type loadIntent int

const (
	// loadOrdinary is a normal load: a closed log is refused.
	loadOrdinary loadIntent = iota
	// loadExplicitReopen is an explicit reopen request: a closed log is
	// reopened under the authority fence before the shared load path runs.
	loadExplicitReopen
)

// loadWithIntent acquires the session's lease and loads it.
func (s *Store) loadWithIntent(ctx context.Context, id string, intent loadIntent) (*session.Loaded, error) {
	if err := session.ValidateID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.closeOpen(); err != nil {
		return nil, err
	}
	owner, err := s.takeOwner(id)
	if err != nil {
		return nil, err
	}
	if err := owner.verifyCurrent(); err != nil {
		owner.Release()
		return nil, err
	}
	loaded, err := s.loadLocked(ctx, id, owner, intent)
	if err != nil {
		owner.Release()
		return nil, err
	}
	return loaded, nil
}

// loadLocked loads a session with the owner already taken.
//
// The owner is the caller's: a failure gives it up. The intent is internal:
// only loadExplicitReopen may write a session.reopened record.
func (s *Store) loadLocked(ctx context.Context, id string, owner *LeaseAuthority, intent loadIntent) (*session.Loaded, error) {
	var metadataJSON string
	err := s.db.QueryRowContext(ctx, `SELECT metadata_json FROM sessions WHERE id = ?`, id).Scan(&metadataJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, session.ErrSessionNotFound
		}
		return nil, err
	}
	var meta session.Metadata
	if err := json.Unmarshal([]byte(metadataJSON), &meta); err != nil {
		return nil, err
	}
	if err := session.CheckMode(meta.Mode); err != nil {
		return nil, err
	}
	recs, _, err := s.recordsFor(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, &session.Error{Code: session.CodeCorruptLog, Message: "the log holds no session"}
	}
	if session.LifecycleOf(recs) == session.LifecycleClosed {
		if intent != loadExplicitReopen {
			return nil, session.ErrSessionClosed
		}
		if err := s.reopenClosedLoad(ctx, owner, id); err != nil {
			return nil, err
		}
		recs, _, err = s.recordsFor(ctx, id)
		if err != nil {
			return nil, err
		}
		if session.LifecycleOf(recs) == session.LifecycleClosed {
			return nil, session.ErrSessionClosed
		}
	}
	if err := owner.verifyCurrent(); err != nil {
		return nil, err
	}
	sink, err := s.makeSink(ctx, id, owner)
	if err != nil {
		return nil, err
	}
	pending := session.PendingOf(id, recs)
	// The recovery resolves the session's pending operations. A durable
	// session's are planned instead, so its run continues. A failure
	// partway leaves the records with what it wrote, and the next load
	// finishes the job.
	continuation, err := s.recovery.Resolve(ctx, sink, pending, meta.Mode, meta)
	if err != nil {
		if errors.Is(err, session.ErrLeaseLost) {
			return nil, session.ErrLeaseLost
		}
		return nil, &session.Error{Code: session.CodeStoreError, Message: "recovering the session", Err: err}
	}
	// The records the session holds are the ones in the table, recovery
	// included.
	final, _, err := s.recordsFor(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := owner.verifyCurrent(); err != nil {
		return nil, err
	}
	// The count is the number the session's records continue from: the
	// recovery records the load wrote are included.
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM records WHERE session_id = ?`, id).Scan(&count); err != nil {
		return nil, err
	}
	s.open = &openSession{
		id:    id,
		owner: owner,
		tools: toolClasses(meta.Tools),
		seq:   int64(count) + 1,
	}
	return &session.Loaded{
		ID:           id,
		Metadata:     meta,
		Records:      final,
		Jobs:         core.PendingJobResults(final),
		Continuation: continuation,
		Warnings:     s.recovery.Warnings(meta),
	}, nil
}

// makeSink returns a sink that writes a session's recovery records to the
// records table, continuing its numbering at the session's current count.
func (s *Store) makeSink(ctx context.Context, id string, owner *LeaseAuthority) (core.RecordSink, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM records WHERE session_id = ?`, id).Scan(&count); err != nil {
		return nil, err
	}
	return &recordSink{
		db:    s.db,
		id:    id,
		codec: s.codec,
		now:   s.now,
		seq:   int64(count),
		owner: owner,
	}, nil
}

// recordSink writes a session's recovery records to the records table.
type recordSink struct {
	db    *sql.DB
	id    string
	codec session.Codec
	now   func() time.Time
	seq   int64
	owner *LeaseAuthority
}

// Append writes one record.
func (r *recordSink) Append(ctx context.Context, rec core.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.owner == nil {
		return session.ErrLeaseLost
	}
	r.owner.fenceMu.Lock()
	defer r.owner.fenceMu.Unlock()
	if r.owner.isLost() {
		return session.ErrLeaseLost
	}
	next := r.seq + 1
	at := r.now()
	core.Stamp(rec, next, at)
	line, err := r.codec.Encode(rec)
	if err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := r.owner.checkInTx(tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
		r.id, rec.Meta().Record, string(line), at.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, at.Format(time.RFC3339Nano), r.id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.seq = next
	return nil
}

// Flush pushes the records out.
//
// Every record is written as it comes, so there is nothing buffered.
func (r *recordSink) Flush(ctx context.Context) error {
	return ctx.Err()
}

// Append writes one record to the open session.
//
// The record is written as one transaction. A run's boundaries, a run's
// resumption, and a side-effecting tool's start and result are synced
// before the append returns: those are the records a crash must not lose.
// A lifecycle record goes through the authority-fenced lifecycle write
// path instead.
func (s *Store) Append(ctx context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &session.Error{Code: session.CodeStoreError, Message: "the store has no open session"}
	}
	if session.IsLifecycleRecord(rec) {
		return s.appendLifecycleLocked(ctx, s.open, rec)
	}
	if err := s.open.owner.CheckHeld(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextSeq := s.open.seq
	at := s.now()
	core.Stamp(rec, nextSeq, at)
	line, err := s.codec.Encode(rec)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
		s.open.id, rec.Meta().Record, string(line), at.Format(time.RFC3339Nano)); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, at.Format(time.RFC3339Nano), s.open.id); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.open.seq = nextSeq + 1
	// The sync is the commit: with the WAL's full synchronous mode, the
	// commit puts the record on disk, so a crash cannot lose it.
	if session.NeedsSync(rec, s.open.tools) {
		s.open.syncs++
	}
	return nil
}

// AppendLifecycle appends one lifecycle record to the open session under the
// authority the opening already holds.
//
// The record is validated against the session's latest lifecycle state.
// It is written and committed while the lease authority's fence and the write
// transaction are held. The call never releases the authority. A store
// without an open session refuses the write.
func (s *Store) AppendLifecycle(ctx context.Context, rec core.Record) error {
	if !session.IsLifecycleRecord(rec) {
		return &session.LifecycleWriteError{Err: &session.Error{Code: session.CodeStoreError, Message: rec.Meta().Record + " is not a lifecycle record"}}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &session.LifecycleWriteError{Err: &session.Error{Code: session.CodeStoreError, Message: "the store has no open session"}}
	}
	return s.appendLifecycleLocked(ctx, s.open, rec)
}

// appendLifecycleLocked validates and writes a lifecycle record through the
// authority-fenced lifecycle path. The caller holds the store's lock and the
// store has an open session.
func (s *Store) appendLifecycleLocked(ctx context.Context, open *openSession, rec core.Record) error {
	s.lifecycleFenceHook()
	seq, err := s.lifecycleWriteTx(ctx, open.owner, open.id, func(current session.Lifecycle, _ int, _ time.Time) (core.Record, error) {
		action, err := session.CheckLifecycleAppend(current, rec)
		if err != nil {
			return nil, err
		}
		if action == session.LifecycleAlreadyClosed {
			return nil, nil
		}
		return rec, nil
	})
	if seq > 0 {
		open.seq = seq + 1
		open.syncs++
	}
	return err
}

// EndSession closes a stored session under the store's lease authority.
//
// The store takes the session's lease and inspects its records in the same
// write transaction that validates the lease. When the latest lifecycle
// record is session.hibernated, it commits a session.closed record. A log
// whose latest lifecycle record is already session.closed is confirmed. It is
// not appended twice. Any other lifecycle is refused with ErrSessionNotFound.
// A session another opener holds is refused with ErrSessionLocked. The lease
// is released on every path. A durable close blocks ordinary revival until an
// explicit reopen.
func (s *Store) EndSession(ctx context.Context, id, source string) error {
	if err := session.ValidateID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, err := s.takeOwner(id)
	if err != nil {
		return err
	}
	s.lifecycleFenceHook()
	_, opErr := s.lifecycleWriteTx(ctx, owner, id, func(current session.Lifecycle, _ int, nowT time.Time) (core.Record, error) {
		switch current {
		case session.LifecycleClosed:
			return nil, nil
		case session.LifecycleHibernated:
			return &core.SessionClosedRecord{
				RecordMeta: core.NewRecordMeta("session.closed"),
				At:         nowT.UTC().Format(time.RFC3339Nano),
				Source:     source,
			}, nil
		default:
			return nil, session.ErrSessionNotFound
		}
	})
	releaseErr := owner.Release()
	if releaseErr == nil && s.lifecycleReleaseFault != nil {
		releaseErr = s.lifecycleReleaseFault
	}
	return joinLifecycleResult(opErr, releaseErr)
}

// reopenClosedLoad appends one session.reopened record for a closed session
// through the authority-fenced write transaction. It keeps the owner across
// the transition and the load that follows it.
//
// A transaction that finds the session already reopened confirms the
// committed state without appending a second event. Any other lifecycle is
// no longer closed and refuses the reopen before writing.
func (s *Store) reopenClosedLoad(ctx context.Context, owner *LeaseAuthority, id string) error {
	s.lifecycleFenceHook()
	_, err := s.lifecycleWriteTx(ctx, owner, id, func(current session.Lifecycle, _ int, nowT time.Time) (core.Record, error) {
		switch current {
		case session.LifecycleClosed:
			return &core.SessionReopenedRecord{
				RecordMeta: core.NewRecordMeta("session.reopened"),
				At:         nowT.UTC().Format(time.RFC3339Nano),
			}, nil
		case session.LifecycleReopened:
			return nil, nil
		default:
			return nil, &session.Error{Code: session.CodeStoreError, Message: "the session is not closed"}
		}
	})
	return err
}

// lifecycleWriteTx is the store's one authority-fenced lifecycle write path.
//
// It holds the owner's fence and one immediate transaction. Inside that
// transaction it validates the persisted lease token and expiry. It reads the
// session's latest lifecycle record and next sequence. It appends the record
// the chooser returns, or confirms the existing state when the chooser returns
// nil. Then it commits. It returns the appended record's sequence number, or
// zero when nothing was appended.
func (s *Store) lifecycleWriteTx(ctx context.Context, owner *LeaseAuthority, id string, choose func(session.Lifecycle, int, time.Time) (core.Record, error)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	owner.fenceMu.Lock()
	defer owner.fenceMu.Unlock()
	if owner.isLost() {
		return 0, lifecycleWriteFailure(session.ErrLeaseLost)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	defer tx.Rollback()
	if err := owner.checkInTx(tx); err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id).Scan(&exists); err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	if exists == 0 {
		return 0, lifecycleWriteFailure(session.ErrSessionNotFound)
	}
	recs, _, err := s.readRecordsIn(ctx, tx, id, nil)
	if err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	if len(recs) == 0 {
		return 0, lifecycleWriteFailure(&session.Error{Code: session.CodeCorruptLog, Message: "the log holds no session"})
	}
	nowT := s.now()
	rec, err := choose(session.LifecycleOf(recs), len(recs), nowT)
	if err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	if rec == nil {
		if err := tx.Commit(); err != nil {
			return 0, &session.LifecycleWriteError{Err: err, Ambiguous: true}
		}
		return 0, nil
	}
	seq := int64(len(recs)) + 1
	core.Stamp(rec, seq, nowT)
	line, err := s.codec.Encode(rec)
	if err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at) VALUES (?, ?, ?, ?)`,
		id, rec.Meta().Record, string(line), nowT.Format(time.RFC3339Nano)); err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, nowT.Format(time.RFC3339Nano), id); err != nil {
		return 0, lifecycleWriteFailure(err)
	}
	s.lifecycleCommitHook()
	if s.lifecycleCommitFault != nil {
		return 0, lifecycleWriteFailure(s.lifecycleCommitFault)
	}
	if err := tx.Commit(); err != nil {
		return 0, &session.LifecycleWriteError{Err: err, Ambiguous: true}
	}
	if s.lifecycleAfterCommitFault != nil {
		return seq, &session.LifecycleWriteError{Err: s.lifecycleAfterCommitFault, Ambiguous: true}
	}
	return seq, nil
}

// SetLifecycleHooks installs the store's lifecycle-write hooks and returns a
// function that removes them.
func (s *Store) SetLifecycleHooks(hooks *session.LifecycleHooks) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.lifecycleHooks
	s.lifecycleHooks = hooks
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.lifecycleHooks = prev
	}
}

// lifecycleFenceHook runs the BeforeLifecycleFence hook, when set.
//
// The caller holds the store's lock.
func (s *Store) lifecycleFenceHook() {
	if s.lifecycleHooks != nil && s.lifecycleHooks.BeforeLifecycleFence != nil {
		s.lifecycleHooks.BeforeLifecycleFence()
	}
}

// lifecycleCommitHook runs the BeforeLifecycleCommit hook, when set.
//
// The caller holds the store's lock.
func (s *Store) lifecycleCommitHook() {
	if s.lifecycleHooks != nil && s.lifecycleHooks.BeforeLifecycleCommit != nil {
		s.lifecycleHooks.BeforeLifecycleCommit()
	}
}

// joinLifecycleResult combines a lifecycle operation's failure with the
// failure of releasing its authority.
func joinLifecycleResult(opErr, releaseErr error) error {
	if opErr == nil {
		return releaseErr
	}
	if releaseErr == nil {
		return opErr
	}
	return errors.Join(opErr, releaseErr)
}

// lifecycleWriteFailure wraps err as a proven noncommitment unless it already
// carries a lifecycle classification.
func lifecycleWriteFailure(err error) error {
	if err == nil {
		return nil
	}
	var classified *session.LifecycleWriteError
	if errors.As(err, &classified) {
		return err
	}
	return &session.LifecycleWriteError{Err: err}
}

// LeaseLost is the channel that closes when the open session's lease is
// lost, and nil when the store has no open session.
//
// Every open session is leased, so a session that writes watches the
// channel: the lease it lost fences every write, and the session's run
// stops at once.
func (s *Store) LeaseLost() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return nil
	}
	return s.open.owner.LeaseLost()
}

// Flush pushes the open session's records out.
//
// Every record is written as it comes, so there is nothing buffered.
func (s *Store) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return nil
	}
	if err := s.open.owner.CheckHeld(); err != nil {
		return err
	}
	return ctx.Err()
}

// Close releases the store's resources: the open session's lease and the
// database.
//
// The database closes whatever the open session's release said: a lease
// that could not be released is reported, but it is not the database's
// to hold hostage. Both failures are reported, the lease's first.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	releaseErr := s.closeOpen()
	dbErr := s.db.Close()
	return errors.Join(releaseErr, dbErr)
}

// closeOpen closes the open session, if there is one.
//
// The caller holds the lock.
func (s *Store) closeOpen() error {
	if s.open == nil {
		return nil
	}
	open := s.open
	s.open = nil
	return open.owner.Release()
}

// Pending returns the operations a session has not resolved.
//
// The pending operations are what a recovery would resolve: a run that
// started and never settled, a tool call with no result, a permission
// ask with no answer, a job that started and never ended, a feed's
// attempt that started and never ended, and an input that was queued and
// never reached the model.
//
// The read takes no authority: it is a question about the records.
func (s *Store) Pending(ctx context.Context, id string) (*session.Pending, error) {
	if err := session.ValidateID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, _, err := s.recordsFor(ctx, id)
	if err != nil {
		return nil, err
	}
	return session.PendingOf(id, recs), nil
}

// List returns the summaries of the sessions in the store.
//
// A summary is what a reader of the store wants: the session's id, when
// it was created, the directory it works in, its profile and build, how
// many runs it had, why its last run settled, how big its records are,
// and whether a process holds its lease.
func (s *Store) List(ctx context.Context) ([]session.Listing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked(ctx)
}

// listLocked lists the sessions in the store.
//
// The caller holds the lock.
func (s *Store) listLocked(ctx context.Context) ([]session.Listing, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []session.Listing
	for _, id := range ids {
		sum, err := s.summarizeIn(ctx, s.db, id)
		if errors.Is(err, session.ErrSessionNotFound) {
			// The session was deleted while the store was listing.
			continue
		}
		if err != nil {
			return nil, err
		}
		locked, err := LeaseLocked(s.db, id, s.now())
		if err != nil {
			return nil, err
		}
		sum.Locked = locked
		out = append(out, sum)
	}
	return out, nil
}

// Prune deletes the sessions a policy marks.
//
// A live-leased session is never pruned: the lease holds it. A
// session that is loaded while the prune runs is either loaded whole or
// is gone: the store's lock keeps the two apart.
//
// Nothing is deleted without a policy: a prune with neither an age nor
// a count fails with ErrNoPolicy.
func (s *Store) Prune(ctx context.Context, policy session.Policy) (*session.PruneResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if policy.MaxAge <= 0 && policy.Keep <= 0 {
		return nil, session.ErrNoPolicy
	}
	now := policy.Now
	if now.IsZero() {
		now = s.now()
	}
	summaries, err := s.listLocked(ctx)
	if err != nil {
		return nil, err
	}
	if s.pruneAfterList != nil {
		s.pruneAfterList()
	}
	byActivity, marked := session.MarkedBy(policy, summaries, now)

	result := &session.PruneResult{}
	for _, sum := range byActivity {
		if sum.State == session.StateHibernated || !marked(sum) {
			continue
		}
		// A live-leased session is never pruned: the lease holds it.
		leased, err := LeaseLocked(s.db, sum.ID, now)
		if err != nil {
			return nil, err
		}
		if leased {
			result.Skipped = append(result.Skipped, sum)
			continue
		}
		if policy.DryRun {
			fresh, err := s.summarizeIn(ctx, s.db, sum.ID)
			if err != nil {
				if errors.Is(err, session.ErrSessionNotFound) {
					continue
				}
				return nil, err
			}
			if fresh.State == session.StateHibernated || !marked(fresh) {
				continue
			}
			result.Deleted = append(result.Deleted, sum)
			continue
		}
		outcome, err := s.pruneSession(ctx, sum.ID, now, marked)
		if err != nil {
			return nil, err
		}
		switch outcome {
		case pruneBusy:
			result.Skipped = append(result.Skipped, sum)
		case pruneDeleted:
			result.Deleted = append(result.Deleted, sum)
		}
	}
	return result, nil
}

// pruneOutcome is what deleting one prune candidate did.
type pruneOutcome int

const (
	// pruneSkipped means the session was not deleted: it hibernated since
	// the listing, or its lease became live.
	pruneSkipped pruneOutcome = iota
	// pruneDeleted means the transaction deleted the session.
	pruneDeleted
	// pruneBusy means another owner held the lease inside the transaction.
	pruneBusy
)

// pruneSession deletes one marked session inside the write transaction
// that holds deletion authority.
//
// The lease, the current activity, and the latest lifecycle record are
// read inside the same transaction that deletes. A session another owner
// holds is busy. A session that hibernated or gained activity since the
// listing is no longer marked and is skipped.
func (s *Store) pruneSession(ctx context.Context, id string, now time.Time, marked func(session.Listing) bool) (pruneOutcome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return pruneSkipped, err
	}
	defer tx.Rollback()
	locked, err := leaseLocked(tx, id, now)
	if err != nil {
		return pruneSkipped, err
	}
	if locked {
		return pruneBusy, nil
	}
	fresh, err := s.summarizeIn(ctx, tx, id)
	if err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			return pruneSkipped, nil
		}
		return pruneSkipped, err
	}
	if fresh.State == session.StateHibernated || !marked(fresh) {
		return pruneSkipped, nil
	}
	if err := deleteRows(ctx, tx, id); err != nil {
		return pruneSkipped, err
	}
	if err := tx.Commit(); err != nil {
		return pruneSkipped, err
	}
	return pruneDeleted, nil
}

// deleteSession deletes a session's rows unless another opener holds its
// lease, in one transaction.
func (s *Store) deleteSession(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	locked, err := leaseLocked(tx, id, s.now())
	if err != nil {
		return err
	}
	if locked {
		return session.ErrSessionLocked
	}
	if err := deleteRows(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteRows deletes a session's records, its lease and its summary inside
// tx.
func deleteRows(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM records WHERE session_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM leases WHERE session_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id); err != nil {
		return err
	}
	return nil
}

// ReadRecords reads the open session's records back, oldest first.
//
// It is the read side poo.RecordReader asks for: the session's history
// tool and its strategies read what the store retains through it. The
// records are whole rows, so a reader sees them whole.
func (s *Store) ReadRecords(ctx context.Context) ([]core.Record, error) {
	s.mu.Lock()
	if s.open == nil {
		s.mu.Unlock()
		return nil, &session.Error{Code: session.CodeStoreError, Message: "the store has no open session"}
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, &session.Error{Code: session.CodeStoreError, Message: "reading the retained chain", Err: err}
	}
	recs, _, err := s.recordsFor(ctx, s.open.id)
	s.mu.Unlock()
	return recs, err
}

// recordsFor returns a session's records, in order, and their size.
func (s *Store) recordsFor(ctx context.Context, id string) ([]core.Record, int64, error) {
	return s.readRecords(ctx, id, nil)
}

// queryer is the read surface the database and a transaction share.
type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) readRecords(ctx context.Context, id string, seqs *[]int64) ([]core.Record, int64, error) {
	return s.readRecordsIn(ctx, s.db, id, seqs)
}

// readRecordsIn returns a session's records, their size, and optionally
// their sequence numbers, read through query.
func (s *Store) readRecordsIn(ctx context.Context, query queryer, id string, seqs *[]int64) ([]core.Record, int64, error) {
	rows, err := query.QueryContext(ctx, `SELECT seq,payload FROM records WHERE session_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var recs []core.Record
	var size int64
	for rows.Next() {
		var payload string
		var seq int64
		if err := rows.Scan(&seq, &payload); err != nil {
			return nil, 0, err
		}
		if seqs != nil {
			*seqs = append(*seqs, seq)
		}
		size += int64(len(payload))
		rec, err := s.codec.Decode([]byte(payload))
		if err != nil {
			return nil, 0, err
		}
		recs = append(recs, rec)
	}
	return recs, size, rows.Err()
}

// summarizeIn computes a session's summary from the rows query sees.
func (s *Store) summarizeIn(ctx context.Context, query queryer, id string) (session.Listing, error) {
	var metadataJSON string
	err := query.QueryRowContext(ctx, `SELECT metadata_json FROM sessions WHERE id = ?`, id).Scan(&metadataJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return session.Listing{}, session.ErrSessionNotFound
	}
	if err != nil {
		return session.Listing{}, err
	}
	var meta session.Metadata
	if err := json.Unmarshal([]byte(metadataJSON), &meta); err != nil {
		return session.Listing{}, err
	}
	recs, size, err := s.readRecordsIn(ctx, query, id, nil)
	if err != nil {
		return session.Listing{}, err
	}
	sum := session.Projection{}.Summarize(meta, recs)
	sum.Size = size
	return sum, nil
}

// toolClasses returns the tool classes of a session, by name.
func toolClasses(tools []core.ToolInfo) map[string]core.ToolKind {
	out := make(map[string]core.ToolKind, len(tools))
	for _, tool := range tools {
		out[tool.Name] = tool.Class
	}
	return out
}
