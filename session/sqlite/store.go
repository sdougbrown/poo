package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// The store the package ships.
var _ session.Store = (*Store)(nil)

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

// leaseClock returns the clock the store's lease decisions read: the
// lease options' clock when set, and the store clock otherwise.
//
// Acquisition, listing liveness, discard and prune all read it, so every
// one of them agrees on whether a lease is live. Record timestamps and a
// prune's default retention stay on the store clock.
func (s *Store) leaseClock() func() time.Time {
	if s.lease.Now != nil {
		return s.lease.Now
	}
	return s.now
}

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
	runWriteHook()
	tx, err := s.db.Begin()
	if err != nil {
		owner.Release()
		return "", err
	}
	defer tx.Rollback()
	if err := owner.checkLive(ctx, tx); err != nil {
		tx.Rollback()
		owner.Release()
		return "", err
	}
	if err := insertHeader(ctx, tx, s.codec, s.now, created); err != nil {
		tx.Rollback()
		owner.Release()
		return "", err
	}
	// The header is the session's first record, so the numbering the
	// session continues from is the session_seq high water this
	// transaction wrote.
	var next int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(session_seq), 0) + 1 FROM records WHERE session_id = ?`, id).Scan(&next); err != nil {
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
		seq:   next,
	}
	return id, nil
}

// insertHeader writes a session's row and its first record, stamped
// sequence 1, in the transaction's own connection.
func insertHeader(ctx context.Context, tx *sql.Tx, codec session.Codec, now func() time.Time, created *core.SessionCreatedRecord) error {
	id := created.SessionID
	meta := session.MetadataOfRecord(created)
	metadataJSON, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	nowT := now()
	core.Stamp(created, 1, nowT)
	line, err := codec.Encode(created)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, format, mode, created_at, updated_at, metadata_json) VALUES (?, ?, ?, ?, ?, ?)`,
		id, created.Format, created.Mode, created.CreatedAt, nowT.Format(time.RFC3339Nano), string(metadataJSON)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, 1)`,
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
	return forkSession(ctx, s.db, s.codec, s.now, id, atSeq, build)
}

// Discard removes a failed fork unless another opener holds its lease.
func (s *Store) Discard(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return discardSession(ctx, s.db, s.leaseClock(), id)
}

// Metadata returns the header of a session the store has not opened.
//
// The read takes no authority: it reads the row the session's create
// wrote and does not open the session. A session the store does not hold
// is its not-found failure.
func (s *Store) Metadata(ctx context.Context, id string) (session.Metadata, error) {
	return metadataOf(ctx, s.db, id)
}

// takeOwner takes the owner on a session: its lease. Every open session
// has one, and a store given no lease options opens sessions with the
// default lease, so a session another process holds is refused whatever
// the store was opened with.
//
// The authority is held for the store's own life — a lease's heartbeat
// ends only at its release — so it takes no context from the open call.
// The lease runs on the store's lease clock: LeaseOptions.Now when set,
// and the store clock otherwise.
func (s *Store) takeOwner(id string) (*LeaseAuthority, error) {
	opts := s.lease
	opts.Now = s.leaseClock()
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
	loaded, err := s.loadLocked(ctx, id, owner)
	if err != nil {
		owner.Release()
		return nil, err
	}
	return loaded, nil
}

// loadLocked loads a session with the owner already taken.
//
// The owner is the caller's: a failure gives it up.
func (s *Store) loadLocked(ctx context.Context, id string, owner *LeaseAuthority) (*session.Loaded, error) {
	meta, err := metadataOf(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	if err := session.CheckMode(meta.Mode); err != nil {
		return nil, err
	}
	recs, _, err := readRecordsFor(ctx, s.db, s.codec, id, nil)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, &session.Error{Code: session.CodeCorruptLog, Message: "the log holds no session"}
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
		return nil, &session.Error{Code: session.CodeStoreError, Message: "recovering the session", Err: err}
	}
	// The records the session holds are the ones in the table, recovery
	// included.
	final, _, err := readRecordsFor(ctx, s.db, s.codec, id, nil)
	if err != nil {
		return nil, err
	}
	// The high water is the number the session's records continue from: the
	// recovery records the load wrote are included.
	var next int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(session_seq), 0) + 1 FROM records WHERE session_id = ?`, id).Scan(&next); err != nil {
		return nil, err
	}
	s.open = &openSession{
		id:    id,
		owner: owner,
		tools: toolClasses(meta.Tools),
		seq:   next,
	}
	warnings := s.recovery.Warnings(meta)
	if w := owner.Warning(); w != "" {
		warnings = append(warnings, w)
	}
	return &session.Loaded{
		ID:           id,
		Metadata:     meta,
		Records:      final,
		Jobs:         core.PendingJobResults(final),
		Continuation: continuation,
		Warnings:     warnings,
	}, nil
}

