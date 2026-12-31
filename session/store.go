package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
)

// Mode is a session's persistence mode.
type Mode string

const (
	// ModeLogged stores the session's records in a file. The file is
	// the session's: it is locked while the session is open, and it is
	// recovered when the session is loaded.
	ModeLogged Mode = "logged"
	// ModeEphemeral keeps the session's records in memory, for the
	// length of the process. Nothing is written, and there is nothing
	// to load.
	ModeEphemeral Mode = "ephemeral"
	// ModeDurable stores the session's records in a file and continues a
	// run a crash left unsettled. The file is the session's, locked and
	// recovered the way a logged one is; where a logged session settles
	// the pending operations it finds, a durable session plans a
	// continuation and the restored session resumes the run.
	ModeDurable Mode = "durable"
)

// CheckMode returns the failure a mode names, when this build does not
// support it.
//
// The three modes are the ones this build offers. An unknown mode is
// refused with CodeUnsupportedMode.
func CheckMode(mode Mode) error {
	switch mode {
	case ModeLogged, ModeEphemeral, ModeDurable:
		return nil
	}
	return &Error{Code: CodeUnsupportedMode, Message: "unknown persistence mode: " + string(mode)}
}

// Store holds sessions' records.
//
// A store creates sessions, reads a session's header, loads them, lists
// them and prunes them. It implements poo.RecordSink, so a caller hands
// it to a core session as the session's sink.
type Store interface {
	core.RecordSink

	// ReadRecords reads the current session's records back, oldest
	// first. The read side is how the session's history tool and its
	// strategies read what the store retained.
	core.RecordReader

	// Create starts a session in the store and makes it the store's
	// current session. It returns the session's id.
	Create(ctx context.Context, created *core.SessionCreatedRecord) (string, error)

	// Metadata returns the header of a session the store has not opened.
	//
	// The read takes no authority: a caller may learn what a session was
	// before it takes the lock on it. The read honors ctx when the store's
	// medium can: a query is canceled with it, a header-sized file read has
	// nothing to wait on. A session the store does not hold is its
	// not-found failure.
	Metadata(ctx context.Context, id string) (Metadata, error)

	// Load reads a session's records, recovers the session, and makes
	// it the store's current session.
	Load(ctx context.Context, id string) (*Loaded, error)

	// Pending returns the operations a session has not resolved.
	Pending(ctx context.Context, id string) (*Pending, error)

	// List returns the summaries of the sessions in the store.
	List(ctx context.Context) ([]Listing, error)

	// Prune deletes the sessions a policy marks.
	Prune(ctx context.Context, policy Policy) (*PruneResult, error)

	// Close releases the store's resources: the current session's file
	// and its lock.
	Close() error
}

// SessionEnder is an optional store capability: ending a stored session
// under the store's authority.
//
// A store that keeps sessions on disk implements it. An ephemeral store
// does not: there is nothing durable to end.
type SessionEnder interface {
	// EndSession writes and syncs session.closed under the store's own
	// authority. The session must be hibernated, or already closed for a
	// durability confirmation.
	//
	// A closed log is refused by every ordinary load until an explicit
	// reopen. A session whose latest lifecycle record is neither
	// session.hibernated nor session.closed is refused with
	// ErrSessionNotFound. A session another opener holds is refused with
	// ErrSessionLocked and is left untouched. The close is durable before
	// EndSession returns nil.
	//
	// A failure can leave the record written while its durability or cleanup
	// is unconfirmed. A retry reads the authoritative records and confirms
	// the one tombstone. It does not append another. A visible session.closed
	// refuses every ordinary load, even when the kill returned an error.
	EndSession(ctx context.Context, id, source string) error
}

// LifecycleWriter is an optional opening capability: appending a lifecycle
// record through the authority the opening already holds.
//
// It is how a caller writes session.hibernated, session.restored or
// session.closed while it still owns the session. The caller does not
// reacquire the authority or write through a core session. The store
// validates the opening's authority under the backend's fence before the
// record is synced or committed. It never releases the authority. The
// writer refuses session.reopened: only the explicit reopen operation
// writes that record.
type LifecycleWriter interface {
	// AppendLifecycle appends one lifecycle record (session.hibernated,
	// session.restored or session.closed) to the open session and syncs or
	// commits it. A record that would repeat a complete session.closed
	// tombstone is not appended again: the existing tombstone's durability
	// is confirmed and nil is returned. A generic write of session.reopened
	// is refused.
	AppendLifecycle(ctx context.Context, rec core.Record) error
}

// SessionReopener is an optional store capability: explicitly reopening a
// closed session through the shared load path.
type SessionReopener interface {
	// Reopen acquires the store's authority once and reuses the normal load
	// path on that authority. A closed log gets one durable
	// session.reopened record before the load continues. An active session
	// is an ordinary load. A hibernated session follows the ordinary
	// planned restoration. A retry after a committed response was lost
	// continues from the committed state without a second record. A store
	// that cannot reopen reports unsupported instead of falling back.
	Reopen(ctx context.Context, id string) (*Loaded, error)
}

// The stores the package ships.
var (
	_ Store           = (*FileStore)(nil)
	_ Store           = (*Memory)(nil)
	_ SessionEnder    = (*FileStore)(nil)
	_ LifecycleWriter = (*FileStore)(nil)
	_ SessionReopener = (*FileStore)(nil)
)

// FileStore is the file-backed store: one JSONL file per session.
//
// The store holds one session open at a time: the session it created or
// loaded last. Its Append and Flush write to that session. A caller that
// serves several sessions at once gives each one its own store over the
// same directory.
//
// A session's file is <dir>/<session_id>.jsonl, and its lock is
// <dir>/<session_id>.lock.
type FileStore struct {
	// dir is the directory the session files live in.
	dir string
	// codec reads and writes the records.
	codec Codec
	// recovery is what a load reads to recover a session and to say what
	// changed since it was written: the policy, the durable options, the
	// store's clock, and the build and settings the warnings compare.
	recovery Recovery
	// lease, when set, opens sessions with a lease instead of the
	// flock: the session's owner is renewed by a heartbeat, and a dead
	// owner is taken over after the lease expires.
	lease *LeaseOptions
	// mu guards the store's state.
	mu sync.Mutex
	// open is the session the store has open, if any.
	open *openSession
	// initFault is the initialization step the store fails at. It is a
	// test hook: the number counts the steps of a session's
	// construction.
	initFault int
	// appendFault is the number of appends to the open session that
	// succeed before an append fails. It is a test hook.
	appendFault int
	// pruneAfterList runs after a prune reads the listing and before it
	// takes a candidate's authority. It is a test hook.
	pruneAfterList func()
	// lifecycleHooks are the seams the authority-fenced lifecycle write is
	// tested at.
	lifecycleHooks *LifecycleHooks
	// lifecycleSyncFault makes a lifecycle sync fail after its record is
	// written. It is a test hook.
	lifecycleSyncFault error
	// lifecycleCloseFault makes closing the lifecycle log report a failure
	// after the durable record is synced. It is a test hook.
	lifecycleCloseFault error
	// lifecycleReleaseFault makes EndSession report a failed authority
	// release after the cleanup ran. It is a test hook.
	lifecycleReleaseFault error
	// readFault makes ReadRecords report a read failure before it syncs the
	// retained chain. It is a test hook.
	readFault error
}

