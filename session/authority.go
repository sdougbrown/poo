package session

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/sdougbrown/poo/core"
)

// The mode the lock file is created with.
//
// The lock file holds no secret, but it belongs to the session, so it is
// created with the session's own mode.
const lockFileMode = 0o600

// The bounded wait an acquire gives a lock probe.
//
// A probe takes the lock shared for a moment, and a loaded machine can
// deschedule it while it holds the lock. The wait lets an acquire pass a
// probe without waiting on a real holder, which holds the lock
// exclusively for the session's life; a refusal costs at most this
// long.
const (
	acquireProbeWait  = 250 * time.Millisecond
	acquireProbeRetry = 200 * time.Microsecond
)

// sessionOwner is the exclusive right to write a session, held by
// either the flock authority or the lease authority.
type sessionOwner interface {
	Release() error
	LeaseLost() <-chan struct{}
	CheckHeld() error
}

// Authority is the exclusive right to write a session.
//
// The authority is an exclusive flock on the session's lock file. It is
// taken when a session is created or loaded, and it is held until the
// store closes. The kernel releases it when the process dies, so a stale
// owner never blocks a recovery: a killed process leaves the lock free.
type Authority struct {
	// f is the lock file.
	f *os.File
	// path is the lock file's path.
	path string
}

// LockPath returns the path of a session's lock file.
//
// The lock file is never deleted: a lock that names no session is a
// harmless leftover, and deleting one would break the mutual exclusion
// a reader of the directory expects.
func LockPath(dir, id string) string {
	return filepath.Join(dir, id+".lock")
}

// Acquire takes the authority on a session.
//
// The acquire does not wait: a session another process holds is refused
// with ErrSessionLocked, so a second process never writes into a
// session that is live.
//
// The lock file is created when it is missing. The file is the session's
// lock, and its presence says the session was opened at least once.
func Acquire(path string) (*Authority, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, lockFileMode)
	if err != nil {
		return nil, &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
	}
	deadline := time.Now().Add(acquireProbeWait)
	for {
		err := lockExclusive(f)
		if err == nil {
			break
		}
		if !isLockedErr(err) {
			f.Close()
			return nil, &Error{Code: CodeStoreError, Message: "locking " + path, Err: err}
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, ErrSessionLocked
		}
		time.Sleep(acquireProbeRetry)
	}
	return &Authority{f: f, path: path}, nil
}

// Path returns the path of the lock file the authority is held on.
func (a *Authority) Path() string { return a.path }

// CheckHeld reports whether the authority is still held.
//
// The kernel holds the lock for the process's life, so the authority is
// always held: the check never fails.
func (a *Authority) CheckHeld() error { return nil }

// LeaseLost is the channel that closes when the authority is lost.
//
// The flock authority is never lost: the kernel holds the lock for the
// process's life, so the channel never closes. A nil channel is right.
func (a *Authority) LeaseLost() <-chan struct{} { return nil }

// Release gives the authority up.
//
// The lock file stays: it is the session's lock, and the next holder
// takes it again.
func (a *Authority) Release() error {
	if a == nil || a.f == nil {
		return nil
	}
	f := a.f
	a.f = nil
	unlockErr := unlock(f)
	closeErr := f.Close()
	if unlockErr != nil {
		return &Error{Code: CodeStoreError, Message: "unlocking " + a.path, Err: unlockErr}
	}
	if closeErr != nil {
		return &Error{Code: CodeStoreError, Message: "closing " + a.path, Err: closeErr}
	}
	return nil
}

// Locked reports whether a session's lock is held by another process.
//
// The probe takes a shared lock, so two probes never exclude each other
// and only a real holder, which took the lock exclusively, is reported.
// The check does not create the lock file: a session that was never
// opened has no lock and is not locked.
func Locked(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, lockFileMode)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, &Error{Code: CodeStoreError, Message: "opening " + path, Err: err}
	}
	defer f.Close()
	if err := lockShared(f); err != nil {
		if isLockedErr(err) {
			return true, nil
		}
		return false, &Error{Code: CodeStoreError, Message: "locking " + path, Err: err}
	}
	// The check took the lock and gives it up again: the session is
	// free.
	_ = unlock(f)
	return false, nil
}

// LifecycleHooks are the seams an authority-fenced lifecycle write is tested
// at.
//
// A hook runs at a named boundary and blocks the caller until it returns.
// The hooks are exported because a caller that tests a kill racing a wake or
// a hibernate needs the same boundaries on a real store. A hook runs while the
// store holds its own lock, so it must not call back into that store.
type LifecycleHooks struct {
	// BeforeLifecycleFence runs after the writer holds its authority and
	// before it enters the fence that validates it: the lease flock or the
	// write transaction. A test can expire and take over the lease here.
	BeforeLifecycleFence func()
	// BeforeLifecycleSync runs after a file lifecycle record is written and
	// before the file is synced, while the fence is held.
	BeforeLifecycleSync func()
	// BeforeLifecycleWrite runs after the fence is held and before the file
	// lifecycle record is written. A non-nil error refuses the append without
	// writing any bytes.
	BeforeLifecycleWrite func() error
	// LifecycleSyncFault runs after a file lifecycle record is written and
	// before the file is synced, while the fence is held. A non-nil error
	// fails the sync after the record reached the file.
	LifecycleSyncFault func() error
	// BeforeLifecycleCommit runs after a SQLite lifecycle row is written and
	// before the transaction commits, while the write lock is held.
	BeforeLifecycleCommit func()
}

