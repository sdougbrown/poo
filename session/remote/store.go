// Package remote is the client session.Store that talks to a remote
// session store service over HTTP(S).
//
// The store holds one session open at a time. A session's lease is
// driven by the client: a heartbeat renews it. The service fences every
// append and renewal against the current token and an unexpired lease.
// An append is idempotent by its batch id, so a lost response is
// retried without duplicating the batch. The store keeps no directory
// and never opens a local store: a missing or unreachable service is a
// store error, never a fallback.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// The store the package ships.
var _ session.Store = (*Store)(nil)

// The store watches its lease's loss the way a session's store does.
var _ core.LeaseLostWatch = (*Store)(nil)

const (
	// defaultRetryAttempts is the total number of sends an ambiguous
	// append makes when the retry policy names none.
	defaultRetryAttempts = 5
	// defaultRetryDelay is the first wait between ambiguous append
	// attempts. Each later wait doubles, up to maxRetryDelay.
	defaultRetryDelay = 50 * time.Millisecond
	// maxRetryDelay bounds one wait between append attempts.
	maxRetryDelay = 2 * time.Second
	// defaultRequestTimeout bounds one request the store sends.
	defaultRequestTimeout = 30 * time.Second
	// defaultReleaseTimeout bounds the release request a lease sends.
	defaultReleaseTimeout = 10 * time.Second
)

// RetryPolicy bounds the retries of an append whose outcome is
// ambiguous: a lost response, a truncated body, a malformed success
// envelope or an untyped 5xx.
type RetryPolicy struct {
	// Attempts is the total number of sends, including the first. A
	// non-positive count uses the default of 5.
	Attempts int
	// Delay is the first wait between attempts; each later wait doubles,
	// up to 2s. Zero waits not at all.
	Delay time.Duration
}

// Store is the remote session store client.
//
// It implements session.Store, core.LeaseLostWatch and the native fork
// and discard seam. It does not keep sessions in a directory: StoreDir
// answers the empty string for it.
type Store struct {
	// base is the service URL: scheme, host and optional path prefix.
	base *url.URL
	// basePath is the escaped path prefix the service lives under.
	basePath string
	// token is the bearer token every request carries.
	token string
	// client executes requests. It never follows redirects.
	client *http.Client
	// codec reads and writes the records.
	codec session.Codec
	// recovery is what a load reads to recover a session and to say
	// what changed since it was written.
	recovery session.Recovery
	// lease is how the store requests and renews leases.
	lease session.LeaseOptions
	// retry bounds an ambiguous append's retries.
	retry RetryPolicy
	// requestTimeout bounds one request the store sends.
	requestTimeout time.Duration
	// releaseTimeout bounds a lease's release request.
	releaseTimeout time.Duration
	// mu guards open.
	mu sync.Mutex
	// open is the session the store has open, if any.
	open *openSession
	// appendSem serializes appends, flushes and recovery writes with the
	// operations that close or replace the open session.
	appendSem chan struct{}
	// newTicker and newTimer are the lease's time seams. Production uses
	// time's; a test injects manual ones driven by its clock.
	newTicker func(time.Duration) leaseTicker
	newTimer  func(now func() time.Time, deadline time.Time) leaseTimer
}

// openSession is a session the store has open.
type openSession struct {
	// id identifies the session.
	id string
	// lease is the session's authority: renewed by its heartbeat and
	// held until the store releases it.
	lease *remoteLease
	// tools are the tool classes the session was created with, by
	// name.
	tools map[string]core.ToolKind
	// nextSeq is the sequence the session's next record is stamped
	// with.
	nextSeq int64
	// syncs counts the durable records the open session appended.
	syncs int
	// unresolved is set once an append's commit status is unknown. The
	// session is unusable for further writes until it is loaded again.
	unresolved error
}

// authority is a session's acquired lease: the fenced append and read
// capability a caller holds without running recovery. It is the
// authority-only operation a caller that must write or read a session
// without resolving pending work takes.
type authority struct {
	store *Store
	id    string
	lease *remoteLease
}

