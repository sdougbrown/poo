package remote

import (
	"context"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// loadLocked reads a session under its acquired authority, runs the
// pre-recovery gate and recovers the session.
//
// The recovery resolves the session's pending operations through a
// sink. Each recovery record goes over the same fenced, idempotent
// append path under the load's lease. The sink advances its sequence
// only after the service acknowledges a batch. The returned records are
// the ones the service holds after recovery, and the returned nextSeq is
// the sequence the session continues at.
func (s *Store) loadLocked(ctx context.Context, auth *authority) (*session.Loaded, int64, session.Metadata, error) {
	meta, err := s.fetchMetadata(ctx, auth.id)
	if err != nil {
		return nil, 0, session.Metadata{}, err
	}
	if err := session.CheckMode(meta.Mode); err != nil {
		return nil, 0, session.Metadata{}, err
	}
	lines, err := auth.readLines(ctx, 1)
	if err != nil {
		return nil, 0, session.Metadata{}, err
	}
	recs, err := s.decodeLines(lines)
	if err != nil {
		return nil, 0, session.Metadata{}, err
	}
	if len(recs) == 0 {
		return nil, 0, session.Metadata{}, &session.Error{Code: session.CodeCorruptLog, Message: "the log holds no session"}
	}
	if _, ok := recs[0].(*core.SessionCreatedRecord); !ok {
		return nil, 0, session.Metadata{}, &session.Error{Code: session.CodeCorruptLog, Message: "the log does not start with a session"}
	}

	sink := &recordSink{store: s, auth: auth, seq: nextSequence(recs) - 1}
	continuation, err := s.recovery.Resolve(ctx, sink, session.PendingOf(auth.id, recs), meta.Mode, meta)
	if err != nil {
		return nil, 0, session.Metadata{}, &session.Error{Code: session.CodeStoreError, Message: "recovering the session", Err: err}
	}
	lines, err = auth.readLines(ctx, 1)
	if err != nil {
		return nil, 0, session.Metadata{}, err
	}
	final, err := s.decodeLines(lines)
	if err != nil {
		return nil, 0, session.Metadata{}, err
	}
	if len(final) == 0 {
		return nil, 0, session.Metadata{}, &session.Error{Code: session.CodeCorruptLog, Message: "the log holds no session"}
	}
	warnings := s.recovery.Warnings(meta)
	if w := auth.lease.Warning(); w != "" {
		warnings = append(warnings, w)
	}
	return &session.Loaded{
		ID:           auth.id,
		Metadata:     meta,
		Records:      final,
		Jobs:         core.PendingJobResults(final),
		Continuation: continuation,
		Warnings:     warnings,
	}, nextSequence(final), meta, nil
}

// recordSink writes a loaded session's recovery records through the
// remote store's fenced, idempotent append path under the load's lease.
type recordSink struct {
	store *Store
	auth  *authority
	// seq is the sequence of the last record the sink wrote, and of the
	// session's highest record before the first write. It advances only
	// after the service acknowledges a batch.
	seq int64
}

// Append writes one recovery record.
func (r *recordSink) Append(ctx context.Context, rec core.Record) error {
	if err := r.auth.lease.CheckHeld(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextSeq := r.seq + 1
	at := r.store.now()
	core.Stamp(rec, nextSeq, at)
	line, err := r.store.codec.Encode(rec)
	if err != nil {
		return err
	}
	newNext, err := r.auth.appendLine(ctx, nextSeq, line)
	if err != nil {
		return err
	}
	r.seq = newNext - 1
	return nil
}

// Flush reports the context's error. Every recovery record is committed
// and acknowledged synchronously by Append.
func (r *recordSink) Flush(ctx context.Context) error { return ctx.Err() }
