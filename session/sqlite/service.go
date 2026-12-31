package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// MaxServiceLeaseTTL is the longest lease the service grants. A
// requested TTL above it is clamped, so a client cannot hold a session
// longer than this.
const MaxServiceLeaseTTL = 5 * time.Minute

// Service is the stateless session-store backend a remote store service
// runs over one SQLite database.
//
// Unlike Store, Service has no open session: every operation names its
// session and carries the lease token that authorizes it. The service
// never starts a lease heartbeat; a client renews its own lease. Every
// lease check runs inside the same immediate write transaction as the
// mutation it authorizes, against the service clock sampled after the
// transaction begins.
type Service struct {
	db    *sql.DB
	codec session.Codec
	now   func() time.Time
}

// ServiceOption configures a Service.
type ServiceOption func(*Service)

// WithServiceClock sets the clock the service reads lease expiry on.
//
// The default is time.Now. The service owns lease expiry, so a test moves
// this clock instead of waiting for a lease to run out.
func WithServiceClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithServiceCodec sets the codec the service decodes record lines with.
//
// The default is the current session log format's codec.
func WithServiceCodec(codec session.Codec) ServiceOption {
	return func(s *Service) {
		if codec != nil {
			s.codec = codec
		}
	}
}

// NewService opens a stateless service over the SQLite database at path.
//
// The database is created when it is missing, and the schema is migrated
// the way Open migrates it.
func NewService(path string, opts ...ServiceOption) (*Service, error) {
	s := &Service{
		codec: session.NewCodec(),
		now:   time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	db, err := Open(path)
	if err != nil {
		return nil, err
	}
	s.db = db
	return s, nil
}

// Close closes the service's database.
func (s *Service) Close() error { return s.db.Close() }

// clampTTL applies the service's lease bounds: a non-positive TTL is the
// default lease, and a TTL above MaxServiceLeaseTTL is the maximum.
func clampTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return session.DefaultLeaseTTL
	}
	if ttl > MaxServiceLeaseTTL {
		return MaxServiceLeaseTTL
	}
	return ttl
}

// Create stores a session's header and takes its lease in one immediate
// transaction.
//
// The header is the encoded session.created line stamped sequence 1, and
// it is stored verbatim. A header whose decoded sequence is not 1 is
// refused before any row is written. The lease is granted to the caller
// with a fresh token. A session that already exists fails with
// session_exists. A live lease a local create already took fails with
// session_locked. The create returns no takeover warning.
func (s *Service) Create(ctx context.Context, header []byte, ownerID string, pid int, host string, ttl time.Duration) (string, time.Time, string, error) {
	rec, err := s.codec.Decode(header)
	if err != nil {
		return "", time.Time{}, "", err
	}
	created, ok := rec.(*core.SessionCreatedRecord)
	if !ok {
		return "", time.Time{}, "", &session.Error{Code: session.CodeStoreError, Message: "the session header is not a session.created record"}
	}
	if created.Seq != 1 {
		return "", time.Time{}, "", &session.Error{Code: session.CodeStoreError, Message: fmt.Sprintf("the session header carries sequence %d, want 1", created.Seq)}
	}
	if created.SessionID == "" {
		return "", time.Time{}, "", &session.Error{Code: session.CodeStoreError, Message: "the session has no id"}
	}
	if err := session.CheckMode(session.Mode(created.Mode)); err != nil {
		return "", time.Time{}, "", err
	}
	if err := session.ValidateID(created.SessionID); err != nil {
		return "", time.Time{}, "", err
	}
	id := created.SessionID
	metadataJSON, err := json.Marshal(session.MetadataOfRecord(created))
	if err != nil {
		return "", time.Time{}, "", err
	}
	token, err := newLeaseToken()
	if err != nil {
		return "", time.Time{}, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, "", err
	}
	defer tx.Rollback()
	now := s.now()
	createdAt := now
	if created.CreatedAt != "" {
		if parsed, perr := time.Parse(time.RFC3339Nano, created.CreatedAt); perr == nil {
			createdAt = parsed
		}
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id).Scan(&exists); err != nil {
		return "", time.Time{}, "", err
	}
	if exists > 0 {
		return "", time.Time{}, "", &session.Error{Code: session.CodeSessionExists, Message: "the session already exists: " + id}
	}
	var existingExpires string
	err = tx.QueryRowContext(ctx, `SELECT expires_at FROM leases WHERE session_id = ?`, id).Scan(&existingExpires)
	if err == nil {
		exp, perr := time.Parse(time.RFC3339Nano, existingExpires)
		if perr != nil {
			return "", time.Time{}, "", perr
		}
		if now.Before(exp) {
			return "", time.Time{}, "", session.ErrSessionLocked
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, format, mode, created_at, updated_at, metadata_json) VALUES (?, ?, ?, ?, ?, ?)`,
		id, created.Format, created.Mode, createdAt.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), string(metadataJSON)); err != nil {
		return "", time.Time{}, "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, 1)`,
		id, created.Meta().Record, string(header), createdAt.Format(time.RFC3339Nano)); err != nil {
		return "", time.Time{}, "", err
	}
	expiresAt := now.Add(clampTTL(ttl))
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO leases (session_id, owner_id, pid, host, token, acquired_at, heartbeat_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, ownerID, pid, host, token,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), expiresAt.Format(time.RFC3339Nano)); err != nil {
		return "", time.Time{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return "", time.Time{}, "", err
	}
	return token, expiresAt, "", nil
}