// release gives the authority up.
func (a *authority) release() error { return a.lease.Release() }

// appendLine appends one encoded record line as one batch at firstSeq
// through the fenced, idempotent append path. It returns the sequence
// the session continues at.
func (a *authority) appendLine(ctx context.Context, firstSeq int64, line []byte) (int64, error) {
	return a.store.appendBatch(ctx, a.id, a.lease, firstSeq, line)
}

// readLines reads the session's stored lines from fromSeq onward.
func (a *authority) readLines(ctx context.Context, fromSeq int64) ([][]byte, error) {
	return a.store.readLines(ctx, a.id, fromSeq)
}

// Option configures a Store.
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
// The default is time.Now. A lease whose options name no clock uses it
// too.
func WithClock(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.recovery.Now = now
		}
	}
}

// WithBuild names the binary that owns the store.
//
// A session written by another build is loaded with a warning.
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
// The default is the interrupt policy.
func WithRecoveryPolicy(policy session.RecoveryPolicy) Option {
	return func(s *Store) {
		if policy != nil {
			s.recovery.Policy = policy
		}
	}
}

// WithDurableOptions sets how a durable session's continuation is
// planned.
func WithDurableOptions(opts session.DurableOptions) Option {
	return func(s *Store) { s.recovery.Durable = opts }
}

// WithLeaseOptions sets the lease options the store opens sessions
// with.
//
// The defaults are the default TTL, a heartbeat at a third of the
// effective TTL, the process's id, and the store's clock.
func WithLeaseOptions(opts session.LeaseOptions) Option {
	return func(s *Store) { s.lease = opts }
}

// WithHTTPClient sets the HTTP client whose transport the store uses.
//
// The store builds its own client over that transport, so a redirect is
// never followed, whatever the client's own policy says.
func WithHTTPClient(client *http.Client) Option {
	return func(s *Store) { s.client = client }
}

// WithRetryPolicy sets the retry policy of an ambiguous append.
//
// The default is 5 attempts with a 50ms first wait; a zero Delay waits
// not at all.
func WithRetryPolicy(policy RetryPolicy) Option {
	return func(s *Store) { s.retry = policy }
}

// WithRequestTimeout bounds one request the store sends, including the
// heartbeat's renewal.
//
// The default is 30s. A non-positive timeout is ignored.
func WithRequestTimeout(d time.Duration) Option {
	return func(s *Store) {
		if d > 0 {
			s.requestTimeout = d
		}
	}
}

// WithReleaseTimeout bounds the release request a lease sends.
//
// The default is 10s. A non-positive timeout is ignored.
func WithReleaseTimeout(d time.Duration) Option {
	return func(s *Store) {
		if d > 0 {
			s.releaseTimeout = d
		}
	}
}

// New returns a store client for the remote service at rawURL that
// authenticates with token.
//
// The URL must be http or https with a host, no userinfo, query or
// fragment, and HTTPS off loopback. A missing token or invalid URL is a
// store error returned before any request. There is no fallback to a
// local store.
func New(rawURL, token string, opts ...Option) (*Store, error) {
	s := &Store{
		codec:          session.NewCodec(),
		recovery:       session.Recovery{Now: time.Now},
		lease:          session.LeaseOptions{TTL: session.DefaultLeaseTTL},
		retry:          RetryPolicy{Attempts: defaultRetryAttempts, Delay: defaultRetryDelay},
		requestTimeout: defaultRequestTimeout,
		releaseTimeout: defaultReleaseTimeout,
		appendSem:      make(chan struct{}, 1),
		newTicker:      defaultTicker,
		newTimer:       defaultArmTimer,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if strings.TrimSpace(token) == "" {
		return nil, &session.Error{Code: session.CodeStoreError, Message: "the remote store needs a bearer token"}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &session.Error{Code: session.CodeStoreError, Message: "the remote store URL is not valid"}
	}
	if err := validateURL(u); err != nil {
		return nil, err
	}
	if s.lease.TTL <= 0 {
		s.lease.TTL = session.DefaultLeaseTTL
	}
	var transport http.RoundTripper
	if s.client != nil {
		transport = s.client.Transport
	}
	if transport == nil {
		transport = http.DefaultClient.Transport
	}
	s.base = u
	s.basePath = strings.TrimRight(u.EscapedPath(), "/")
	s.token = token
	s.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return s, nil
}

// validateURL checks a remote service URL.
func validateURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store URL must use http or https"}
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store URL has no host"}
	}
	if u.User != nil {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store URL must not carry credentials"}
	}
	if u.RawQuery != "" || u.ForceQuery {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store URL must not carry a query"}
	}
	if u.Fragment != "" {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store URL must not carry a fragment"}
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store requires https for a non-loopback host"}
	}
	return nil
}