// openSession is a session the store has open.
type openSession struct {
	// id identifies the session.
	id string
	// path is the session's file.
	path string
	// owner is the session's authority: the flock authority, or the
	// lease authority when the store opens sessions with a lease.
	owner sessionOwner
	// log writes the session's records.
	log *Log
	// tools are the tool classes the session was created with, by
	// name. A tool that is not named here has no class, and its
	// results are not synced.
	tools map[string]core.ToolKind
}

// Option configures a store.
type Option func(*FileStore)

// WithCodec sets the codec the store reads and writes with.
//
// The default is the codec of the current session log format.
func WithCodec(codec Codec) Option {
	return func(s *FileStore) {
		if codec != nil {
			s.codec = codec
		}
	}
}

// WithClock sets the store's clock.
//
// The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(s *FileStore) {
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
	return func(s *FileStore) { s.recovery.Build = build }
}

// WithSettingsHash sets the hash of the settings the store was made
// with.
//
// A session written with other settings is loaded with a warning.
func WithSettingsHash(hash string) Option {
	return func(s *FileStore) { s.recovery.SettingsHash = hash }
}

// WithRecoveryPolicy sets the policy that resolves a loaded session's
// pending operations.
//
// The default is the interrupt policy: v1 marks everything interrupted.
// The policy resolves a logged or ephemeral session; a durable session's
// pending operations are planned, and DurableOptions say how.
func WithRecoveryPolicy(policy RecoveryPolicy) Option {
	return func(s *FileStore) {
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
func WithDurableOptions(opts DurableOptions) Option {
	return func(s *FileStore) { s.recovery.Durable = opts }
}

// WithLeaseOptions sets the lease options the store opens sessions
// with.
//
// When set, a session's owner is a lease instead of the flock: the
// owner is renewed by a heartbeat, and a dead owner is taken over after
// the lease expires. A session that is fenced is refused: its writes
// fail with ErrLeaseLost.
func WithLeaseOptions(opts LeaseOptions) Option {
	return func(s *FileStore) {
		s.lease = &opts
	}
}

// NewStore returns a store over a session directory.
//
// The directory is created when it is missing. It holds the user's
// prompts and answers, so it is created private to its owner.
func NewStore(dir string, opts ...Option) (*FileStore, error) {
	s := &FileStore{
		dir:   dir,
		codec: NewCodec(),
		// No policy: the load settles with the interrupt policy on the
		// store's own clock, whatever a caller set it to.
		recovery: Recovery{
			Now: time.Now,
		},
	}
	for _, opt := range opts {
		opt(s)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "creating " + dir, Err: err}
	}
	return s, nil
}

// Dir returns the directory the store keeps its sessions in.
func (s *FileStore) Dir() string { return s.dir }

// now returns the store's clock.
func (s *FileStore) now() time.Time { return s.recovery.Now() }

// DirStore is a store that keeps its sessions in a directory.
//
// A consumer that needs the directory asks StoreDir, so a store of its own
// answers it by having the method: the seam is the method, not the concrete
// type it is declared on.
type DirStore interface {
	// Dir returns the directory the store keeps its session files in.
	Dir() string
}

// StoreDir returns the directory store keeps its session files in, and the
// empty string for a store that keeps none.
func StoreDir(store Store) string {
	if dir, ok := store.(DirStore); ok {
		return dir.Dir()
	}
	return ""
}

// path returns the path of a session's file.
func (s *FileStore) path(id string) string {
	return filepath.Join(s.dir, id+".jsonl")
}

// Create starts a session in the store.
//
// The session's file is built in a temporary file and renamed into
// place, so a failure leaves no session behind: a half-written log is
// never a session. The store's authority is taken before the first
// record is written, and it is held until the store closes.
//
// The created record's mode must be a mode this build supports.
func (s *FileStore) Create(ctx context.Context, created *core.SessionCreatedRecord) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if created == nil {
		return "", &Error{Code: CodeStoreError, Message: "the session has no header"}
	}
	if err := CheckMode(Mode(created.Mode)); err != nil {
		return "", err
	}
	id := created.SessionID
	if id == "" {
		return "", &Error{Code: CodeStoreError, Message: "the session has no id"}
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
	path := s.path(id)
	if _, err := os.Stat(path); err == nil {
		// The session is already there: a log holds one session, and
		// a second one would take the first one's records with it.
		owner.Release()
		return "", &Error{Code: CodeSessionExists, Message: "the session already exists: " + id}
	} else if !errors.Is(err, fs.ErrNotExist) {
		owner.Release()
		return "", &Error{Code: CodeStoreError, Message: "stating " + path, Err: err}
	}
	if err := s.writeSessionFile(ctx, path, created); err != nil {
		owner.Release()
		return "", err
	}
	log, err := openLog(path, 1, s.now)
	if err != nil {
		os.Remove(path)
		owner.Release()
		return "", &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
	}
	log.appendFault = s.appendFault
	s.open = &openSession{
		id:    id,
		path:  path,
		owner: owner,
		log:   log,
		tools: toolClasses(created.Tools),
	}
	return id, nil
}

// takeOwner takes the owner on a session: the flock authority, or the
// lease authority when the store opens sessions with a lease. The
// authority is held for the store's own life — a lease's heartbeat ends
// only at its release — so it takes no context from the open call.
//
// The lease runs on the store's clock unless its options name one, so a
// store given a clock leases, and lists, on that one timeline.
func (s *FileStore) takeOwner(id string) (sessionOwner, error) {
	if s.lease != nil {
		opts := *s.lease
		if opts.Now == nil {
			opts.Now = s.now
		}
		return AcquireLease(s.dir, id, opts)
	}
	return Acquire(LockPath(s.dir, id))
}

// writeSessionFile writes a new session's file.
//
// The file is built in a temporary file and renamed into place. A
// failure at any step of the construction leaves neither the session's
// file nor the temporary file behind.
func (s *FileStore) writeSessionFile(ctx context.Context, path string, created *core.SessionCreatedRecord) error {
	tmp := path + ".tmp"
	// A temporary file from a crashed construction is stale: the lock
	// says no one is building this session.
	os.Remove(tmp)

	log, err := Open(tmp)
	if err != nil {
		return &Error{Code: CodeStoreError, Message: "creating " + tmp, Err: err}
	}
	log.now = s.now
	// The steps of the construction, in order. A test can fail any of
	// them, and the construction must leave nothing behind either way.
	cleanup := func() {
		log.Close()
		os.Remove(tmp)
		os.Remove(path)
	}
	if s.initFault == 1 {
		cleanup()
		return errInjected
	}
	if err := log.Append(ctx, created); err != nil {
		cleanup()
		return &Error{Code: CodeStoreError, Message: "writing " + tmp, Err: err}
	}
	if s.initFault == 2 {
		cleanup()
		return errInjected
	}
	if err := log.Sync(ctx); err != nil {
		cleanup()
		return &Error{Code: CodeStoreError, Message: "syncing " + tmp, Err: err}
	}
	if s.initFault == 3 {
		cleanup()
		return errInjected
	}
	if err := log.Close(); err != nil {
		os.Remove(tmp)
		os.Remove(path)
		return &Error{Code: CodeStoreError, Message: "closing " + tmp, Err: err}
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		os.Remove(path)
		return &Error{Code: CodeStoreError, Message: "renaming " + tmp, Err: err}
	}
	if s.initFault == 4 {
		os.Remove(tmp)
		os.Remove(path)
		return errInjected
	}
	if err := syncDir(s.dir); err != nil {
		os.Remove(tmp)
		os.Remove(path)
		return &Error{Code: CodeStoreError, Message: "syncing " + s.dir, Err: err}
	}
	return nil
}

// Metadata returns the header of a session the store has not opened.
//
// The read takes no authority, and the file format's knowledge — the
// format check, the migration and the codec — stays in one read, whose
// failures are the ones a caller already maps. The read uses the store's
// codec, the way Load and ReadRecords decode with it.
func (s *FileStore) Metadata(ctx context.Context, id string) (Metadata, error) {
	return metadataWith(s.codec, s.dir, id)
}

// Load reads a session's records, recovers the session, and opens it.
//
// The load takes the authority on the session, so a session another
// process holds is refused with ErrSessionLocked, and a lock that was
// taken for a load that failed is given up before the failure is
// returned.
//
// The load recovers the session: a torn tail is truncated, an
// unfinished job is ended, and an input that never reached the model is
// dropped. A logged session's unsettled run is marked interrupted; a
// durable session's is planned for a continuation, which the load
// returns as the session's plan. The recovery is idempotent, so a load
// that failed partway is finished by the next one, without writing a
// record twice.
func (s *FileStore) Load(ctx context.Context, id string) (*Loaded, error) {
	return s.loadWithIntent(ctx, id, loadOrdinary)
}

// Reopen explicitly reopens a closed session and loads it.
//
// It takes the session's authority once and reuses the shared load path on
// that same authority. A closed log gets one session.reopened record,
// written and synced under the authority fence. The load continues with the
// updated authoritative records. An active session is an ordinary load
// without another record. A hibernated session follows the ordinary planned
// restoration without an artificial reopen record. A visible reopened
// record whose earlier sync failed is confirmed durable before a retry
// succeeds. A failure releases the authority and leaves the committed
// durable state as it is.
func (s *FileStore) Reopen(ctx context.Context, id string) (*Loaded, error) {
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

// loadWithIntent acquires the session's authority and loads it.
func (s *FileStore) loadWithIntent(ctx context.Context, id string, intent loadIntent) (*Loaded, error) {
	if err := ValidateID(id); err != nil {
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
	if intent == loadExplicitReopen {
		// An explicit reopen uses the authority fence on every lifecycle
		// state. It refuses a live lease instead of loading beside it.
		if err := s.withLifecycleFence(owner, id, func() error { return nil }); err != nil {
			owner.Release()
			return nil, err
		}
	}
	loaded, err := s.loadLocked(ctx, id, owner, intent)
	if err != nil {
		owner.Release()
		return nil, err
	}
	return loaded, nil
}

// verifyLoadOwner checks that the load's owner is still the session's
// authority. A lease that expired or was superseded fails the load before
// recovery writes or a loaded session is returned.
func (s *FileStore) verifyLoadOwner(owner sessionOwner) error {
	switch o := owner.(type) {
	case *LeaseAuthority:
		return o.withFence(func() error { return nil })
	case *Authority:
		return o.CheckHeld()
	default:
		return &Error{Code: CodeStoreError, Message: "the session's authority is unknown"}
	}
}

// loadLocked loads a session with the owner already taken.
//
// The owner is the caller's: a failure gives it up. The intent is internal:
// only loadExplicitReopen may write a session.reopened record.
func (s *FileStore) loadLocked(ctx context.Context, id string, owner sessionOwner, intent loadIntent) (*Loaded, error) {
	path := s.path(id)
	_, recs, torn, meta, err := s.inspectLog(path)
	if err != nil {
		return nil, err
	}
	recoveredTail := torn
	lifecycle := LifecycleOf(recs)
	if lifecycle == LifecycleClosed {
		if intent != loadExplicitReopen {
			return nil, ErrSessionClosed
		}
		if err := s.ensureExplicitReopen(ctx, id, owner, path); err != nil {
			return nil, err
		}
		_, recs, torn, meta, err = s.inspectLog(path)
		if err != nil {
			return nil, err
		}
		if LifecycleOf(recs) == LifecycleClosed {
			return nil, ErrSessionClosed
		}
	} else if lifecycle == LifecycleReopened && intent == loadExplicitReopen {
		if err := s.ensureExplicitReopen(ctx, id, owner, path); err != nil {
			return nil, err
		}
	}
	// The explicit reopen repaired any incomplete tail. The recovered tail
	// keeps that report and a later torn read.
	torn = torn || recoveredTail
	if err := s.verifyLoadOwner(owner); err != nil {
		return nil, err
	}
	// A torn tail is recovered only by an accepted, non-closed load: the
	// bytes before the refusal stay as they were. The repair is a mutation
	// of the log, so it takes the mixed-authority lifecycle fence: a flock
	// load refuses a live lease and clears an expired one before it cuts
	// the tail, and a lease load validates its token and expiry.
	if torn {
		if err := s.withLifecycleFence(owner, id, func() error {
			_, _, err := s.readLog(path, true)
			return err
		}); err != nil {
			return nil, err
		}
	}
	created := recs[0].(*core.SessionCreatedRecord)
	log, err := openLog(path, int64(len(recs)), s.now)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
	}
	log.appendFault = s.appendFault
	if err := s.verifyLoadOwner(owner); err != nil {
		return nil, s.closeLoadLog(log, err)
	}
	// The recovery resolves the session's pending operations. A durable
	// session's are planned instead, so its run continues. A failure
	// partway leaves the log with what it wrote, and the next load
	// finishes the job.
	continuation, err := s.recover(ctx, owner, id, log, pendingOf(id, recs), Mode(created.Mode), meta)
	if err != nil {
		return nil, s.closeLoadLog(log, err)
	}
	// The records the session holds are the ones on disk, recovery
	// included. The read does not mutate the log: a stale owner has no
	// repair left to make.
	final, _, err := s.readLog(path, false)
	if err != nil {
		return nil, s.closeLoadLog(log, err)
	}
	recs, err = s.decodeRecords(final)
	if err != nil {
		return nil, s.closeLoadLog(log, err)
	}
	if err := s.verifyLoadOwner(owner); err != nil {
		return nil, s.closeLoadLog(log, err)
	}

	s.open = &openSession{
		id:    id,
		path:  path,
		owner: owner,
		log:   log,
		tools: toolClasses(meta.Tools),
	}
	return &Loaded{
		ID:            id,
		Metadata:      meta,
		Records:       recs,
		RecoveredTail: torn,
		Jobs:          core.PendingJobResults(recs),
		Continuation:  continuation,
		Warnings:      s.recovery.Warnings(meta),
	}, nil
}

// inspectLog reads a session's complete records without changing the log.
//
// It reads complete lines without truncating a torn tail, migrates the
// format in memory, decodes the records and validates the header and the
// mode. A load inspects the lifecycle before it truncates a torn tail,
// opens the log for writing, computes pending work or runs recovery, so a
// refused load leaves the file as it was.
func (s *FileStore) inspectLog(path string) (lines [][]byte, recs []core.Record, torn bool, meta Metadata, err error) {
	lines, torn, err = s.readLog(path, false)
	if err != nil {
		return nil, nil, false, Metadata{}, err
	}
	if len(lines) == 0 {
		return nil, nil, false, Metadata{}, &Error{Code: CodeCorruptLog, Message: "the log holds no session"}
	}
	// The format is in the log's first line. A log in another format is
	// migrated before it is read.
	lines, err = migratedLines(s.codec, lines)
	if err != nil {
		return nil, nil, false, Metadata{}, err
	}
	recs, err = s.decodeRecords(lines)
	if err != nil {
		return nil, nil, false, Metadata{}, err
	}
	created, ok := recs[0].(*core.SessionCreatedRecord)
	if !ok {
		return nil, nil, false, Metadata{}, &Error{Code: CodeCorruptLog, Message: "the log does not start with a session"}
	}
	if err := CheckMode(Mode(created.Mode)); err != nil {
		return nil, nil, false, Metadata{}, err
	}
	meta, err = metadataOf(lines[0])
	if err != nil {
		return nil, nil, false, Metadata{}, err
	}
	return lines, recs, torn, meta, nil
}

// recover resolves a session's pending operations and puts them on disk.
//
// It returns the continuation a durable session has left to do, and nil
// for every other session: those settle what is pending.
//
// The recovery appends only what is missing, so it is idempotent: a
// recovery that failed partway is finished by the next load. The policy
// writes through a sink whose actual append takes the mixed-authority
// lifecycle fence, while flush and the final sync keep their owner fence so
// a clean flock load beside a live lease still syncs without writing. A
// stale owner cannot write or sync over a successor.
func (s *FileStore) recover(ctx context.Context, owner sessionOwner, id string, log *Log, pending *Pending, mode Mode, meta Metadata) (*ContinuationPlan, error) {
	sink := &authoritySink{store: s, owner: owner, id: id, log: log}
	continuation, err := s.recovery.Resolve(ctx, sink, pending, mode, meta)
	if err != nil {
		if errors.Is(err, ErrLeaseLost) {
			return nil, ErrLeaseLost
		}
		if errors.Is(err, ErrSessionLocked) {
			return nil, ErrSessionLocked
		}
		return nil, &Error{Code: CodeStoreError, Message: "recovering the session", Err: err}
	}
	if err := s.withOwnerFence(owner, func() error { return log.Sync(ctx) }); err != nil {
		if errors.Is(err, ErrLeaseLost) {
			return nil, ErrLeaseLost
		}
		if errors.Is(err, ErrSessionLocked) {
			return nil, ErrSessionLocked
		}
		return nil, &Error{Code: CodeStoreError, Message: "syncing the session", Err: err}
	}
	return continuation, nil
}

// authoritySink writes recovery records through the session's owner fence.
//
// Each actual append takes the mixed-authority lifecycle fence, so a flock
// recovery refuses a live lease or clears an expired one before it writes,
// and a lease recovery validates its token and expiry. Flush validates the
// owner under its own authority, and the policy never receives the raw log.
type authoritySink struct {
	store *FileStore
	owner sessionOwner
	id    string
	log   *Log
}

// Append writes one record while the owner is validated under the mixed
// lifecycle fence.
func (s *authoritySink) Append(ctx context.Context, rec core.Record) error {
	return s.store.withLifecycleFence(s.owner, s.id, func() error { return s.log.Append(ctx, rec) })
}

// Flush pushes buffered records out while the owner is validated under its
// own authority.
func (s *authoritySink) Flush(ctx context.Context) error {
	return s.store.withOwnerFence(s.owner, func() error { return s.log.Flush(ctx) })
}

// closeLoadLog closes the log of a failed load without syncing it, joining
// any close failure with the load's failure.
func (s *FileStore) closeLoadLog(log *Log, opErr error) error {
	closeErr := log.closeFile()
	if closeErr != nil {
		closeErr = &Error{Code: CodeStoreError, Message: "closing " + log.Path(), Err: closeErr}
	}
	return joinLifecycleResult(opErr, closeErr)
}

// readLog reads a session's records.
//
// A tail that was cut short is not a record, and a reader does not see
// it. A read that holds the session's authority truncates the tail from
// the file; a read that holds no authority leaves the file alone, so a
// question about a live session never shortens it.
func (s *FileStore) readLog(path string, truncate bool) ([][]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, ErrSessionNotFound
		}
		return nil, false, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	if len(data) == 0 {
		return nil, false, nil
	}
	if data[len(data)-1] == '\n' {
		return bytesLines(data), false, nil
	}
	// The log was cut in the middle of a record. The bytes after the
	// last newline are not a record.
	whole := lastNewline(data) + 1
	if truncate {
		if err := os.Truncate(path, int64(whole)); err != nil {
			return nil, false, &Error{Code: CodeStoreError, Message: "truncating " + path, Err: err}
		}
	}
	return bytesLines(data[:whole]), true, nil
}

// decodeRecords decodes the lines of a log.
func (s *FileStore) decodeRecords(lines [][]byte) ([]core.Record, error) {
	recs := make([]core.Record, 0, len(lines))
	for _, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		rec, err := s.codec.Decode(line)
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// Append writes one record to the open session.
//
// The record is written as one write of the line and its newline. A run's
// boundaries, a run's resumption, and a side-effecting tool's start and
// result, and service detachments are synced before append returns: records a
// crash must not lose. The write, its required sync and any partial-write
// rollback run under the session's authority fence, so a live or expired
// lease is checked on the actual write: a flock owner refuses a live lease
// and clears an expired one, and a lease owner validates its token and
// expiry. A stale or contending writer is refused before bytes are written.
func (s *FileStore) Append(ctx context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &Error{Code: CodeStoreError, Message: "the store has no open session"}
	}
	if IsLifecycleRecord(rec) {
		return s.appendLifecycleLocked(ctx, s.open, rec)
	}
	open := s.open
	return s.withLifecycleFence(open.owner, open.id, func() error {
		if err := open.log.Append(ctx, rec); err != nil {
			return &Error{Code: CodeStoreError, Message: "writing " + rec.Meta().Record, Err: err}
		}
		if NeedsSync(rec, open.tools) {
			if err := open.log.Sync(ctx); err != nil {
				return &Error{Code: CodeStoreError, Message: "syncing " + rec.Meta().Record, Err: err}
			}
		}
		return nil
	})
}

// AppendLifecycle appends one lifecycle record to the open session under the
// authority the opening already holds.
//
// The record is validated against the session's latest lifecycle state,
// written and synced while the authority's fence is held, and never releases
// the authority. A store without an open session refuses the write.
func (s *FileStore) AppendLifecycle(ctx context.Context, rec core.Record) error {
	if !IsLifecycleRecord(rec) {
		return &LifecycleWriteError{Err: &Error{Code: CodeStoreError, Message: rec.Meta().Record + " is not a lifecycle record"}}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &LifecycleWriteError{Err: &Error{Code: CodeStoreError, Message: "the store has no open session"}}
	}
	return s.appendLifecycleLocked(ctx, s.open, rec)
}

// EndSession closes a stored session under the store's authority.
//
// The store takes the session's authority and inspects its records without
// recovering them. When the latest lifecycle record is session.hibernated, it
// writes and syncs a session.closed record. A log whose latest lifecycle
// record is already session.closed is synced and confirmed. It is not
// appended twice. Any other lifecycle is refused with ErrSessionNotFound. A
// session another opener holds is refused with ErrSessionLocked. The
// authority is released on every path. A durable close blocks ordinary
// revival until an explicit reopen.
func (s *FileStore) EndSession(ctx context.Context, id, source string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, err := s.takeOwner(id)
	if err != nil {
		return err
	}
	opErr := s.endSessionWithOwner(ctx, id, source, owner)
	releaseErr := owner.Release()
	if releaseErr == nil && s.lifecycleReleaseFault != nil {
		releaseErr = s.lifecycleReleaseFault
	}
	return joinLifecycleResult(opErr, releaseErr)
}

// endSessionWithOwner runs the fenced part of EndSession with the owner
// already taken.
func (s *FileStore) endSessionWithOwner(ctx context.Context, id, source string, owner sessionOwner) error {
	path := s.path(id)
	s.lifecycleFenceHook()
	return s.withLifecycleFence(owner, id, func() error {
		_, recs, torn, _, err := s.inspectLog(path)
		if err != nil {
			return err
		}
		switch LifecycleOf(recs) {
		case LifecycleClosed:
			return s.syncExistingClosed(ctx, path, int64(len(recs)))
		case LifecycleHibernated:
			// A torn tail is not a record. It is cut away under the fence
			// before the tombstone is appended, so the new line starts a
			// fresh record at the next sequence number.
			if torn {
				if _, _, err := s.readLog(path, true); err != nil {
					return err
				}
			}
			log, err := openLog(path, int64(len(recs)), s.now)
			if err != nil {
				return &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
			}
			nowT := s.now()
			rec := &core.SessionClosedRecord{
				RecordMeta: core.NewRecordMeta("session.closed"),
				At:         nowT.UTC().Format(time.RFC3339Nano),
				Source:     source,
			}
			if err := s.appendLifecycleRecord(ctx, log, rec); err != nil {
				return s.closeLifecycleCleanup(log, err)
			}
			return s.closeLifecycleLog(log)
		default:
			return ErrSessionNotFound
		}
	})
}

// syncExistingClosed establishes the durability of an existing tombstone
// under the fence without appending another record.
func (s *FileStore) syncExistingClosed(ctx context.Context, path string, recs int64) error {
	return s.syncExistingLifecycle(ctx, path, recs, "session.closed")
}

// syncExistingLifecycle syncs an existing complete lifecycle record under the
// fence without appending another record.
func (s *FileStore) syncExistingLifecycle(ctx context.Context, path string, recs int64, name string) error {
	log, err := openLog(path, recs, s.now)
	if err != nil {
		return &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
	}
	if err := s.syncLifecycleLog(ctx, log, name); err != nil {
		return s.closeLifecycleCleanup(log, err)
	}
	return s.closeLifecycleLog(log)
}

// ensureExplicitReopen handles the reopen record for an explicit reopen under
// the authority fence.
//
// A closed log gets one session.reopened record at the next complete
// sequence. It cuts only an incomplete tail under the fence before the
// append. A visible session.reopened record whose earlier sync may have
// failed is synced and confirmed before a retry succeeds. Any other
// lifecycle is left to the shared load path. An active session is an
// ordinary load. A hibernated session is planned restoration without a
// reopen record.
func (s *FileStore) ensureExplicitReopen(ctx context.Context, id string, owner sessionOwner, path string) error {
	s.lifecycleFenceHook()
	return s.withLifecycleFence(owner, id, func() error {
		_, recs, torn, _, err := s.inspectLog(path)
		if err != nil {
			return err
		}
		switch LifecycleOf(recs) {
		case LifecycleClosed:
			if torn {
				if _, _, err := s.readLog(path, true); err != nil {
					return err
				}
			}
			log, err := openLog(path, int64(len(recs)), s.now)
			if err != nil {
				return &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
			}
			nowT := s.now()
			rec := &core.SessionReopenedRecord{
				RecordMeta: core.NewRecordMeta("session.reopened"),
				At:         nowT.UTC().Format(time.RFC3339Nano),
			}
			if err := s.appendLifecycleRecord(ctx, log, rec); err != nil {
				return s.closeLifecycleCleanup(log, err)
			}
			return s.closeLifecycleLog(log)
		case LifecycleReopened:
			return s.syncExistingLifecycle(ctx, path, int64(len(recs)), "session.reopened")
		default:
			return nil
		}
	})
}

// appendLifecycleLocked validates and appends a lifecycle record through the
// authority fence. The caller holds the store's lock and the store has an
// open session. Inspection is nonmutating, and only an accepted record may
// cut a torn tail, reconcile the live sequence, confirm a complete close or
// append.
func (s *FileStore) appendLifecycleLocked(ctx context.Context, open *openSession, rec core.Record) error {
	s.lifecycleFenceHook()
	err := s.withLifecycleFence(open.owner, open.id, func() error {
		if err := open.log.poisonedError(); err != nil {
			return &Error{Code: CodeStoreError, Message: "writing " + rec.Meta().Record, Err: err}
		}
		_, recs, torn, _, err := s.inspectLog(open.path)
		if err != nil {
			return err
		}
		action, err := CheckLifecycleAppend(LifecycleOf(recs), rec)
		if err != nil {
			return err
		}
		if torn {
			if _, _, err := s.readLog(open.path, true); err != nil {
				return err
			}
		}
		// Reconcile the live sequence with the complete records the log
		// holds. A lifecycle write that failed before its bytes reached the
		// file then does not leave a gap in the numbering.
		open.log.setSeq(int64(len(recs)))
		if action == LifecycleAlreadyClosed {
			return s.syncLifecycleLog(ctx, open.log, rec.Meta().Record)
		}
		return s.appendLifecycleRecord(ctx, open.log, rec)
	})
	return lifecycleNoncommitted(err)
}

// LeaseLost is the channel that closes when the open session's lease is
// lost, and nil when the session's ownership is not a lease.
//
// A session that writes through a lease watches the channel: the lease it
// lost fences every write, and the session's run stops at once. The flock
// authority is never lost, so a store that holds one answers nil and the
// session watches nothing.
func (s *FileStore) LeaseLost() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil || s.open.owner == nil {
		return nil
	}
	return s.open.owner.LeaseLost()
}

