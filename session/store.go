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

// The stores the package ships.
var (
	_ Store = (*FileStore)(nil)
	_ Store = (*Memory)(nil)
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
func (s *FileStore) loadLocked(ctx context.Context, id string, owner sessionOwner) (*Loaded, error) {
	path := s.path(id)
	lines, torn, err := s.readLog(path, true)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, &Error{Code: CodeCorruptLog, Message: "the log holds no session"}
	}
	// The format is in the log's first line. A log in another format
	// is migrated before it is read.
	lines, err = migratedLines(s.codec, lines)
	if err != nil {
		return nil, err
	}
	recs, err := s.decodeRecords(lines)
	if err != nil {
		return nil, err
	}
	created, ok := recs[0].(*core.SessionCreatedRecord)
	if !ok {
		return nil, &Error{Code: CodeCorruptLog, Message: "the log does not start with a session"}
	}
	if err := CheckMode(Mode(created.Mode)); err != nil {
		return nil, err
	}
	meta, err := metadataOf(lines[0])
	if err != nil {
		return nil, err
	}

	log, err := openLog(path, int64(len(recs)), s.now)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
	}
	log.appendFault = s.appendFault
	// The torn tail is gone and the authority keeps other writers out, so
	// whatever lies past this offset after the recovery is what it wrote.
	recovered, err := log.size()
	if err != nil {
		log.Close()
		return nil, &Error{Code: CodeStoreError, Message: "stating " + path, Err: err}
	}
	// The recovery resolves the session's pending operations. A durable
	// session's are planned instead, so its run continues. A failure
	// partway leaves the log with what it wrote, and the next load
	// finishes the job.
	continuation, err := s.recover(ctx, log, pendingOf(id, recs), Mode(created.Mode), meta)
	if err != nil {
		log.Close()
		return nil, err
	}
	// The records the session holds are the ones on disk, recovery
	// included. Only the recovery's own records are left to read.
	tail, err := readLinesFrom(path, recovered)
	if err != nil {
		log.Close()
		return nil, err
	}
	added, err := s.decodeRecords(tail)
	if err != nil {
		log.Close()
		return nil, err
	}
	recs = append(recs, added...)

	s.open = &openSession{
		id:    id,
		path:  path,
		owner: owner,
		log:   log,
		tools: toolClasses(meta.Tools),
	}
	warnings := s.recovery.Warnings(meta)
	if leased, ok := owner.(interface{ Warning() string }); ok {
		if warning := leased.Warning(); warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return &Loaded{
		ID:            id,
		Metadata:      meta,
		Records:       recs,
		RecoveredTail: torn,
		Jobs:          core.PendingJobResults(recs),
		Continuation:  continuation,
		Warnings:      warnings,
	}, nil
}

// recover resolves a session's pending operations and puts them on disk.
//
// It returns the continuation a durable session has left to do, and nil
// for every other session: those settle what is pending.
//
// The recovery appends only what is missing, so it is idempotent: a
// recovery that failed partway is finished by the next load.
func (s *FileStore) recover(ctx context.Context, log *Log, pending *Pending, mode Mode, meta Metadata) (*ContinuationPlan, error) {
	continuation, err := s.recovery.Resolve(ctx, log, pending, mode, meta)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "recovering the session", Err: err}
	}
	if err := log.Sync(ctx); err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "syncing the session", Err: err}
	}
	return continuation, nil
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

// readLinesFrom returns the whole lines of a log that start at an offset.
func readLinesFrom(path string, offset int64) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	return bytesLines(data), nil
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
// crash must not lose.
func (s *FileStore) Append(ctx context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &Error{Code: CodeStoreError, Message: "the store has no open session"}
	}
	if err := s.open.owner.CheckHeld(); err != nil {
		return err
	}
	if err := s.open.log.Append(ctx, rec); err != nil {
		return &Error{Code: CodeStoreError, Message: "writing " + rec.Meta().Record, Err: err}
	}
	if NeedsSync(rec, s.open.tools) {
		if err := s.open.log.Sync(ctx); err != nil {
			return &Error{Code: CodeStoreError, Message: "syncing " + rec.Meta().Record, Err: err}
		}
	}
	return nil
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
// source's.
func (s *FileStore) appendLine(ctx context.Context, line []byte, seq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return &Error{Code: CodeStoreError, Message: "the store has no open session"}
	}
	if err := s.open.owner.CheckHeld(); err != nil {
		return err
	}
	if err := s.open.log.appendLine(ctx, line, seq); err != nil {
		return &Error{Code: CodeStoreError, Message: "writing a copied record", Err: err}
	}
	return nil
}