// isLoopbackHost reports whether host names the local machine.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// now returns the store's clock.
func (s *Store) now() time.Time { return s.recovery.Now() }

// leaseNow returns the lease clock's current time: LeaseOptions.Now when
// it is set, otherwise the store clock.
func (s *Store) leaseNow() time.Time {
	if s.lease.Now != nil {
		return s.lease.Now()
	}
	return s.now()
}

// validateGrant checks a create or acquire lease grant and returns its
// effective TTL. A grant without a token, or with an effective TTL that
// is not positive or exceeds the service maximum, is refused.
func validateGrant(grant remotewire.LeaseGrant) (time.Duration, error) {
	if grant.Token == "" {
		return 0, &session.Error{Code: session.CodeStoreError, Message: "the remote store granted no lease token"}
	}
	ttl := grant.TTL()
	if !validEffectiveTTL(ttl) {
		return 0, &session.Error{Code: session.CodeStoreError, Message: "the remote store granted an invalid lease TTL"}
	}
	return ttl, nil
}

// releaseGrant releases a lease token the store refuses to adopt.
func (s *Store) releaseGrant(id, token string) {
	if token == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.releaseTimeout)
	defer cancel()
	_ = s.releaseLease(ctx, id, token)
}

// leaseFields returns the owner and requested TTL a create or acquire
// request carries.
func (s *Store) leaseFields() remotewire.LeaseFields {
	owner := s.lease.OwnerID
	if owner == "" {
		owner = strconv.Itoa(os.Getpid())
	}
	host, _ := os.Hostname()
	ttl := s.lease.TTL
	if ttl <= 0 {
		ttl = session.DefaultLeaseTTL
	}
	fields := remotewire.LeaseFields{OwnerID: owner, PID: os.Getpid(), Host: host}
	fields.SetTTL(ttl)
	return fields
}