// Flush pushes the open session's records out.
//
// Every record is written as it comes, so there is nothing buffered.
func (s *FileStore) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return nil
	}
	if err := s.open.owner.CheckHeld(); err != nil {
		return err
	}
	if err := s.open.log.Flush(ctx); err != nil {
		return &Error{Code: CodeStoreError, Message: "flushing the session", Err: err}
	}
	return nil
}

// appendLine writes a record's line as it was recorded, to the open
// session.
//
// It is the write a fork uses. The copied records keep the sequence number
// and timestamp they were recorded with, so the fork's history is the
// source's. The write, its sequence publication and any partial-write
// rollback run under the session's authority fence, like an ordinary append.
func (s *FileStore) appendLine(ctx context.Context, line []byte, seq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &Error{Code: CodeStoreError, Message: "the store has no open session"}
	}
	open := s.open
	return s.withLifecycleFence(open.owner, open.id, func() error {
		if err := open.log.appendLine(ctx, line, seq); err != nil {
			return &Error{Code: CodeStoreError, Message: "writing a copied record", Err: err}
		}
		return nil
	})
}

// LifecycleAction says what appending a lifecycle record does to a log in a
// given lifecycle state.
type LifecycleAction int

const (
	// LifecycleWrite appends the record.
	LifecycleWrite LifecycleAction = iota
	// LifecycleAlreadyClosed means the log already ends in session.closed.
	// The record is not appended again. The caller confirms the existing
	// tombstone's durability under its authority.
	LifecycleAlreadyClosed
)