// NeedsSync reports whether a record must be on disk before the session
// carries on.
//
// A run's boundaries, a run's resumption, a tool's start and a
// side-effecting tool's result are the records a crash must not lose: the
// run's outcome, where a resumed run picked up, and the effect that may
// have happened.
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
	byActivity, marked := MarkedBy(policy, summaries, now)

	result := &PruneResult{}
	deleted := false
	for _, sum := range byActivity {
		if !marked(sum) {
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
		// The session's activity may have moved since the listing, so
		// the rules are checked again under the lock.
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
		if !marked(fresh) {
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
//
// Most records only move the last activity, so the scan skims their
// timestamps and decodes the one line the newest of them came from. If that
// line is damaged, the timestamp does not count, and the scan starts over and
// decodes every line.
func scanSummary(path string) (*scanned, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	defer f.Close()
	out, intact, err := scanLines(f, true)
	if err == nil && !intact {
		if _, err = f.Seek(0, io.SeekStart); err == nil {
			out, _, err = scanLines(f, false)
		}
	}
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading " + path, Err: err}
	}
	return out, nil
}

// scanLines folds a log's lines into a summary. With skim set, it answers
// intact=false when the line that set the last activity does not decode.
func scanLines(r io.Reader, skim bool) (out *scanned, intact bool, err error) {
	out = &scanned{}
	var newest time.Time
	var newestLine []byte
	reader := bufio.NewReaderSize(r, summaryScanBuffer)
	for {
		line, err := readLine(reader)
		if err != nil {
			return nil, false, err
		}
		if line == nil {
			// A tail with no newline was cut short, and is not a record.
			break
		}
		if skim {
			if name, stamp, ok := recordPrefix(line); ok && !summarized(name) {
				if ts := parseTime(stamp); ts.After(newest) {
					newest = ts
					newestLine = append(newestLine[:0], line...)
				}
				continue
			}
		}
		// A line that does not decode is skipped, so one corrupt record
		// does not hide the activity that followed it.
		var summary summaryLine
		if json.Unmarshal(line, &summary) == nil {
			out.add(summary)
		}
	}
	if newest.After(out.lastActivity) {
		var summary summaryLine
		if json.Unmarshal(newestLine, &summary) != nil {
			return nil, false, nil
		}
		out.add(summary)
	}
	return out, true, nil
}

// recordPrefix returns the name and timestamp at the front of a record's
// line, without decoding the rest. It does not say that the rest is intact.
//
// The codec writes a record's envelope first and in one order, so the scan
// of a store does not pay to parse every message and tool result in it. A
// line in any other shape answers false, and the caller decodes it.
func recordPrefix(line []byte) (name, ts string, ok bool) {
	rest, ok := bytes.CutPrefix(line, []byte(`{"record":"`))
	if !ok {
		return "", "", false
	}
	rawName, rest, ok := bytes.Cut(rest, []byte(`","seq":`))
	if !ok {
		return "", "", false
	}
	seq, rest, ok := bytes.Cut(rest, []byte(`,"ts":"`))
	if !ok {
		return "", "", false
	}
	rawTS, _, ok := bytes.Cut(rest, []byte(`"`))
	if !ok || bytes.ContainsAny(rawName, `"\\`) || bytes.ContainsAny(seq, `",:{}[]`) || bytes.IndexByte(rawTS, '\\') >= 0 {
		return "", "", false
	}
	return string(rawName), string(rawTS), true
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