// lockAppend takes the append semaphore, honoring ctx. A cancellation is
// checked before waiting and again after the semaphore is won, so a
// canceled caller never starts a lifecycle change.
func (s *Store) lockAppend(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.appendSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.appendSem
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unlockAppend gives the append semaphore up.
func (s *Store) unlockAppend() { <-s.appendSem }

// closeOpen releases the open session, if there is one. The caller
// holds the append semaphore.
func (s *Store) closeOpen() error {
	s.mu.Lock()
	open := s.open
	s.open = nil
	s.mu.Unlock()
	if open == nil {
		return nil
	}
	return open.lease.Release()
}

// Create starts a session in the remote store and makes it the store's
// open session.
//
// The header is encoded once, stamped sequence 1, and sent with the
// first lease request. The store takes no other authority first: the
// service creates the session and grants its lease atomically.
func (s *Store) Create(ctx context.Context, created *core.SessionCreatedRecord) (string, error) {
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
	if err := session.ValidateID(id); err != nil {
		return "", err
	}
	if created.Format == "" {
		created.Format = s.codec.Version()
	}
	nowT := s.now()
	if created.CreatedAt == "" {
		created.CreatedAt = nowT.UTC().Format(time.RFC3339Nano)
	}
	if err := s.lockAppend(ctx); err != nil {
		return "", err
	}
	defer s.unlockAppend()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := s.closeOpen(); err != nil {
		return "", err
	}
	core.Stamp(created, 1, nowT)
	line, err := s.codec.Encode(created)
	if err != nil {
		return "", err
	}
	req := remotewire.CreateRequest{LeaseFields: s.leaseFields(), Header: line}
	start := s.leaseNow()
	reqCtx, cancel := s.requestContext(ctx, nil)
	var grant remotewire.LeaseGrant
	err = s.call(reqCtx, remotewire.MethodCreate, remotewire.SessionsPath, nil, req, &grant)
	cancel()
	if err != nil {
		return "", err
	}
	ttl, err := validateGrant(grant)
	if err != nil {
		s.releaseGrant(id, grant.Token)
		return "", err
	}
	lease := newRemoteLease(s, id, grant.Token, grant.Warning, start, ttl, s.lease)
	if err := lease.CheckHeld(); err != nil {
		_ = lease.abandon()
		return "", err
	}
	s.mu.Lock()
	s.open = &openSession{
		id:      id,
		lease:   lease,
		tools:   toolClasses(created.Tools),
		nextSeq: 2,
	}
	s.mu.Unlock()
	return id, nil
}

// Metadata returns the header of a session the store has not opened.
//
// The read takes no authority.
func (s *Store) Metadata(ctx context.Context, id string) (session.Metadata, error) {
	if err := session.ValidateID(id); err != nil {
		return session.Metadata{}, err
	}
	return s.fetchMetadata(ctx, id)
}

// fetchMetadata reads a session's header.
func (s *Store) fetchMetadata(ctx context.Context, id string) (session.Metadata, error) {
	reqCtx, cancel := s.requestContext(ctx, nil)
	defer cancel()
	var resp remotewire.MetadataResponse
	if err := s.call(reqCtx, remotewire.MethodMetadata, remotewire.SessionPath(id, ""), nil, nil, &resp); err != nil {
		return session.Metadata{}, err
	}
	if resp.Metadata.SessionID != id {
		return session.Metadata{}, &session.Error{
			Code:    session.CodeStoreError,
			Message: fmt.Sprintf("the remote store returned metadata for session %q, want %q", resp.Metadata.SessionID, id),
		}
	}
	return resp.Metadata, nil
}

// takeAuthority acquires a session's lease without reading or
// recovering the session: the authority-only operation. The caller
// releases the authority when it is done, or publishes it as the store's
// open session.
func (s *Store) takeAuthority(ctx context.Context, id string) (*authority, error) {
	if err := session.ValidateID(id); err != nil {
		return nil, err
	}
	req := remotewire.AcquireRequest{LeaseFields: s.leaseFields()}
	start := s.leaseNow()
	reqCtx, cancel := s.requestContext(ctx, nil)
	var grant remotewire.LeaseGrant
	err := s.call(reqCtx, remotewire.MethodAcquire, remotewire.SessionPath(id, remotewire.LeaseSuffix), nil, req, &grant)
	cancel()
	if err != nil {
		return nil, err
	}
	ttl, err := validateGrant(grant)
	if err != nil {
		s.releaseGrant(id, grant.Token)
		return nil, err
	}
	return &authority{
		store: s,
		id:    id,
		lease: newRemoteLease(s, id, grant.Token, grant.Warning, start, ttl, s.lease),
	}, nil
}

// Load takes a session's lease, reads its records, recovers the session
// and makes it the store's open session.
//
// A session another worker holds is refused with session_locked. An
// expired lease is taken over, and the takeover warning is carried in
// Loaded.Warnings. A failure after the lease is taken releases it before
// the failure is returned.
func (s *Store) Load(ctx context.Context, id string) (*session.Loaded, error) {
	if err := session.ValidateID(id); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.lockAppend(ctx); err != nil {
		return nil, err
	}
	defer s.unlockAppend()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.closeOpen(); err != nil {
		return nil, err
	}
	auth, err := s.takeAuthority(ctx, id)
	if err != nil {
		return nil, err
	}
	loaded, nextSeq, meta, err := s.loadLocked(ctx, auth)
	if err != nil {
		_ = auth.release()
		return nil, err
	}
	// The lease must still be held when the loaded session is published.
	if err := auth.lease.CheckHeld(); err != nil {
		_ = auth.release()
		return nil, err
	}
	s.mu.Lock()
	s.open = &openSession{
		id:      id,
		lease:   auth.lease,
		tools:   toolClasses(meta.Tools),
		nextSeq: nextSeq,
	}
	s.mu.Unlock()
	return loaded, nil
}

// Pending returns the operations a session has not resolved.
//
// The pending operations are computed from the records the service
// returns, with the shared session.PendingOf.
func (s *Store) Pending(ctx context.Context, id string) (*session.Pending, error) {
	if err := session.ValidateID(id); err != nil {
		return nil, err
	}
	lines, err := s.readLines(ctx, id, 1)
	if err != nil {
		return nil, err
	}
	recs, err := s.decodeLines(lines)
	if err != nil {
		return nil, err
	}
	return session.PendingOf(id, recs), nil
}

// List returns the summaries of the sessions in the store.
func (s *Store) List(ctx context.Context) ([]session.Listing, error) {
	reqCtx, cancel := s.requestContext(ctx, nil)
	defer cancel()
	var resp remotewire.ListResponse
	if err := s.call(reqCtx, remotewire.MethodList, remotewire.SessionsPath, nil, nil, &resp, "sessions"); err != nil {
		return nil, err
	}
	return resp.Sessions, nil
}

// Prune deletes the sessions a policy marks.
//
// A policy with neither an age nor a count fails with ErrNoPolicy before
// any request. The service clock decides retention and lease liveness:
// a caller-set Policy.Now is not sent.
func (s *Store) Prune(ctx context.Context, policy session.Policy) (*session.PruneResult, error) {
	if policy.MaxAge <= 0 && policy.Keep <= 0 {
		return nil, session.ErrNoPolicy
	}
	req := remotewire.PruneRequestFromPolicy(policy)
	reqCtx, cancel := s.requestContext(ctx, nil)
	defer cancel()
	var resp remotewire.PruneResponse
	if err := s.call(reqCtx, remotewire.MethodPrune, remotewire.PrunePath, nil, req, &resp, "deleted", "skipped", "removed"); err != nil {
		return nil, err
	}
	return &session.PruneResult{
		Deleted: resp.Deleted,
		Skipped: resp.Skipped,
		Removed: resp.Removed,
	}, nil
}

// Fork copies a session's settled prefix into a new session at the
// service.
func (s *Store) Fork(ctx context.Context, id string, atSeq int64, build core.BuildInfo) (session.Metadata, error) {
	if err := session.ValidateID(id); err != nil {
		return session.Metadata{}, err
	}
	req := remotewire.ForkRequest{AtSeq: atSeq, Build: build}
	reqCtx, cancel := s.requestContext(ctx, nil)
	defer cancel()
	var resp remotewire.ForkResponse
	if err := s.call(reqCtx, remotewire.MethodFork, remotewire.SessionPath(id, remotewire.ForkSuffix), nil, req, &resp); err != nil {
		return session.Metadata{}, err
	}
	if err := validateForkIdentity(resp.Metadata, id); err != nil {
		return session.Metadata{}, err
	}
	return resp.Metadata, nil
}

// validateForkIdentity checks that a fork response names a valid session
// other than the session it forked from.
func validateForkIdentity(meta session.Metadata, sourceID string) error {
	if meta.SessionID == "" || meta.SessionID == sourceID {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store returned no new session identity for the fork"}
	}
	if err := session.ValidateID(meta.SessionID); err != nil {
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store returned an invalid session identity for the fork"}
	}
	return nil
}

// Discard deletes a session unless a live lease holds it.
func (s *Store) Discard(ctx context.Context, id string) error {
	if err := session.ValidateID(id); err != nil {
		return err
	}
	reqCtx, cancel := s.requestContext(ctx, nil)
	defer cancel()
	return s.call(reqCtx, remotewire.MethodDiscard, remotewire.SessionPath(id, remotewire.DiscardSuffix), nil, nil, nil)
}

// Append writes one record to the open session.
//
// The record is stamped with the next sequence and the store clock, and
// encoded once. The batch is sent under the open lease with a batch id
// generated once per append. An ambiguous failure is retried with the
// same batch id and sequence, so the service neither duplicates nor
// drops it. The lease is checked immediately before the send and
// immediately after the service acknowledges the batch. A record that
// must survive a crash is durable once Append returns nil: the service
// commits before it answers.
func (s *Store) Append(ctx context.Context, rec core.Record) error {
	if err := s.lockAppend(ctx); err != nil {
		return err
	}
	defer s.unlockAppend()

	s.mu.Lock()
	open := s.open
	if open == nil {
		s.mu.Unlock()
		return &session.Error{Code: session.CodeStoreError, Message: "the store has no open session"}
	}
	if open.unresolved != nil {
		err := open.unresolved
		s.mu.Unlock()
		return err
	}
	lease := open.lease
	if err := lease.CheckHeld(); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	nextSeq := open.nextSeq
	at := s.now()
	core.Stamp(rec, nextSeq, at)
	line, err := s.codec.Encode(rec)
	durable := session.NeedsSync(rec, open.tools)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	newNext, err := s.appendBatch(ctx, open.id, lease, nextSeq, line)
	if err != nil {
		var uc *unresolvedCommit
		if errors.As(err, &uc) {
			se := uc.storeError()
			s.mu.Lock()
			open.unresolved = se
			s.mu.Unlock()
			// The commit status is unknown: notify the lease's watchers
			// that the authority is fenced, stop renewing and release the
			// lease conditionally with its own bounded context. A fresh
			// load can then reconcile the records.
			_ = lease.abandon()
			return se
		}
		return err
	}
	s.mu.Lock()
	open.nextSeq = newNext
	if durable {
		open.syncs++
	}
	s.mu.Unlock()
	return nil
}

// unresolvedCommit reports that an append's outcome is unknown: the
// batch may have committed. The session must be loaded again to
// reconcile its records before any further write.
type unresolvedCommit struct {
	err error
}

// Error returns the failure's message.
func (e *unresolvedCommit) Error() string {
	if e.err == nil {
		return "the append's outcome is unknown"
	}
	return "the append's outcome is unknown: " + e.err.Error()
}

// Unwrap returns the failure underneath.
func (e *unresolvedCommit) Unwrap() error { return e.err }

// storeError returns the store error an unresolved commit reports.
func (e *unresolvedCommit) storeError() *session.Error {
	return &session.Error{
		Code:    session.CodeStoreError,
		Message: "the append's outcome is unknown; load the session again to reconcile its records",
		Err:     e.err,
	}
}

// appendBatch sends one encoded record line as one batch, retrying an
// ambiguous failure with the same batch id and sequence. It returns the
// sequence the session continues at.
func (s *Store) appendBatch(ctx context.Context, id string, lease *remoteLease, firstSeq int64, line []byte) (int64, error) {
	batchID, err := newBatchID()
	if err != nil {
		return 0, err
	}
	req := remotewire.AppendRequest{
		Token:    lease.token,
		BatchID:  batchID,
		FirstSeq: firstSeq,
		Records:  [][]byte{line},
	}
	body, err := json.Marshal(req)
	if err != nil {
		return 0, &session.Error{Code: session.CodeStoreError, Message: "encoding the append batch", Err: err}
	}
	path := remotewire.SessionPath(id, remotewire.AppendSuffix)
	attempts := s.retry.Attempts
	if attempts < 1 {
		attempts = defaultRetryAttempts
	}
	var last error
	ambiguous := false
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			if err := s.waitRetry(ctx, lease, attempt-1); err != nil {
				if errors.Is(err, session.ErrLeaseLost) {
					return 0, err
				}
				return 0, &unresolvedCommit{err: err}
			}
		}
		if err := ctx.Err(); err != nil {
			if attempt == 1 {
				return 0, err
			}
			return 0, &unresolvedCommit{err: err}
		}
		if err := lease.CheckHeld(); err != nil {
			return 0, err
		}
		reqCtx, cancel := s.requestContext(ctx, lease)
		var resp remotewire.AppendResponse
		attemptErr := s.do(reqCtx, remotewire.MethodAppend, path, nil, body, &resp)
		cancel()
		switch {
		case attemptErr == nil:
			if lease.isLost() {
				return 0, session.ErrLeaseLost
			}
			if resp.NextSeq != firstSeq+1 {
				last = &ambiguousError{err: fmt.Errorf("the remote store answered next_seq %d for a record at %d", resp.NextSeq, firstSeq)}
				ambiguous = true
			} else if err := lease.CheckHeld(); err != nil {
				return 0, err
			} else {
				return resp.NextSeq, nil
			}
		case isAmbiguous(attemptErr):
			if err := lease.CheckHeld(); err != nil {
				return 0, err
			}
			last = attemptErr
			ambiguous = true
		default:
			var typed *session.Error
			if errors.As(attemptErr, &typed) {
				if errors.Is(typed, session.ErrLeaseLost) {
					lease.markLost()
					return 0, typed
				}
				if ambiguous {
					// An earlier attempt may have committed; a later
					// refusal cannot resolve it, so the batch stays
					// unresolved.
					return 0, &unresolvedCommit{err: typed}
				}
				return 0, typed
			}
			return 0, attemptErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, &unresolvedCommit{err: ctxErr}
		}
		if lease.isLost() {
			return 0, session.ErrLeaseLost
		}
	}
	return 0, &unresolvedCommit{err: last}
}