// IsLifecycleRecord reports whether rec names or holds one of the lifecycle
// records: session.hibernated, session.restored, session.closed or
// session.reopened.
//
// The event name is reserved whatever Go type carries it. A record of
// another kind cannot bypass the lifecycle guard with a lifecycle event in
// its metadata.
func IsLifecycleRecord(rec core.Record) bool {
	switch rec.(type) {
	case *core.SessionHibernatedRecord, *core.SessionRestoredRecord, *core.SessionClosedRecord, *core.SessionReopenedRecord:
		return true
	}
	return isLifecycleEventName(rec.Meta().Record)
}

// isLifecycleEventName reports whether name is one of the lifecycle event
// names.
func isLifecycleEventName(name string) bool {
	switch name {
	case "session.hibernated", "session.restored", "session.closed", "session.reopened":
		return true
	}
	return false
}

// canonicalLifecycleEvent returns the event name a lifecycle Go type
// carries.
func canonicalLifecycleEvent(rec core.Record) (string, bool) {
	switch rec.(type) {
	case *core.SessionHibernatedRecord:
		return "session.hibernated", true
	case *core.SessionRestoredRecord:
		return "session.restored", true
	case *core.SessionClosedRecord:
		return "session.closed", true
	case *core.SessionReopenedRecord:
		return "session.reopened", true
	}
	return "", false
}

