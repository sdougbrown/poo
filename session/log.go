// Package session holds a session's records.
//
// The package has three parts. The Log is an append-only JSONL writer:
// one record per line, no recovery. The Store is the file-backed session
// store: it creates sessions, loads them, lists them and prunes them,
// and it holds the authority over a session while it is open. The Memory
// is the ephemeral store: it keeps a session's records for the length of
// the process and writes no file. The Resume is the way back into a
// session: it loads a session, recovers it and restores it, so a
// session carries on in the file it was recorded in.
//
// A session's records are the log's vocabulary, documented in
// docs/reference/session-log-v0.md. The log takes a lock around each write, so a
// concurrent append never interleaves two records' bytes. The lock is a
// mutex, not a file lock: the file lock that keeps two processes out of
// one session is the store's authority.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
)

// Log is an append-only session log.
//
// The log implements poo.RecordSink: Append may be called concurrently,
// and the log serializes the writes, so two records' bytes never
// interleave.
//
// Every record is written as one write of the line and its newline, so
// a reader of the log never sees half a record, and a record that was
// written is a record that is on disk.
type Log struct {
	mu sync.Mutex
	f  *os.File
	// path is the log's path.
	path string
	// seq numbers the records written.
	seq int64
	// now is the log's clock. Nil means time.Now.
	now func() time.Time
	// syncs counts the syncs the log made. It is a test hook.
	syncs int
	// appends counts the appends the log made.
	appends int
	// appendFault is the number of appends that succeed before an
	// append fails. It is a test hook.
	appendFault int
	// writeFault is the number of writes that succeed before a write fails
	// without writing any bytes. It is a test hook.
	writeFault int
	// partialWriteFault is the number of writes that succeed before a write
	// persists half its line and fails. It is a test hook.
	partialWriteFault int
	// writes counts the writes the log attempted. It is a test hook.
	writes int
	// beforeRollback runs before a partial write's bytes are rolled back,
	// while the log's owner is not yet fenced. It is a test hook.
	beforeRollback func()
	// truncateFault makes a partial write's rollback fail. It is a test hook.
	truncateFault error
	// poisoned is the failure that left the descriptor of a failed rollback
	// unusable. It is nil for a log that closed normally.
	poisoned error
}

// Open creates a session log at a path.
//
// The file is created exclusively, so an existing log is never extended:
// a session log is one session's record, and appending a second
// session.created to it would break the vocabulary the log promises.
//
// The directory the log lives in is created when it is missing.
func Open(path string) (*Log, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("session: creating %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("session: %s already exists", path)
		}
		return nil, fmt.Errorf("session: opening %s: %w", path, err)
	}
	return &Log{f: f, path: path}, nil
}

// OpenExisting opens a log that already exists, for appending.
//
// The log continues the file's numbering: the records already in the
// file are counted, so the first record the log writes carries the next
// number. A torn tail is not counted: a tail that was cut short is the
// store's business, and the store truncates it before it appends.
func OpenExisting(path string) (*Log, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("session: opening %s: %w", path, err)
	}
	seq, err := countRecords(path)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Log{f: f, path: path, seq: seq}, nil
}

// countRecords returns the number of whole records a log holds.
func countRecords(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("session: reading %s: %w", path, err)
	}
	var count int64
	for _, line := range bytesLines(data) {
		if len(line) == 0 {
			continue
		}
		count++
	}
	return count, nil
}

// bytesLines returns the whole lines of a log's bytes.
//
// A tail that was cut short is not a line: the log was cut in the middle
// of one.
func bytesLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] != '\n' {
			continue
		}
		out = append(out, data[start:i])
		start = i + 1
	}
	return out
}

// Path returns the log's path.
func (l *Log) Path() string { return l.path }

// Append writes one record.
//
// The write is serialized, so a concurrent append never interleaves two
// records' bytes: a reader of the log never sees half a record.
//
// A context that is already done is refused before any write work,
// without consuming a sequence number, so the log's numbering stays
// dense. The closed-log check below is a precondition, not write work.
//
// A write that fails without persisting the complete line consumes no
// sequence number and any partial bytes are cut back, so the next complete
// record takes the next number and the file has no torn line.
func (l *Log) Append(ctx context.Context, rec core.Record) error {
	return l.append(ctx, rec, nil)
}