// waitRetry waits between two append attempts. The wait is the retry
// policy's delay, cancelled by ctx or a lost lease.
func (s *Store) waitRetry(ctx context.Context, lease *remoteLease, attempt int) error {
	if err := lease.CheckHeld(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	delay := s.retryDelay(attempt)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-lease.lost:
		return session.ErrLeaseLost
	case <-timer.C:
		return nil
	}
}

// retryDelay returns the wait before the next attempt, doubling the
// policy's delay and capping it at maxRetryDelay.
func (s *Store) retryDelay(attempt int) time.Duration {
	delay := s.retry.Delay
	if delay <= 0 {
		return 0
	}
	for i := 1; i < attempt; i++ {
		if delay >= maxRetryDelay {
			return maxRetryDelay
		}
		delay *= 2
	}
	if delay > maxRetryDelay {
		return maxRetryDelay
	}
	return delay
}

// Flush reports the open session's durability and lease state.
//
// Every append is committed and acknowledged synchronously, so there is
// nothing buffered to push. Flush returns the lost lease, the unresolved
// commit error, or the context's error; it takes no network action.
func (s *Store) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.lockAppend(ctx); err != nil {
		return err
	}
	defer s.unlockAppend()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return nil
	}
	if s.open.unresolved != nil {
		return s.open.unresolved
	}
	if err := s.open.lease.CheckHeld(); err != nil {
		return err
	}
	return ctx.Err()
}