// CheckLifecycleAppend validates a lifecycle record against a session's
// latest lifecycle state and says whether to append it.
//
// The record's Go type and its metadata event name must be the canonical
// pair: a hibernation record names session.hibernated, a restore names
// session.restored, a close names session.closed and a reopen names
// session.reopened. A mismatch is refused before any transition or
// confirmation, so a wrong event cannot persist. A hibernation is allowed
// from an open, restored or reopened session. A restore requires a
// hibernated session. A close is allowed after hibernation or a restore.
// Repeating a complete close confirms the existing one instead of appending
// twice. A closed session refuses every other lifecycle write with
// ErrSessionClosed. A generic write of session.reopened is refused. Only the
// explicit reopen operation writes it. A lifecycle event name carried by a
// record of another kind is refused like any other invalid lifecycle write.
func CheckLifecycleAppend(current Lifecycle, rec core.Record) (LifecycleAction, error) {
	event, ok := canonicalLifecycleEvent(rec)
	if !ok {
		return LifecycleWrite, &Error{Code: CodeStoreError, Message: "not a lifecycle record"}
	}
	if rec.Meta().Record != event {
		return LifecycleWrite, &Error{
			Code:    CodeStoreError,
			Message: event + " cannot carry the event " + rec.Meta().Record,
		}
	}
	if event == "session.reopened" {
		return LifecycleWrite, &Error{Code: CodeStoreError, Message: "session.reopened requires an explicit reopen"}
	}
	switch rec.(type) {
	case *core.SessionHibernatedRecord:
		switch current {
		case LifecycleOpen, LifecycleRestored, LifecycleReopened:
			return LifecycleWrite, nil
		case LifecycleClosed:
			return LifecycleWrite, ErrSessionClosed
		default:
			return LifecycleWrite, &Error{Code: CodeStoreError, Message: "the session is already hibernated"}
		}
	case *core.SessionRestoredRecord:
		switch current {
		case LifecycleHibernated:
			return LifecycleWrite, nil
		case LifecycleClosed:
			return LifecycleWrite, ErrSessionClosed
		default:
			return LifecycleWrite, &Error{Code: CodeStoreError, Message: "session.restored requires a hibernated session"}
		}
	case *core.SessionClosedRecord:
		switch current {
		case LifecycleHibernated, LifecycleRestored:
			return LifecycleWrite, nil
		case LifecycleClosed:
			return LifecycleAlreadyClosed, nil
		default:
			return LifecycleWrite, &Error{Code: CodeStoreError, Message: "session.closed requires a hibernated or restored session"}
		}
	}
	return LifecycleWrite, &Error{Code: CodeStoreError, Message: "not a lifecycle record"}
}