// append writes one record. A non-nil fence runs a partial write's rollback
// under the caller's authority, so a stale opener cannot truncate a
// successor's bytes; a rollback that cannot establish the authority fails
// closed instead of mutating the file.
func (l *Log) append(ctx context.Context, rec core.Record, fence func(func() error) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return l.closedError()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("session: appending %s: %w", rec.Meta().Record, err)
	}
	l.appends++
	if l.appendFault > 0 && l.appends == l.appendFault {
		return fmt.Errorf("session: appending %s: %w", rec.Meta().Record, errInjected)
	}
	next := l.seq + 1
	at := time.Now()
	if l.now != nil {
		at = l.now()
	}
	core.Stamp(rec, next, at)

	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("session: encoding %s: %w", rec.Meta().Record, err)
	}
	b = append(b, '\n')
	l.writes++
	if l.writeFault > 0 && l.writes == l.writeFault {
		return fmt.Errorf("session: writing %s: %w", rec.Meta().Record, errInjected)
	}
	if l.partialWriteFault > 0 && l.writes == l.partialWriteFault {
		half := len(b) / 2
		if half < 1 {
			half = 1
		}
		n, err := l.f.Write(b[:half])
		if err == nil {
			err = errInjected
		}
		return l.failWrite(rec.Meta().Record, n, err, fence)
	}
	if err := l.writeLine(b, rec.Meta().Record, fence); err != nil {
		return err
	}
	l.seq = next
	return nil
}

// closedError reports why the log cannot be used. A log poisoned by a failed
// rollback stays unusable until a new opening has a valid descriptor and a
// successful sync.
func (l *Log) closedError() error {
	if l.poisoned != nil {
		return fmt.Errorf("session: the log is poisoned: %w", l.poisoned)
	}
	return fmt.Errorf("session: the log is closed")
}

// poisonedError reports a log poisoned by a failed rollback, and nil for a
// usable log or a log that closed normally.
func (l *Log) poisonedError() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.poisoned == nil {
		return nil
	}
	return fmt.Errorf("session: the log is poisoned: %w", l.poisoned)
}

// writeLine appends one complete line and reports whether it was written.
func (l *Log) writeLine(b []byte, label string, fence func(func() error) error) error {
	n, err := l.f.Write(b)
	if err == nil && n == len(b) {
		return nil
	}
	if err == nil {
		err = io.ErrShortWrite
	}
	return l.failWrite(label, n, err, fence)
}

// failWrite handles a failed write. Partial bytes are cut back to the last
// complete record, under the caller's authority fence when one is set. A log
// whose partial bytes cannot be removed is closed so a later append cannot
// extend a torn line; a reload repairs the suffix.
func (l *Log) failWrite(label string, n int, err error, fence func(func() error) error) error {
	writeErr := fmt.Errorf("session: writing %s: %w", label, err)
	if n <= 0 {
		return writeErr
	}
	if l.beforeRollback != nil {
		l.beforeRollback()
	}
	rollback := func() error {
		info, statErr := l.f.Stat()
		if statErr != nil {
			return statErr
		}
		target := info.Size() - int64(n)
		if target < 0 {
			target = 0
		}
		if l.truncateFault != nil {
			return l.truncateFault
		}
		if truncErr := l.f.Truncate(target); truncErr != nil {
			return truncErr
		}
		if _, seekErr := l.f.Seek(target, io.SeekStart); seekErr != nil {
			return seekErr
		}
		return nil
	}
	var cleanupErr error
	if fence != nil {
		cleanupErr = fence(rollback)
	} else {
		cleanupErr = rollback()
	}
	if cleanupErr != nil {
		return l.poisonWrite(writeErr, n, cleanupErr)
	}
	return writeErr
}