// ReadRecords reads the open session's records back, oldest first.
func (s *Store) ReadRecords(ctx context.Context) ([]core.Record, error) {
	s.mu.Lock()
	open := s.open
	s.mu.Unlock()
	if open == nil {
		return nil, &session.Error{Code: session.CodeStoreError, Message: "the store has no open session"}
	}
	if err := ctx.Err(); err != nil {
		return nil, &session.Error{Code: session.CodeStoreError, Message: "reading the retained chain", Err: err}
	}
	lines, err := s.readLines(ctx, open.id, 1)
	if err != nil {
		return nil, err
	}
	return s.decodeLines(lines)
}

// LeaseLost is the channel that closes when the open session's lease is
// lost, and nil when no session is open.
func (s *Store) LeaseLost() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return nil
	}
	return s.open.lease.LeaseLost()
}

// Close releases the open session's lease. It is safe to call twice.
func (s *Store) Close() error {
	if err := s.lockAppend(context.Background()); err != nil {
		return err
	}
	defer s.unlockAppend()
	return s.closeOpen()
}

// requestContext derives one request's context: the caller's context,
// bounded by the request timeout and cancelled when lease is lost.
func (s *Store) requestContext(caller context.Context, lease *remoteLease) (context.Context, context.CancelFunc) {
	if caller == nil {
		caller = context.Background()
	}
	ctx := caller
	var mergeCancel context.CancelFunc
	if lease != nil {
		var cancel context.CancelFunc
		ctx, cancel = mergeCancelFunc(ctx, lease.ctx)
		mergeCancel = cancel
	}
	var timeoutCancel context.CancelFunc
	if s.requestTimeout > 0 {
		ctx, timeoutCancel = context.WithTimeout(ctx, s.requestTimeout)
	} else {
		ctx, timeoutCancel = context.WithCancel(ctx)
	}
	return ctx, func() {
		timeoutCancel()
		if mergeCancel != nil {
			mergeCancel()
		}
	}
}