// Lifecycle is the latest lifecycle state a session log records.
//
// The lifecycle records are session.hibernated, session.restored,
// session.closed and session.reopened. The latest one wins; a log with
// none is open.
type Lifecycle string

const (
	// LifecycleOpen is a session with no lifecycle record: live or
	// inactive in the ordinary way.
	LifecycleOpen Lifecycle = "open"
	// LifecycleHibernated is a session whose latest lifecycle record is
	// session.hibernated: dormant with its wake schedule.
	LifecycleHibernated Lifecycle = "hibernated"
	// LifecycleRestored is a session whose latest lifecycle record is
	// session.restored: restored from hibernation and active again.
	LifecycleRestored Lifecycle = "restored"
	// LifecycleClosed is a session whose latest lifecycle record is
	// session.closed: an ordinary load refuses it until an explicit
	// reopen.
	LifecycleClosed Lifecycle = "closed"
	// LifecycleReopened is a session whose latest lifecycle record is
	// session.reopened: explicitly reopened and active again.
	LifecycleReopened Lifecycle = "reopened"
)

// LifecycleOf returns the latest lifecycle state of a session's records.
//
// The latest lifecycle record wins and every other record is ignored.
func LifecycleOf(recs []core.Record) Lifecycle {
	lifecycle := LifecycleOpen
	for _, rec := range recs {
		switch rec.(type) {
		case *core.SessionHibernatedRecord:
			lifecycle = LifecycleHibernated
		case *core.SessionRestoredRecord:
			lifecycle = LifecycleRestored
		case *core.SessionClosedRecord:
			lifecycle = LifecycleClosed
		case *core.SessionReopenedRecord:
			lifecycle = LifecycleReopened
		}
	}
	return lifecycle
}