// makeSink returns a sink that writes a session's recovery records to the
// records table under the owner's lease. It continues the numbering at the
// session's current session_seq high water.
func (s *Store) makeSink(ctx context.Context, id string, owner *LeaseAuthority) (core.RecordSink, error) {
	var high int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(session_seq), 0) FROM records WHERE session_id = ?`, id).Scan(&high); err != nil {
		return nil, err
	}
	return &recordSink{
		db:    s.db,
		id:    id,
		codec: s.codec,
		now:   s.now,
		owner: owner,
		seq:   high,
	}, nil
}

// recordSink writes a session's recovery records to the records table.
type recordSink struct {
	db    *sql.DB
	id    string
	codec session.Codec
	now   func() time.Time
	owner *LeaseAuthority
	// seq is the session_seq of the last record the sink wrote, and of
	// the session's high water before the first write. It advances only
	// after a commit.
	seq int64
}

// Append writes one record.
func (r *recordSink) Append(ctx context.Context, rec core.Record) error {
	if err := r.owner.CheckHeld(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextSeq := r.seq + 1
	at := r.now()
	core.Stamp(rec, nextSeq, at)
	line, err := r.codec.Encode(rec)
	if err != nil {
		return err
	}
	runWriteHook()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkAppendAuthority(ctx, tx, r.owner, r.id, nextSeq); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, ?)`,
		r.id, rec.Meta().Record, string(line), at.Format(time.RFC3339Nano), nextSeq); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, at.Format(time.RFC3339Nano), r.id); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.seq = nextSeq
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
// The record is written as one transaction after the transaction rechecks
// that the session's lease still carries this owner's token and has not
// expired. A run's boundaries, a run's resumption, and a side-effecting
// tool's start and result are synced before the append returns. Those are
// the records a crash must not lose.
func (s *Store) Append(ctx context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &session.Error{Code: session.CodeStoreError, Message: "the store has no open session"}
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
	runWriteHook()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkAppendAuthority(ctx, tx, s.open.owner, s.open.id, nextSeq); err != nil {
		tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, ?)`,
		s.open.id, rec.Meta().Record, string(line), at.Format(time.RFC3339Nano), nextSeq); err != nil {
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
	recs, _, err := readRecordsFor(ctx, s.db, s.codec, id, nil)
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
	return listSessions(ctx, s.db, s.codec, s.leaseClock())
}

// Prune deletes the sessions a policy marks.
//
// A live-leased session is never pruned: the lease holds it. A session
// that is acquired while the prune runs is rechecked inside the
// transaction that deletes it, so it is skipped rather than deleted. A
// session discarded and recreated, or one that gained a record, after
// selection is skipped the same way.
//
// Nothing is deleted without a policy: a prune with neither an age nor
// a count fails with ErrNoPolicy.
func (s *Store) Prune(ctx context.Context, policy session.Policy) (*session.PruneResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return pruneSessions(ctx, s.db, s.codec, s.leaseClock(), s.now, policy)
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
	recs, _, err := readRecordsFor(ctx, s.db, s.codec, s.open.id, nil)
	s.mu.Unlock()
	return recs, err
}

// beforeWriteTransaction is called before the immediate write transaction
// that checks live authority. It is nil in production: a test sets it to
// pause a writer after its preliminary check. That is how a takeover
// that lands between the check and the write is exercised. The package's
// tests are not parallel.
var beforeWriteTransaction func()

// beforePruneDelete is called after a prune selects a candidate and
// before the transaction that deletes it. It is a test hook: nil in
// production.
var beforePruneDelete func(id string)

// runWriteHook calls the write test hook when one is installed.
func runWriteHook() {
	if beforeWriteTransaction != nil {
		beforeWriteTransaction()
	}
}

// Inside the append's write transaction, checkAppendAuthority verifies
// that the owner's lease still carries its token and is live. The expiry
// is read on the authority's clock when the transaction checks it. It
// also requires nextSeq to continue the session's session_seq high water.
// A lease that fails marks the owner lost.
func checkAppendAuthority(ctx context.Context, tx *sql.Tx, owner *LeaseAuthority, id string, nextSeq int64) error {
	high, err := checkWriteAuthority(ctx, tx, id, owner.token, owner.leaseNow())
	if err != nil {
		if errors.Is(err, session.ErrLeaseLost) {
			owner.markLost()
		}
		return err
	}
	if high+1 != nextSeq {
		return &session.Error{Code: session.CodeStoreError, Message: fmt.Sprintf("the record sequence %d does not continue the session at %d", nextSeq, high+1)}
	}
	return nil
}

// checkWriteAuthority verifies, inside the write transaction that depends
// on it, that the lease still carries token and is live at now. It also
// requires the session to exist and returns its session_seq high water.
// It is the transaction-aware lease-and-sequence check the service batch
// append, the SQLite store's append and the recovery sink share.
func checkWriteAuthority(ctx context.Context, tx *sql.Tx, id, token string, now time.Time) (int64, error) {
	live, err := leaseAuthorityInTx(ctx, tx, id, token, now)
	if err != nil {
		return 0, err
	}
	if !live {
		return 0, session.ErrLeaseLost
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id).Scan(&exists); err != nil {
		return 0, err
	}
	if exists == 0 {
		return 0, session.ErrSessionNotFound
	}
	return sessionHighWater(ctx, tx, id)
}

// sessionHighWater returns a session's highest session_seq in the
// caller's transaction.
func sessionHighWater(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	var high int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(session_seq), 0) FROM records WHERE session_id = ?`, id).Scan(&high)
	return high, err
}