// mergeCancelFunc returns a context that is canceled when either parent
// is.
func mergeCancelFunc(parent, other context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(other, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// renewLease requests one lease renewal.
func (s *Store) renewLease(ctx context.Context, id, token string, ttl time.Duration) (remotewire.RenewResponse, error) {
	req := remotewire.RenewRequest{Token: token}
	req.SetTTL(ttl)
	body, err := json.Marshal(req)
	if err != nil {
		return remotewire.RenewResponse{}, &session.Error{Code: session.CodeStoreError, Message: "encoding the lease renewal", Err: err}
	}
	var resp remotewire.RenewResponse
	if err := s.do(ctx, remotewire.MethodRenew, remotewire.SessionPath(id, remotewire.RenewSuffix), nil, body, &resp); err != nil {
		if amb, ok := err.(*ambiguousError); ok {
			return remotewire.RenewResponse{}, &session.Error{Code: session.CodeStoreError, Message: "renewing the lease", Err: amb.err}
		}
		return remotewire.RenewResponse{}, err
	}
	return resp, nil
}

// releaseLease requests one lease release.
func (s *Store) releaseLease(ctx context.Context, id, token string) error {
	body, err := json.Marshal(remotewire.ReleaseRequest{Token: token})
	if err != nil {
		return &session.Error{Code: session.CodeStoreError, Message: "encoding the lease release", Err: err}
	}
	if err := s.do(ctx, remotewire.MethodRelease, remotewire.SessionPath(id, remotewire.ReleaseSuffix), nil, body, nil); err != nil {
		if amb, ok := err.(*ambiguousError); ok {
			return &session.Error{Code: session.CodeStoreError, Message: "releasing the lease", Err: amb.err}
		}
		return err
	}
	return nil
}

// readLines reads a session's stored record lines from fromSeq onward.
func (s *Store) readLines(ctx context.Context, id string, fromSeq int64) ([][]byte, error) {
	reqCtx, cancel := s.requestContext(ctx, nil)
	defer cancel()
	var resp remotewire.RecordsResponse
	if err := s.call(reqCtx, remotewire.MethodRecords, remotewire.SessionPath(id, remotewire.RecordsSuffix), pathQuery(fromSeq), nil, &resp, "records"); err != nil {
		return nil, err
	}
	return resp.Records, nil
}

// decodeLines decodes a session's encoded record lines with the store's
// codec.
func (s *Store) decodeLines(lines [][]byte) ([]core.Record, error) {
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

// nextSequence returns the sequence a session's next record continues
// at: one past the highest sequence its records carry.
func nextSequence(recs []core.Record) int64 {
	var max int64
	for _, rec := range recs {
		if seq := rec.Meta().Seq; seq > max {
			max = seq
		}
	}
	return max + 1
}

// toolClasses returns the tool classes of a session, by name.
func toolClasses(tools []core.ToolInfo) map[string]core.ToolKind {
	out := make(map[string]core.ToolKind, len(tools))
	for _, tool := range tools {
		out[tool.Name] = tool.Class
	}
	return out
}