// SetLifecycleHooks installs the store's lifecycle-write hooks and returns a
// function that removes them.
func (s *FileStore) SetLifecycleHooks(hooks *LifecycleHooks) func() {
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
func (s *FileStore) lifecycleFenceHook() {
	if s.lifecycleHooks != nil && s.lifecycleHooks.BeforeLifecycleFence != nil {
		s.lifecycleHooks.BeforeLifecycleFence()
	}
}

// lifecycleSyncHook runs the BeforeLifecycleSync hook, when set.
//
// The caller holds the store's lock.
func (s *FileStore) lifecycleSyncHook() {
	if s.lifecycleHooks != nil && s.lifecycleHooks.BeforeLifecycleSync != nil {
		s.lifecycleHooks.BeforeLifecycleSync()
	}
}

// withLifecycleFence runs fn while the session's authority is validated under
// the backend's fence.
//
// The flock authority holds its exclusive lock for the owner's life, refuses
// another live lease, and clears an expired one so its owner cannot renew it
// past the takeover. The lease authority holds the lease flock and validates
// the persisted token and expiry for the whole of fn, including its sync.
func (s *FileStore) withLifecycleFence(owner sessionOwner, id string, fn func() error) error {
	switch o := owner.(type) {
	case *Authority:
		if err := o.CheckHeld(); err != nil {
			return err
		}
		if err := takeOverLease(LeasePath(s.dir, id), s.now()); err != nil {
			if errors.Is(err, ErrSessionLocked) {
				return ErrSessionLocked
			}
			return &Error{Code: CodeStoreError, Message: "taking over " + LeasePath(s.dir, id), Err: err}
		}
		return fn()
	case *LeaseAuthority:
		return o.withFence(fn)
	default:
		return &Error{Code: CodeStoreError, Message: "the session's authority is unknown"}
	}
}

// withOwnerFence runs fn while the session's owner is validated under its
// authority's fence.
//
// The lease authority holds the lease flock and validates the persisted
// token and expiry for the whole of fn. The flock authority holds its lock
// for the store's life, so it validates its held state without the mixed
// lifecycle exclusion: recovery flush and the final load sync use it,
// while actual log mutations take withLifecycleFence.
func (s *FileStore) withOwnerFence(owner sessionOwner, fn func() error) error {
	switch o := owner.(type) {
	case *Authority:
		if err := o.CheckHeld(); err != nil {
			return err
		}
		return fn()
	case *LeaseAuthority:
		return o.withFence(fn)
	default:
		return &Error{Code: CodeStoreError, Message: "the session's authority is unknown"}
	}
}

// appendLifecycleRecord writes rec to log and syncs it while the fence is
// held.
//
// A failure before the record bytes are written is a proven noncommitment. A
// failure inside the file write or during the sync may leave the record on
// disk, so the error carries the ambiguous classification.
func (s *FileStore) appendLifecycleRecord(ctx context.Context, log *Log, rec core.Record) error {
	if s.lifecycleHooks != nil && s.lifecycleHooks.BeforeLifecycleWrite != nil {
		if err := s.lifecycleHooks.BeforeLifecycleWrite(); err != nil {
			return &LifecycleWriteError{
				Err: &Error{Code: CodeStoreError, Message: "writing " + rec.Meta().Record, Err: err},
			}
		}
	}
	if err := log.Append(ctx, rec); err != nil {
		var writeErr *logWriteError
		return &LifecycleWriteError{
			Err:       &Error{Code: CodeStoreError, Message: "writing " + rec.Meta().Record, Err: err},
			Ambiguous: errors.As(err, &writeErr),
		}
	}
	return s.syncLifecycleLog(ctx, log, rec.Meta().Record)
}

// syncLifecycleLog syncs the log under the fence.
func (s *FileStore) syncLifecycleLog(ctx context.Context, log *Log, name string) error {
	s.lifecycleSyncHook()
	if s.lifecycleSyncFault != nil {
		return &LifecycleWriteError{
			Err:       &Error{Code: CodeStoreError, Message: "syncing " + name, Err: s.lifecycleSyncFault},
			Ambiguous: true,
		}
	}
	if s.lifecycleHooks != nil && s.lifecycleHooks.LifecycleSyncFault != nil {
		if err := s.lifecycleHooks.LifecycleSyncFault(); err != nil {
			return &LifecycleWriteError{
				Err:       &Error{Code: CodeStoreError, Message: "syncing " + name, Err: err},
				Ambiguous: true,
			}
		}
	}
	if err := log.Sync(ctx); err != nil {
		return &LifecycleWriteError{
			Err:       &Error{Code: CodeStoreError, Message: "syncing " + name, Err: err},
			Ambiguous: true,
		}
	}
	return nil
}

// closeLifecycleCleanup closes a lifecycle log after a failed write or sync
// without syncing it, joining any close failure with the operation's failure.
func (s *FileStore) closeLifecycleCleanup(log *Log, opErr error) error {
	closeErr := log.closeFile()
	if closeErr == nil && s.lifecycleCloseFault != nil {
		closeErr = s.lifecycleCloseFault
	}
	if closeErr != nil {
		closeErr = &Error{Code: CodeStoreError, Message: "closing " + log.Path(), Err: closeErr}
	}
	return joinLifecycleResult(opErr, closeErr)
}

// closeLifecycleLog closes a synced lifecycle log.
func (s *FileStore) closeLifecycleLog(log *Log) error {
	err := log.Close()
	if err == nil && s.lifecycleCloseFault != nil {
		err = s.lifecycleCloseFault
	}
	if err != nil {
		return &Error{Code: CodeStoreError, Message: "closing " + log.Path(), Err: err}
	}
	return nil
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