// NeedsSync reports whether a record must be on disk before the session
// carries on.
//
// A run's boundaries, a run's resumption, a tool's start and a
// side-effecting tool's result are the records a crash must not lose: the
// run's outcome, where a resumed run picked up, and the effect that may
// have happened. A session's lifecycle records are synced too: a
// hibernation, a restore, a close and a reopen must survive a crash.
//
// The session header supplies the class for results written without one.
func NeedsSync(rec core.Record, tools map[string]core.ToolKind) bool {
	switch r := rec.(type) {
	case *core.RunStartedRecord, *core.RunSettledRecord:
		return true
	case *core.ToolStartedRecord, *core.RunResumedRecord, *core.RunWaitingRecord:
		// A tool's start is written before the tool can act, so it is on
		// disk before the effect it marks may happen. A resumption's
		// record says where the run picked up, and a waiting record
		// persists a timed yield's wake deadline before the run waits.
		return true
	case *core.SessionHibernatedRecord, *core.SessionRestoredRecord, *core.SessionClosedRecord, *core.SessionReopenedRecord:
		return true
	case *core.JobEndedRecord:
		return r.Cause == core.CauseDetached
	case *core.ToolResultRecord:
		class := r.Class
		if class == "" {
			class = tools[r.Tool]
		}
		return class == core.ClassSideEffecting
	}
	return false
}

// Close releases the store's resources: the open session's file and its
// lock.
func (s *FileStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeOpen()
}

// closeOpen closes the open session, if there is one.
//
// The caller holds the lock.
func (s *FileStore) closeOpen() error {
	if s.open == nil {
		return nil
	}
	open := s.open
	s.open = nil
	logErr := open.log.Close()
	ownerErr := open.owner.Release()
	if logErr != nil {
		return logErr
	}
	return ownerErr
}

// Pending returns the operations a session has not resolved.
//
// The pending operations are what a recovery would resolve: a run that
// started and never settled, a tool call with no result, a permission
// ask with no answer, a job that started and never ended, an input that
// was queued and never reached the model.
//
// The read takes no authority: it is a question about the records, and
// the store's own session is answered from memory.
func (s *FileStore) Pending(ctx context.Context, id string) (*Pending, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.open != nil && s.open.id == id {
		return pendingOf(id, s.recordsOf(s.open)), nil
	}
	lines, _, err := s.readLog(s.path(id), false)
	if err != nil {
		return nil, err
	}
	recs, err := s.decodeRecords(lines)
	if err != nil {
		return nil, err
	}
	return pendingOf(id, recs), nil
}

// recordsOf returns the records of the open session.
//
// The records are the ones the store wrote, so they are the ones on
// disk.
func (s *FileStore) recordsOf(open *openSession) []core.Record {
	lines, _, err := s.readLog(open.path, false)
	if err != nil {
		return nil
	}
	recs, err := s.decodeRecords(lines)
	if err != nil {
		return nil
	}
	return recs
}

// List returns the summaries of the sessions in the store.
//
// A summary is what a reader of the session directory wants: the
// session's id, when it was created, the directory it works in, its
// profile and build, how many runs it had, why its last run settled, how
// big its file is, and whether a process holds its lock.
func (s *FileStore) List(ctx context.Context) ([]Listing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

// listLocked lists the sessions in the store.
//
// The caller holds the lock.
func (s *FileStore) listLocked() ([]Listing, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + s.dir, Err: err}
	}
	out := make([]Listing, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".jsonl")
		sum, err := s.summarize(id)
		if err != nil {
			if errors.Is(err, ErrSessionNotFound) {
				// The session was deleted while the directory was
				// being read.
				continue
			}
			return nil, err
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// summarize computes the summary of one session.
func (s *FileStore) summarize(id string) (Listing, error) {
	path := s.path(id)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Listing{}, ErrSessionNotFound
		}
		return Listing{}, &Error{Code: CodeStoreError, Message: "stating " + path, Err: err}
	}
	sum := Listing{ID: id, Size: info.Size()}
	scan, err := scanSummary(path)
	if err != nil {
		return Listing{}, err
	}
	sum.CreatedAt = scan.created
	sum.Mode = scan.mode
	sum.WorkingDir = scan.workingDir
	sum.Profile = scan.profile
	sum.Build = scan.build
	sum.Name = scan.name
	sum.Runs = scan.runs
	sum.LastReason = scan.lastReason
	sum.LastRunID = scan.lastRunID
	sum.LastSettledAt = scan.lastSettledAt
	sum.LastActivity = scan.lastActivity
	sum.State = stateOf(scan.lifecycle)
	sum.Wakes = scan.wakes
	locked, err := Locked(LockPath(s.dir, id))
	if err != nil {
		return Listing{}, err
	}
	sum.Locked = locked
	if !sum.Locked {
		// A live lease locks the session too: a leased session is
		// held, the way a locked one is.
		leased, err := LeaseLocked(LeasePath(s.dir, id), s.now())
		if err != nil {
			return Listing{}, err
		}
		sum.Locked = leased
	}
	return sum, nil
}