// Acquire takes a session's lease when no live lease holds it.
//
// The acquire is one immediate transaction. A live lease refuses with
// ErrSessionLocked. An expired lease is replaced with the warning that
// names the previous owner and its expiry. A missing session fails with
// ErrSessionNotFound.
func (s *Service) Acquire(ctx context.Context, id, ownerID string, pid int, host string, ttl time.Duration) (string, time.Time, string, error) {
	if err := session.ValidateID(id); err != nil {
		return "", time.Time{}, "", err
	}
	token, err := newLeaseToken()
	if err != nil {
		return "", time.Time{}, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, "", err
	}
	defer tx.Rollback()
	now := s.now()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id).Scan(&exists); err != nil {
		return "", time.Time{}, "", err
	}
	if exists == 0 {
		return "", time.Time{}, "", session.ErrSessionNotFound
	}
	var warning string
	var existingOwner, existingExpires string
	err = tx.QueryRowContext(ctx, `SELECT owner_id, expires_at FROM leases WHERE session_id = ?`, id).Scan(&existingOwner, &existingExpires)
	if err == nil {
		exp, perr := time.Parse(time.RFC3339Nano, existingExpires)
		if perr != nil {
			return "", time.Time{}, "", perr
		}
		if now.Before(exp) {
			return "", time.Time{}, "", session.ErrSessionLocked
		}
		warning = session.LeaseTakeoverWarning(existingOwner, exp)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, "", err
	}
	expiresAt := now.Add(clampTTL(ttl))
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO leases (session_id, owner_id, pid, host, token, acquired_at, heartbeat_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, ownerID, pid, host, token,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), expiresAt.Format(time.RFC3339Nano)); err != nil {
		return "", time.Time{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return "", time.Time{}, "", err
	}
	return token, expiresAt, warning, nil
}