// metadataOf returns a session's header without taking authority.
func metadataOf(ctx context.Context, db *sql.DB, id string) (session.Metadata, error) {
	if err := session.ValidateID(id); err != nil {
		return session.Metadata{}, err
	}
	var metadataJSON string
	err := db.QueryRowContext(ctx, `SELECT metadata_json FROM sessions WHERE id = ?`, id).Scan(&metadataJSON)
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

// recordEnvelope is the minimal header a record line carries: its name,
// session-local sequence and timestamp. An append validates an incoming
// line with it, and a tolerant read reads an unknown record's header
// from it. Every other field, such as an origin shaped unlike this
// build's, is opaque and ignored.
type recordEnvelope struct {
	Record string `json:"record"`
	Seq    int64  `json:"seq"`
	TS     string `json:"ts"`
}

// unknownRecord is a stored record whose name the codec does not know.
//
// Its header comes from the line's minimal envelope, so a listing still
// reads its timestamp and a fork copies its payload bytes. The body is
// not interpreted.
type unknownRecord struct {
	core.RecordMeta
}

// decodeStoredRecord decodes a stored payload with codec.
//
// A record name the codec does not know returns an unknownRecord carrying
// the line's minimal envelope and ignoring every other field. Any other
// failure is the codec's error.
func decodeStoredRecord(codec session.Codec, payload []byte) (core.Record, error) {
	rec, err := codec.Decode(payload)
	if err == nil {
		return rec, nil
	}
	if code, ok := session.CodeOf(err); !ok || code != session.CodeCodecMismatch {
		return nil, err
	}
	var env recordEnvelope
	if jerr := json.Unmarshal(payload, &env); jerr != nil || env.Record == "" {
		return nil, err
	}
	return &unknownRecord{RecordMeta: core.RecordMeta{Record: env.Record, Seq: env.Seq, TS: env.TS}}, nil
}

// readRecordsFor returns a session's records in global row order and their
// payload size. A record name the codec does not know fails the read.
// When seqs is not nil it also collects the rows' global seq numbers,
// which Fork uses to bound its copy.
func readRecordsFor(ctx context.Context, db *sql.DB, codec session.Codec, id string, seqs *[]int64) ([]core.Record, int64, error) {
	return readRecordsWith(ctx, db, id, seqs, func(payload []byte, _ string) (core.Record, error) {
		return codec.Decode(payload)
	})
}

// readRecordsTolerating reads a session's records the way readRecordsFor
// does. A record name the codec does not know becomes an unknownRecord
// instead of failing the read. Forking uses it, so a session holding a
// record from another build's vocabulary still forks.
func readRecordsTolerating(ctx context.Context, db *sql.DB, codec session.Codec, id string, seqs *[]int64) ([]core.Record, int64, error) {
	return readRecordsWith(ctx, db, id, seqs, func(payload []byte, _ string) (core.Record, error) {
		return decodeStoredRecord(codec, payload)
	})
}

// readRecordsForSummary reads a session's records for the listing
// projection. A record whose payload carries no timestamp takes the row's
// persisted created_at, so an unstamped append still counts as activity.
// The stored payload bytes are not changed.
func readRecordsForSummary(ctx context.Context, db *sql.DB, codec session.Codec, id string, seqs *[]int64) ([]core.Record, int64, error) {
	return readRecordsWith(ctx, db, id, seqs, func(payload []byte, createdAt string) (core.Record, error) {
		rec, err := decodeStoredRecord(codec, payload)
		if err != nil {
			return nil, err
		}
		if rec.Meta().TS == "" && createdAt != "" {
			rec.Meta().TS = createdAt
		}
		return rec, nil
	})
}

// readRecordsWith returns a session's records in global row order, their
// payload size and optionally their global row sequences, decoding each
// payload with decode. The row's persisted created_at is passed alongside
// the payload so a reader can fall back to it without touching the stored
// bytes.
func readRecordsWith(ctx context.Context, db *sql.DB, id string, seqs *[]int64, decode func(payload []byte, createdAt string) (core.Record, error)) ([]core.Record, int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT seq,payload,COALESCE(created_at, '') FROM records WHERE session_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var recs []core.Record
	var size int64
	for rows.Next() {
		var payload, createdAt string
		var seq int64
		if err := rows.Scan(&seq, &payload, &createdAt); err != nil {
			return nil, 0, err
		}
		if seqs != nil {
			*seqs = append(*seqs, seq)
		}
		size += int64(len(payload))
		rec, err := decode([]byte(payload), createdAt)
		if err != nil {
			return nil, 0, err
		}
		recs = append(recs, rec)
	}
	return recs, size, rows.Err()
}

// sessionSummary is a session's listing together with the record rows the
// listing was computed from. The pair is the global row sequence of its
// header record and of its latest record. Prune carries the pair into
// the delete transaction. It notices a session discarded and recreated,
// or one that gained records, after selection.
type sessionSummary struct {
	Listing   session.Listing
	HeaderSeq int64
	LastSeq   int64
}

// listSessions summarizes every session in the database. leaseNow is the
// clock the lease liveness reads, never a caller-selected retention
// clock.
func listSessions(ctx context.Context, db *sql.DB, codec session.Codec, leaseNow func() time.Time) ([]session.Listing, error) {
	summaries, err := listSessionSummaries(ctx, db, codec, leaseNow)
	if err != nil {
		return nil, err
	}
	out := make([]session.Listing, len(summaries))
	for i, summary := range summaries {
		out[i] = summary.Listing
	}
	return out, nil
}

// listSessionSummaries summarizes every session in the database and
// records the header and latest record row sequences of each listing.
// leaseNow decides whether a session's lease is reported locked.
func listSessionSummaries(ctx context.Context, db *sql.DB, codec session.Codec, leaseNow func() time.Time) ([]sessionSummary, error) {
	type sessionRow struct {
		id           string
		metadataJSON string
	}
	rows, err := db.QueryContext(ctx, `SELECT id, metadata_json FROM sessions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var sessions []sessionRow
	for rows.Next() {
		var row sessionRow
		if err := rows.Scan(&row.id, &row.metadataJSON); err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []sessionSummary
	for _, row := range sessions {
		var meta session.Metadata
		if err := json.Unmarshal([]byte(row.metadataJSON), &meta); err != nil {
			return nil, err
		}
		var seqs []int64
		recs, size, err := readRecordsForSummary(ctx, db, codec, row.id, &seqs)
		if err != nil {
			return nil, err
		}
		sum := session.Projection{}.Summarize(meta, recs)
		sum.Size = size
		locked, err := LeaseLocked(db, row.id, leaseNow())
		if err != nil {
			return nil, err
		}
		sum.Locked = locked
		summary := sessionSummary{Listing: sum}
		if len(seqs) > 0 {
			summary.HeaderSeq = seqs[0]
			summary.LastSeq = seqs[len(seqs)-1]
		}
		out = append(out, summary)
	}
	return out, nil
}

// pruneSessions deletes the sessions a policy marks, rechecking and
// deleting each candidate's rows in one immediate transaction.
//
// leaseNow decides lease liveness. retentionNow is the clock a policy
// without its own Now reads, and policy.Now outranks it for retention;
// neither retention clock decides lease ownership.
//
// The recheck refuses a candidate whose lease is live, and one whose
// session changed after selection. A session discarded and recreated
// under the same id has a different header row. A session that gained a
// record has a different latest row.
func pruneSessions(ctx context.Context, db *sql.DB, codec session.Codec, leaseNow, retentionNow func() time.Time, policy session.Policy) (*session.PruneResult, error) {
	if policy.MaxAge <= 0 && policy.Keep <= 0 {
		return nil, session.ErrNoPolicy
	}
	retention := policy.Now
	if retention.IsZero() {
		retention = retentionNow()
	}
	summaries, err := listSessionSummaries(ctx, db, codec, leaseNow)
	if err != nil {
		return nil, err
	}
	listings := make([]session.Listing, len(summaries))
	selected := make(map[string]sessionSummary, len(summaries))
	for i, summary := range summaries {
		listings[i] = summary.Listing
		selected[summary.Listing.ID] = summary
	}
	byActivity, marked := session.MarkedBy(policy, listings, retention)
	result := &session.PruneResult{}
	for _, listing := range byActivity {
		if !marked(listing) {
			continue
		}
		// A live-leased session is never pruned: the lease holds it.
		leased, err := LeaseLocked(db, listing.ID, leaseNow())
		if err != nil {
			return nil, err
		}
		if leased {
			result.Skipped = append(result.Skipped, listing)
			continue
		}
		if policy.DryRun {
			result.Deleted = append(result.Deleted, listing)
			continue
		}
		if beforePruneDelete != nil {
			beforePruneDelete(listing.ID)
		}
		deleted, err := deletePrunedSession(ctx, db, listing.ID, selected[listing.ID], leaseNow)
		if err != nil {
			return nil, err
		}
		if !deleted {
			result.Skipped = append(result.Skipped, listing)
			continue
		}
		result.Deleted = append(result.Deleted, listing)
	}
	return result, nil
}

// deletePrunedSession deletes one pruning candidate in one immediate
// transaction. It refuses the candidate when its lease is live at the
// clock sampled inside that transaction. It also refuses a session no
// longer the one the prune selected.
func deletePrunedSession(ctx context.Context, db *sql.DB, id string, selected sessionSummary, leaseNow func() time.Time) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	locked, err := leaseLocked(tx, id, leaseNow())
	if err != nil {
		return false, err
	}
	if locked {
		tx.Rollback()
		return false, nil
	}
	var headerSeq, lastSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0) FROM records WHERE session_id = ?`, id).Scan(&headerSeq, &lastSeq); err != nil {
		return false, err
	}
	if headerSeq != selected.HeaderSeq || lastSeq != selected.LastSeq {
		tx.Rollback()
		return false, nil
	}
	if err := deleteSessionRows(ctx, tx, id); err != nil {
		tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// deleteSessionRows deletes a session's append batches, records, lease and
// summary row through the caller's transaction.
func deleteSessionRows(ctx context.Context, tx *sql.Tx, id string) error {
	for _, stmt := range []string{
		`DELETE FROM batches WHERE session_id = ?`,
		`DELETE FROM records WHERE session_id = ?`,
		`DELETE FROM leases WHERE session_id = ?`,
		`DELETE FROM sessions WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
			return err
		}
	}
	return nil
}

// discardSession deletes a session unless another opener holds its lease,
// in one immediate transaction. leaseNow is the clock the lease liveness
// reads.
func discardSession(ctx context.Context, db *sql.DB, leaseNow func() time.Time, id string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	locked, err := leaseLocked(tx, id, leaseNow())
	if err != nil {
		return err
	}
	if locked {
		return session.ErrSessionLocked
	}
	if err := deleteSessionRows(ctx, tx, id); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// forkSession copies a settled prefix of a session into a new session
// without taking the source's lease.
func forkSession(ctx context.Context, db *sql.DB, codec session.Codec, now func() time.Time, id string, atSeq int64, build core.BuildInfo) (session.Metadata, error) {
	if err := session.ValidateID(id); err != nil {
		return session.Metadata{}, err
	}
	// One SELECT gives us a WAL snapshot without reserving the writer
	// while we decode the history and fold the pending state.
	var seqs []int64
	recs, _, err := readRecordsTolerating(ctx, db, codec, id, &seqs)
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
	header.CreatedAt = now().UTC().Format(time.RFC3339Nano)
	first, last := seqs[0], seqs[cut-1]
	tx, err := db.BeginTx(ctx, nil)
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
	if err := insertHeader(ctx, tx, codec, now, header); err != nil {
		return session.Metadata{}, err
	}
	// The table's seq orders rows across all sessions. The session's own
	// sequence number and timestamp travel unchanged in the payload; the
	// copied rows keep the source's session_seq values.
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at, session_seq)
 SELECT ?, type, payload, created_at, session_seq FROM records
 WHERE session_id = ? AND seq > ? AND seq <= ? ORDER BY seq`, header.SessionID, id, first, last); err != nil {
		return session.Metadata{}, err
	}
	if err := tx.Commit(); err != nil {
		return session.Metadata{}, err
	}
	return session.MetadataOfRecord(header), nil
}

// toolClasses returns the tool classes of a session, by name.
func toolClasses(tools []core.ToolInfo) map[string]core.ToolKind {
	out := make(map[string]core.ToolKind, len(tools))
	for _, tool := range tools {
		out[tool.Name] = tool.Class
	}
	return out
}