// Prune deletes the sessions a policy marks.
//
// The prune takes each candidate's lock before it deletes it, so a
// session another process is using is skipped, and a session that is
// loaded while the prune runs is either loaded whole or is gone: the
// lock keeps the two apart.
//
// Nothing is deleted without a policy: a prune with neither an age nor
// a count fails with ErrNoPolicy, and the command line turns that into
// an exit code.
func (s *FileStore) Prune(ctx context.Context, policy Policy) (*PruneResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if policy.MaxAge <= 0 && policy.Keep <= 0 {
		return nil, ErrNoPolicy
	}
	now := policy.Now
	if now.IsZero() {
		now = s.now()
	}
	summaries, err := s.listLocked()
	if err != nil {
		return nil, err
	}
	if s.pruneAfterList != nil {
		s.pruneAfterList()
	}
	byActivity, marked := MarkedBy(policy, summaries, now)

	result := &PruneResult{}
	deleted := false
	for _, sum := range byActivity {
		if sum.State == StateHibernated || !marked(sum) {
			continue
		}
		lock, err := Acquire(LockPath(s.dir, sum.ID))
		if err != nil {
			if errors.Is(err, ErrSessionLocked) {
				result.Skipped = append(result.Skipped, sum)
				continue
			}
			return nil, err
		}
		// A live-leased session is never pruned: the lease holds it,
		// the way a lock does.
		leased, err := LeaseLocked(LeasePath(s.dir, sum.ID), now)
		if err != nil {
			lock.Release()
			return nil, err
		}
		if leased {
			lock.Release()
			result.Skipped = append(result.Skipped, sum)
			continue
		}
		// The session's activity and lifecycle may have moved since the
		// listing, so the rules are checked again under the lock. A
		// hibernated session is never pruned.
		fresh, err := s.summarize(sum.ID)
		if err != nil {
			lock.Release()
			if errors.Is(err, ErrSessionNotFound) {
				// The session was deleted while the prune ran.
				continue
			}
			return nil, err
		}
		// The prune holds the lock, so the session is not locked by
		// another process.
		fresh.Locked = false
		if fresh.State == StateHibernated || !marked(fresh) {
			lock.Release()
			continue
		}
		if !policy.DryRun {
			if err := os.Remove(s.path(sum.ID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				lock.Release()
				return nil, &Error{Code: CodeStoreError, Message: "removing " + s.path(sum.ID), Err: err}
			}
			deleted = true
		}
		lock.Release()
		result.Deleted = append(result.Deleted, fresh)
	}
	// A temporary file from a crashed construction is stale once it is
	// old enough, and it is removed under the session's lock.
	removed, err := s.removeStaleTmp(now)
	if err != nil {
		return nil, err
	}
	result.Removed = removed
	if deleted || len(removed) > 0 {
		// A removal is only durable when the directory that held the
		// entry is synced.
		if err := syncDir(s.dir); err != nil {
			return nil, &Error{Code: CodeStoreError, Message: "syncing " + s.dir, Err: err}
		}
	}
	return result, nil
}

// removeStaleTmp removes the temporary files of constructions that were
// cut short.
//
// A temporary file is stale when it is older than an hour: a build that
// is running holds its session's lock, and the removal takes that lock.
func (s *FileStore) removeStaleTmp(now time.Time) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + s.dir, Err: err}
	}
	var removed []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl.tmp") {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) < StaleTmpAge {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".jsonl.tmp")
		lock, err := Acquire(LockPath(s.dir, id))
		if err != nil {
			if errors.Is(err, ErrSessionLocked) {
				continue
			}
			return nil, err
		}
		// A live-leased session is never touched: the lease holds it,
		// the way a lock does.
		leased, err := LeaseLocked(LeasePath(s.dir, id), now)
		if err != nil {
			lock.Release()
			return nil, err
		}
		if leased {
			lock.Release()
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			lock.Release()
			return nil, &Error{Code: CodeStoreError, Message: "removing " + path, Err: err}
		}
		lock.Release()
		removed = append(removed, path)
	}
	return removed, nil
}

// toolClasses returns the tool classes of a session, by name.
func toolClasses(tools []core.ToolInfo) map[string]core.ToolKind {
	out := make(map[string]core.ToolKind, len(tools))
	for _, tool := range tools {
		out[tool.Name] = tool.Class
	}
	return out
}

// openLog opens a session's file for appending, continuing its
// numbering at the given sequence number.
func openLog(path string, seq int64, now func() time.Time) (*Log, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Log{f: f, path: path, seq: seq, now: now}, nil
}

// lastNewline returns the offset of the last newline in some bytes, or
// -1 when there is none.
func lastNewline(data []byte) int {
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '\n' {
			return i
		}
	}
	return -1
}

// logFormat returns the format a log's first line names.
func logFormat(line []byte) (string, error) {
	var envelope struct {
		Format string `json:"format"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return "", &Error{Code: CodeCorruptLog, Message: "the log does not start with a record", Err: err}
	}
	return envelope.Format, nil
}

// summaryScanBuffer is the chunk a summary scan reads at a time. A
// larger buffer reads a store of long lines with fewer read syscalls,
// and readLine keeps the reader advancing whatever the line's length.
const summaryScanBuffer = 64 * 1024

// scanSummary reads the summary of a session's file.
//
// The scan reads what a summary needs and no more: a summary is about
// the session's shape, not about its messages. A log with a torn tail
// is read as far as it goes.
func scanSummary(path string) (*scanned, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	defer f.Close()
	out := newScanned()
	reader := bufio.NewReaderSize(f, summaryScanBuffer)
	for {
		line, err := readLine(reader)
		if err != nil {
			return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
		}
		if line == nil {
			// A tail with no newline was cut short, and is not a record.
			return out, nil
		}
		// A line that does not decode is skipped, so one corrupt record
		// does not hide the activity that followed it.
		var summary summaryLine
		if json.Unmarshal(line, &summary) == nil {
			out.add(summary)
		}
	}
}

// readLine returns the next newline-terminated line, or a nil line at
// the end of the file. The reader advances even on a line longer than
// the buffer: a buffer-full read returns the buffer's fill, and the
// rest of the line is drained into the line being built.
func readLine(reader *bufio.Reader) (line []byte, err error) {
	chunk, err := reader.ReadSlice('\n')
	if err == io.EOF {
		return nil, nil
	}
	if err != nil && err != bufio.ErrBufferFull {
		return nil, err
	}
	if err == bufio.ErrBufferFull {
		line = append([]byte(nil), chunk...)
		for err == bufio.ErrBufferFull {
			var more []byte
			more, err = reader.ReadSlice('\n')
			line = append(line, more...)
		}
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return line, nil
	}
	return chunk, nil
}

// errInjected is the failure a test injects.
var errInjected = errors.New("session: the injected failure")

// ReadRecords reads the open session's records back, oldest first.
//
// It is the read side poo.RecordReader asks for: the session's history
// tool and its strategies read what the store retains through it. The
// read goes through the open session's log, which syncs before it
// reads, so the records a caller sees are whole.
func (s *FileStore) ReadRecords(ctx context.Context) ([]core.Record, error) {
	s.mu.Lock()
	if s.open == nil {
		s.mu.Unlock()
		return nil, &Error{Code: CodeStoreError, Message: "the store has no open session"}
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, &Error{Code: CodeStoreError, Message: "reading the retained chain", Err: err}
	}
	if s.readFault != nil {
		err := s.readFault
		s.mu.Unlock()
		return nil, &Error{Code: CodeStoreError, Message: "reading the retained chain", Err: err}
	}
	if err := s.open.log.Sync(ctx); err != nil {
		s.mu.Unlock()
		return nil, &Error{Code: CodeStoreError, Message: "syncing the retained chain", Err: err}
	}
	// The decode is the load's: the store's codec, and the migration a
	// log in an older format needs, so the history reads the chain the
	// session was restored from. The lock covers the sync and the file
	// read; the decode runs outside it, so a reader of a long session
	// does not stall the appends for the whole parse.
	lines, _, err := s.readLog(s.open.path, false)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// An empty file holds no session, the way the load says so: a
	// header is what makes a log a session.
	if len(lines) == 0 {
		return nil, &Error{Code: CodeCorruptLog, Message: "the log holds no session"}
	}
	format, err := logFormat(lines[0])
	if err != nil {
		return nil, err
	}
	if format != s.codec.Version() {
		migrated, err := s.codec.Migrate(format, lines)
		if err != nil {
			return nil, err
		}
		lines = migrated
	}
	return s.decodeRecords(lines)
}