// Renew extends a live lease that carries token.
//
// The service clock is sampled after the write transaction begins. A
// missing lease, a replaced token, or an expired lease fails with
// ErrLeaseLost without changing the row; an expired lease is replaced
// only by acquisition.
func (s *Service) Renew(ctx context.Context, id, token string, ttl time.Duration) (time.Time, error) {
	if err := session.ValidateID(id); err != nil {
		return time.Time{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	now := s.now()
	live, err := leaseAuthorityInTx(ctx, tx, id, token, now)
	if err != nil {
		return time.Time{}, err
	}
	if !live {
		return time.Time{}, session.ErrLeaseLost
	}
	expiresAt := now.Add(clampTTL(ttl))
	if _, err := tx.ExecContext(ctx, `UPDATE leases SET heartbeat_at = ?, expires_at = ? WHERE session_id = ? AND token = ?`,
		now.Format(time.RFC3339Nano), expiresAt.Format(time.RFC3339Nano), id, token); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return expiresAt, nil
}

// Release gives up the lease that carries token.
//
// A missing lease or a foreign token is a no-op success: a stale owner
// never touches a new acquisition's lease.
func (s *Service) Release(ctx context.Context, id, token string) error {
	if err := session.ValidateID(id); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var storedToken string
	err = tx.QueryRowContext(ctx, `SELECT token FROM leases WHERE session_id = ?`, id).Scan(&storedToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if storedToken != token {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM leases WHERE session_id = ? AND token = ?`, id, token); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// AppendBatch appends an ordered batch of encoded record lines under one
// live lease, idempotently by batch id.
//
// The live-authority check, the batch's identity and dedupe, the sequence
// contiguity, and every insert run in one immediate transaction. The
// authority check requires token equality and an unexpired lease. The
// clock is sampled after the transaction begins.
//
// Every line is decoded with the service codec. A line whose record name
// the codec knows but whose body does not decode refuses the whole batch
// and writes nothing. A line whose record name the codec does not know is
// stored byte for byte.
//
// A retry of the same batch id succeeds only when its first sequence and
// record count agree with the committed batch. Every encoded line's bytes
// must agree with the committed batch. The retry then returns the stored
// next sequence without writing. Any difference returns a store error and
// writes nothing. A new batch that does not continue the session's
// sequence returns a store error and writes nothing. The reply's next
// sequence is the one after the batch's last record.
func (s *Service) AppendBatch(ctx context.Context, id, token, batchID string, firstSeq int64, lines [][]byte) (int64, error) {
	if err := session.ValidateID(id); err != nil {
		return 0, err
	}
	if batchID == "" || len(lines) == 0 || firstSeq < 1 {
		return 0, &session.Error{Code: session.CodeStoreError, Message: "the append batch is incomplete"}
	}
	if int64(len(lines))-1 > math.MaxInt64-firstSeq {
		return 0, &session.Error{Code: session.CodeStoreError, Message: "the append batch's sequence overflows"}
	}
	type lineMeta struct {
		Seq    int64  `json:"seq"`
		TS     string `json:"ts"`
		Record string `json:"record"`
	}
	metas := make([]lineMeta, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal(line, &metas[i]); err != nil {
			return 0, &session.Error{Code: session.CodeStoreError, Message: "the batch holds a line that is not a record", Err: err}
		}
		if metas[i].Record == "" {
			return 0, &session.Error{Code: session.CodeStoreError, Message: "the batch holds a line with no record name"}
		}
		if want := firstSeq + int64(i); metas[i].Seq != want {
			return 0, &session.Error{Code: session.CodeStoreError, Message: fmt.Sprintf("the batch's sequence %d does not continue %d", metas[i].Seq, want)}
		}
		if _, err := s.codec.Decode(line); err != nil {
			if code, ok := session.CodeOf(err); !ok || code != session.CodeCodecMismatch {
				return 0, &session.Error{Code: session.CodeStoreError, Message: "the batch holds a line that does not decode: " + metas[i].Record, Err: err}
			}
		}
	}
	lastSeq := firstSeq + int64(len(lines)) - 1
	runWriteHook()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.now()
	high, err := checkWriteAuthority(ctx, tx, id, token, now)
	if err != nil {
		return 0, err
	}
	var storedFirst, storedLast int64
	err = tx.QueryRowContext(ctx, `SELECT first_seq, last_seq FROM batches WHERE session_id = ? AND batch_id = ?`, id, batchID).Scan(&storedFirst, &storedLast)
	if err == nil {
		return s.replayBatch(ctx, tx, id, batchID, firstSeq, storedFirst, storedLast, lines)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if firstSeq != high+1 {
		return 0, &session.Error{Code: session.CodeStoreError, Message: fmt.Sprintf("the batch does not continue the session sequence: first_seq %d, want %d", firstSeq, high+1)}
	}
	for i, line := range lines {
		seq := firstSeq + int64(i)
		createdAt := metas[i].TS
		if createdAt == "" {
			createdAt = now.Format(time.RFC3339Nano)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO records (session_id, type, payload, created_at, session_seq) VALUES (?, ?, ?, ?, ?)`,
			id, metas[i].Record, string(line), createdAt, seq); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO batches (session_id, batch_id, first_seq, last_seq, created_at) VALUES (?, ?, ?, ?, ?)`,
		id, batchID, firstSeq, lastSeq, now.Format(time.RFC3339Nano)); err != nil {
		return 0, err
	}
	updatedAt := metas[len(metas)-1].TS
	if updatedAt == "" {
		updatedAt = now.Format(time.RFC3339Nano)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, updatedAt, id); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return lastSeq + 1, nil
}

// replayBatch answers a retried batch id. The stored batch must have the
// same first sequence, count and ordered payload bytes as the retry. It
// replies with the stored next sequence.
func (s *Service) replayBatch(ctx context.Context, tx *sql.Tx, id, batchID string, firstSeq int64, storedFirst, storedLast int64, lines [][]byte) (int64, error) {
	conflict := &session.Error{Code: session.CodeStoreError, Message: "the batch conflicts with the committed batch: " + batchID}
	if storedFirst != firstSeq || storedLast-firstSeq+1 != int64(len(lines)) {
		return 0, conflict
	}
	rows, err := tx.QueryContext(ctx, `SELECT payload FROM records WHERE session_id = ? AND session_seq >= ? AND session_seq <= ? ORDER BY session_seq`, id, firstSeq, storedLast)
	if err != nil {
		return 0, err
	}
	var stored [][]byte
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			rows.Close()
			return 0, err
		}
		stored = append(stored, payload)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(stored) != len(lines) {
		return 0, conflict
	}
	for i := range lines {
		if !bytes.Equal(stored[i], lines[i]) {
			return 0, conflict
		}
	}
	return storedLast + 1, nil
}

// ReadRecordsFrom returns the stored payloads from fromSeq onward, in
// session order. fromSeq <= 1 returns every record including the header.
//
// The payloads are the encoded lines as they were stored, byte for byte.
func (s *Service) ReadRecordsFrom(ctx context.Context, id string, fromSeq int64) ([][]byte, error) {
	if err := session.ValidateID(id); err != nil {
		return nil, err
	}
	if fromSeq < 1 {
		fromSeq = 1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM records WHERE session_id = ? AND session_seq >= ? ORDER BY session_seq`, id, fromSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		out = append(out, payload)
	}
	return out, rows.Err()
}

// Metadata returns a session's header without taking authority.
func (s *Service) Metadata(ctx context.Context, id string) (session.Metadata, error) {
	return metadataOf(ctx, s.db, id)
}

// List returns the summaries of the sessions in the store.
func (s *Service) List(ctx context.Context) ([]session.Listing, error) {
	return listSessions(ctx, s.db, s.codec, s.now)
}

// Prune deletes the sessions a policy marks.
//
// The policy's clock decides retention; the service clock decides lease
// liveness, and each deletion rechecks it inside the transaction that
// deletes. That transaction also skips a session discarded and
// recreated, or one that gained a record, after selection. There are no
// temporary files in the database, so Removed stays nil.
func (s *Service) Prune(ctx context.Context, policy session.Policy) (*session.PruneResult, error) {
	return pruneSessions(ctx, s.db, s.codec, s.now, policy)
}

// Fork copies a session's settled prefix into a new session.
func (s *Service) Fork(ctx context.Context, id string, atSeq int64, build core.BuildInfo) (session.Metadata, error) {
	return forkSession(ctx, s.db, s.codec, s.now, id, atSeq, build)
}

// Discard deletes a session unless a live lease holds it.
func (s *Service) Discard(ctx context.Context, id string) error {
	if err := session.ValidateID(id); err != nil {
		return err
	}
	return discardSession(ctx, s.db, s.now, id)
}
