package session

import "errors"

// The codes the store's failures carry.
//
// A client reports the code, not the message: the wire layer maps it to
// the protocol's error code, and the command line maps it to an exit
// code.
const (
	// CodeCodecMismatch means the log was written in a format the
	// codec does not know.
	CodeCodecMismatch = "codec_mismatch"
	// CodeSessionClosed means the session's log is closed: an ordinary
	// load is refused until the session is explicitly reopened.
	CodeSessionClosed = "session_closed"
	// CodeSessionLocked means another process holds the session's lock.
	CodeSessionLocked = "session_locked"
	// CodeLeaseLost means the session's lease was lost: the owner was
	// fenced, and its writes are refused.
	CodeLeaseLost = "lease_lost"
	// CodeSessionNotFound means the store holds no such session.
	CodeSessionNotFound = "session_not_found"
	// CodeSessionExists means the store already holds that session.
	CodeSessionExists = "session_exists"
	// CodeUnsupportedMode means the session's persistence mode is not
	// supported by this build.
	CodeUnsupportedMode = "unsupported_mode"
	// CodeNoPolicy means the prune had no policy: retention is opt-in.
	CodeNoPolicy = "no_policy"
	// CodeCorruptLog means the log does not hold a session.
	CodeCorruptLog = "corrupt_log"
	// CodeStoreError means the store could not read or write a
	// session.
	CodeStoreError = "store_error"
	// CodeInvalidSessionID means the id could reach outside the session
	// directory.
	CodeInvalidSessionID = "invalid_session_id"
	// CodeForkCut means a fork's cut is not a turn boundary: the records
	// before it leave a run, a job, a feed attempt or an input open.
	CodeForkCut = "fork_cut"
)

// The failures the store reports.
//
// They are values, so a caller can test for one with errors.Is.
var (
	// ErrSessionClosed means the session's log is closed to ordinary
	// load until an explicit reopen.
	ErrSessionClosed = &Error{Code: CodeSessionClosed, Message: "the session is closed"}
	// ErrSessionLocked means another process holds the session's lock.
	ErrSessionLocked = &Error{Code: CodeSessionLocked, Message: "another process holds the session's lock"}
	// ErrLeaseLost means the session's lease was lost: the owner was
	// fenced, and its writes are refused.
	ErrLeaseLost = &Error{Code: CodeLeaseLost, Message: "the session's lease was lost"}
	// ErrSessionNotFound means the store holds no such session.
	ErrSessionNotFound = &Error{Code: CodeSessionNotFound, Message: "no such session"}
	// ErrUnsupportedMode means the persistence mode is not supported by
	// this build.
	ErrUnsupportedMode = &Error{Code: CodeUnsupportedMode, Message: "the persistence mode is not supported"}
	// ErrNoPolicy means the prune had no policy.
	ErrNoPolicy = &Error{Code: CodeNoPolicy, Message: "no retention policy"}
	// ErrCodecMismatch means the log was written in a format the codec
	// does not know.
	ErrCodecMismatch = &Error{Code: CodeCodecMismatch, Message: "the log's format does not match the codec"}
	// ErrInvalidSessionID means the id names something outside the
	// session directory.
	ErrInvalidSessionID = &Error{Code: CodeInvalidSessionID, Message: "the session id is not a plain name"}
)

// LifecycleWriteError wraps a failed lifecycle write and reports whether the
// record may have reached the session's log despite the failure.
//
// A lifecycle append that fails before its bytes are written is a proven
// noncommitment: nothing in the log names the hibernation, wake or close. A
// failure after the bytes are written, such as a failed sync or an unconfirmed
// commit, leaves the durable outcome uncertain.
type LifecycleWriteError struct {
	// Err is the failure underneath.
	Err error
	// Ambiguous reports that the record's bytes may have been appended even
	// though the write failed.
	Ambiguous bool
}

// Error returns the wrapped failure's message.
func (e *LifecycleWriteError) Error() string { return e.Err.Error() }

// Unwrap returns the failure underneath.
func (e *LifecycleWriteError) Unwrap() error { return e.Err }

// LifecycleWriteNoncommitted reports whether the failed write's record
// provably did not reach the log.
func (e *LifecycleWriteError) LifecycleWriteNoncommitted() bool { return !e.Ambiguous }

// lifecycleNoncommitted wraps err as a proven noncommitment unless it already
// carries a lifecycle classification.
func lifecycleNoncommitted(err error) error {
	if err == nil {
		return nil
	}
	var classified *LifecycleWriteError
	if errors.As(err, &classified) {
		return err
	}
	return &LifecycleWriteError{Err: err}
}

// Error is a store failure with a code.
//
// The code is what a client reports. The message says what happened, and
// the wrapped failure says why.
type Error struct {
	// Code is the failure's code, e.g. "session_locked".
	Code string
	// Message describes the failure.
	Message string
	// Err is the failure underneath, when there is one.
	Err error
}

// Error returns the failure's message.
func (e *Error) Error() string {
	switch {
	case e.Message != "" && e.Err != nil:
		return "session: " + e.Code + ": " + e.Message + ": " + e.Err.Error()
	case e.Message != "":
		return "session: " + e.Code + ": " + e.Message
	case e.Err != nil:
		return "session: " + e.Code + ": " + e.Err.Error()
	}
	return "session: " + e.Code
}

// Unwrap returns the failure underneath.
func (e *Error) Unwrap() error { return e.Err }

// Is reports whether the failure is one of the given failures.
//
// The failures are compared by their code: a failure that carries a
// code is the failure that code names, whatever the message says.
func (e *Error) Is(target error) bool {
	var other *Error
	if !errors.As(target, &other) {
		return false
	}
	return other.Code == e.Code
}

// LeaseLost reports whether the failure is the lost lease.
//
// The core names this failure through the method, not the type: the
// core cannot import this package, and a method is the one shape both
// sides can name without the cycle.
func (e *Error) LeaseLost() bool { return e.Code == CodeLeaseLost }

// CodeOf returns the code an error carries, and whether it carried one.
//
// An error that is not a store error carries no code.
func CodeOf(err error) (string, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Code, true
	}
	return "", false
}