// poisonWrite closes a log whose partial bytes could not be cut back.
func (l *Log) poisonWrite(writeErr error, n int, cleanupErr error) error {
	l.poisoned = cleanupErr
	closeErr := l.f.Close()
	l.f = nil
	if closeErr != nil {
		return fmt.Errorf("%w; rolling back %d bytes: %w; closing: %v", writeErr, n, cleanupErr, closeErr)
	}
	return fmt.Errorf("%w; rolling back %d bytes: %w", writeErr, n, cleanupErr)
}

// appendLine writes a record's line as it was recorded.
//
// The line is the record's own bytes, and seq is the record's sequence
// number: a copied session keeps both, and the log continues from there.
func (l *Log) appendLine(ctx context.Context, line []byte, seq int64, fence func(func() error) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return l.closedError()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("session: appending a copied record: %w", err)
	}
	b := make([]byte, 0, len(line)+1)
	b = append(b, line...)
	b = append(b, '\n')
	if err := l.writeLine(b, "a copied record", fence); err != nil {
		return err
	}
	if seq > l.seq {
		l.seq = seq
	}
	return nil
}

// Flush pushes buffered records to the file.
//
// The log writes every record as it comes, so there is nothing buffered
// and a flush has nothing to push.
func (l *Log) Flush(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("session: flushing: %w", err)
	}
	return nil
}

// ReadRecords reads the log's records back, oldest first.
//
// The log is flushed first, so a reader sees every record it wrote.
// The read is the read side of poo.RecordSink: it is how a session's
// history tool reads what the store retained.
//
// The lock covers the sync and the file read; the decode runs outside
// it, so a reader of a long session does not stall the appends for the
// whole parse.
func (l *Log) ReadRecords(ctx context.Context) ([]core.Record, error) {
	l.mu.Lock()
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return nil, fmt.Errorf("session: reading: %w", err)
	}
	if l.f == nil && l.poisoned != nil {
		l.mu.Unlock()
		return nil, fmt.Errorf("session: reading %s: the log is poisoned: %w", l.path, l.poisoned)
	}
	if l.f != nil {
		if err := l.f.Sync(); err != nil {
			l.mu.Unlock()
			return nil, fmt.Errorf("session: syncing %s: %w", l.path, err)
		}
	}
	data, err := os.ReadFile(l.path)
	l.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("session: reading %s: %w", l.path, err)
	}
	codec := JSONLCodec{}
	var recs []core.Record
	for _, line := range bytesLines(data) {
		if len(line) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("session: reading: %w", err)
		}
		rec, err := codec.Decode(line)
		if err != nil {
			return nil, fmt.Errorf("session: decoding %s: %w", l.path, err)
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// Sync puts the log's records on disk.
//
// The sync is what makes a record durable: the file's contents reach the
// disk, so a crash cannot lose a record the log already wrote.
func (l *Log) Sync(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		if l.poisoned != nil {
			return fmt.Errorf("session: syncing %s: the log is poisoned: %w", l.path, l.poisoned)
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("session: syncing: %w", err)
	}
	if err := l.f.Sync(); err != nil {
		return fmt.Errorf("session: syncing %s: %w", l.path, err)
	}
	l.syncs++
	return nil
}

// Close flushes and closes the log.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Sync()
	cerr := l.f.Close()
	l.f = nil
	if err != nil {
		return err
	}
	return cerr
}

// setSeq sets the sequence number the log's next record continues from.
//
// It is for a store that cut a torn tail away under its authority before it
// appended a record.
func (l *Log) setSeq(seq int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq = seq
}

// closeFile closes the log's file without syncing it.
//
// It is the cleanup after a failed write or sync. Another sync cannot turn
// the failure into a success. A partial line is not made durable.
func (l *Log) closeFile() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// DefaultPath returns the path a session log gets when none is given.
//
// The name carries a timestamp, so concurrent runs in one directory do not
// collide.
func DefaultPath(dir string, at time.Time) string {
	name := "poo-session-" + at.UTC().Format("20060102T150405.000000000Z") + ".jsonl"
	return filepath.Join(dir, name)
}
