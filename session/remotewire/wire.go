// Package remotewire holds the JSON vocabulary a remote session store
// service and its client share.
//
// Every response travels in one envelope. Record lines travel byte for
// byte: a header is []byte and a record array is [][]byte. JSON encodes
// both as base64, so a noncanonical line arrives unchanged, with its
// unknown extension fields and future record name intact.
//
// The package imports only the standard library, the core package and
// the session package.
package remotewire

import (
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// Header and route vocabulary shared by the service and its client.
const (
	// AuthorizationHeader is the request header that carries the bearer
	// token.
	AuthorizationHeader = "Authorization"
	// BearerPrefix is the scheme prefix of an authorization header value.
	BearerPrefix = "Bearer "

	// APIPrefix is the version prefix of every service path.
	APIPrefix = "/v1"
	// SessionsPath is the session collection: create and list.
	SessionsPath = APIPrefix + "/sessions"
	// PrunePath is the store-wide prune endpoint.
	PrunePath = APIPrefix + "/prune"

	// RecordsSuffix names a session's record read operation.
	RecordsSuffix = "/records"
	// LeaseSuffix names a session's lease acquisition operation.
	LeaseSuffix = "/lease"
	// RenewSuffix names a session's lease renewal operation.
	RenewSuffix = "/lease/renew"
	// ReleaseSuffix names a session's lease release operation.
	ReleaseSuffix = "/lease/release"
	// AppendSuffix names a session's append operation.
	AppendSuffix = "/append"
	// ForkSuffix names a session's fork operation.
	ForkSuffix = "/fork"
	// DiscardSuffix names a session's discard operation.
	DiscardSuffix = "/discard"

	// MethodCreate is the HTTP method of session creation.
	MethodCreate = "POST"
	// MethodList is the HTTP method of session listing.
	MethodList = "GET"
	// MethodMetadata is the HTTP method of a session header read.
	MethodMetadata = "GET"
	// MethodRecords is the HTTP method of a session record read.
	MethodRecords = "GET"
	// MethodAcquire is the HTTP method of lease acquisition.
	MethodAcquire = "POST"
	// MethodRenew is the HTTP method of lease renewal.
	MethodRenew = "POST"
	// MethodRelease is the HTTP method of lease release.
	MethodRelease = "POST"
	// MethodAppend is the HTTP method of a record batch append.
	MethodAppend = "POST"
	// MethodFork is the HTTP method of a session fork.
	MethodFork = "POST"
	// MethodDiscard is the HTTP method of a session discard.
	MethodDiscard = "POST"
	// MethodPrune is the HTTP method of a store prune.
	MethodPrune = "POST"

	// CodeUnauthorized is the envelope code of a refused authentication.
	CodeUnauthorized = "unauthorized"
	// CodeInvalidRequest is the envelope code of a malformed request.
	CodeInvalidRequest = "invalid_request"
	// CodeNotFound is the envelope code of an unknown endpoint.
	CodeNotFound = "not_found"
	// CodeMethodNotAllowed is the envelope code of a wrong HTTP method.
	CodeMethodNotAllowed = "method_not_allowed"
	// CodeBodyTooLarge is the envelope code of an oversized request body.
	CodeBodyTooLarge = "body_too_large"
)

// MaxServiceLeaseTTL is the longest lease a store service grants.
//
// It matches the SQLite service's bound, so the effective TTL a
// response reports is the one the service granted.
const MaxServiceLeaseTTL = 5 * time.Minute

// maxDurationMilliseconds is the largest whole-millisecond count whose
// conversion to a time.Duration fits in its int64 nanoseconds.
const maxDurationMilliseconds = math.MaxInt64 / int64(time.Millisecond)

// maxServiceLeaseTTLMilliseconds is MaxServiceLeaseTTL in whole
// milliseconds.
const maxServiceLeaseTTLMilliseconds = int64(MaxServiceLeaseTTL / time.Millisecond)

// errMillisecondsOutOfRange is returned when a millisecond count does
// not fit in a time.Duration.
var errMillisecondsOutOfRange = errors.New("remotewire: the millisecond value does not fit in a time.Duration")

// durationFromMilliseconds converts whole milliseconds to a duration.
// A value outside the representable range saturates instead of wrapping.
func durationFromMilliseconds(ms int64) time.Duration {
	if ms > maxDurationMilliseconds {
		return time.Duration(math.MaxInt64)
	}
	if ms < -maxDurationMilliseconds {
		return time.Duration(math.MinInt64)
	}
	return time.Duration(ms) * time.Millisecond
}

// ClampLeaseTTL returns the effective TTL a service grants for a
// request. A non-positive request is the default lease, and a request
// above MaxServiceLeaseTTL is the maximum.
func ClampLeaseTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return session.DefaultLeaseTTL
	}
	if ttl > MaxServiceLeaseTTL {
		return MaxServiceLeaseTTL
	}
	return ttl
}

// ClampLeaseTTLMS returns the effective TTL a service grants for a
// requested millisecond TTL. It clamps before converting so an
// out-of-range value cannot wrap into a shorter duration: a non-positive
// request is the default lease and a request at or above
// MaxServiceLeaseTTL is the maximum.
func ClampLeaseTTLMS(ms int64) time.Duration {
	if ms <= 0 {
		return session.DefaultLeaseTTL
	}
	if ms >= maxServiceLeaseTTLMilliseconds {
		return MaxServiceLeaseTTL
	}
	return time.Duration(ms) * time.Millisecond
}

// EscapeID escapes a session id for one path segment.
func EscapeID(id string) string {
	return url.PathEscape(id)
}

// SessionPath returns the path of a session operation. suffix is one of
// the operation suffixes, or empty for the session's metadata endpoint.
func SessionPath(id, suffix string) string {
	return SessionsPath + "/" + EscapeID(id) + suffix
}

// Envelope is the single document every response carries.
//
// A success sets OK and carries Result. A failure sets OK false and
// carries Error, whose Code is authoritative.
type Envelope struct {
	OK     bool            `json:"ok"`
	Error  *Error          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Error is the failure an envelope carries.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// LeaseFields is the owner and TTL a create or acquire request carries.
type LeaseFields struct {
	OwnerID string `json:"owner_id"`
	PID     int    `json:"pid"`
	Host    string `json:"host,omitempty"`
	TTLMS   int64  `json:"ttl_ms"`
}

// TTL returns the effective lease duration the request asks for,
// clamped in milliseconds before conversion.
func (f LeaseFields) TTL() time.Duration {
	return ClampLeaseTTLMS(f.TTLMS)
}

// SetTTL sets the requested lease duration.
func (f *LeaseFields) SetTTL(ttl time.Duration) {
	f.TTLMS = int64(ttl / time.Millisecond)
}

// LeaseGrant is the lease a create or acquire returns.
type LeaseGrant struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	TTLMS     int64     `json:"ttl_ms"`
	Warning   string    `json:"warning,omitempty"`
}

// TTL returns the effective lease duration the grant reports.
func (g LeaseGrant) TTL() time.Duration {
	return durationFromMilliseconds(g.TTLMS)
}

// SetTTL sets the effective lease duration the grant reports.
func (g *LeaseGrant) SetTTL(ttl time.Duration) {
	g.TTLMS = int64(ttl / time.Millisecond)
}

// CreateRequest carries a session's encoded header and its first lease.
type CreateRequest struct {
	LeaseFields
	Header []byte `json:"header"`
}

// AcquireRequest asks to take an existing session's lease.
type AcquireRequest struct {
	LeaseFields
}

// RenewRequest asks to extend a lease that carries Token.
type RenewRequest struct {
	Token string `json:"token"`
	TTLMS int64  `json:"ttl_ms"`
}

// TTL returns the effective lease duration the request asks for,
// clamped in milliseconds before conversion.
func (r RenewRequest) TTL() time.Duration {
	return ClampLeaseTTLMS(r.TTLMS)
}

// SetTTL sets the requested lease duration.
func (r *RenewRequest) SetTTL(ttl time.Duration) {
	r.TTLMS = int64(ttl / time.Millisecond)
}

// RenewResponse is the lease state a renewal returns.
type RenewResponse struct {
	ExpiresAt time.Time `json:"expires_at"`
	TTLMS     int64     `json:"ttl_ms"`
}

// TTL returns the effective lease duration the renewal reports.
func (r RenewResponse) TTL() time.Duration {
	return durationFromMilliseconds(r.TTLMS)
}

// SetTTL sets the effective lease duration the renewal reports.
func (r *RenewResponse) SetTTL(ttl time.Duration) {
	r.TTLMS = int64(ttl / time.Millisecond)
}

// ReleaseRequest asks to release a lease that carries Token.
type ReleaseRequest struct {
	Token string `json:"token"`
}

// AppendRequest appends an ordered batch of encoded record lines under a
// live lease.
type AppendRequest struct {
	Token    string   `json:"token"`
	BatchID  string   `json:"batch_id"`
	FirstSeq int64    `json:"first_seq"`
	Records  [][]byte `json:"records"`
}

// AppendResponse reports the sequence number after the appended batch.
type AppendResponse struct {
	NextSeq int64 `json:"next_seq"`
}

// RecordsResponse carries encoded record lines from a sequence onward.
type RecordsResponse struct {
	Records [][]byte `json:"records"`
}

// MetadataResponse carries a session's header.
type MetadataResponse struct {
	Metadata session.Metadata `json:"metadata"`
}

// ListResponse carries the store's session summaries.
type ListResponse struct {
	Sessions []session.Listing `json:"sessions"`
}

// PruneRequest carries the retention policy a prune applies.
//
// There is no clock field: the service clock decides retention and lease
// liveness.
type PruneRequest struct {
	MaxAgeMS int64 `json:"max_age_ms"`
	Keep     int   `json:"keep"`
	DryRun   bool  `json:"dry_run"`
}

// Policy converts the request to a session retention policy. A
// max_age_ms that does not fit in a time.Duration is refused rather than
// wrapped into a shorter retention.
func (r PruneRequest) Policy() (session.Policy, error) {
	if r.MaxAgeMS > maxDurationMilliseconds || r.MaxAgeMS < -maxDurationMilliseconds {
		return session.Policy{}, errMillisecondsOutOfRange
	}
	return session.Policy{
		MaxAge: time.Duration(r.MaxAgeMS) * time.Millisecond,
		Keep:   r.Keep,
		DryRun: r.DryRun,
	}, nil
}

// PruneRequestFromPolicy builds the wire request for a retention policy.
func PruneRequestFromPolicy(policy session.Policy) PruneRequest {
	return PruneRequest{
		MaxAgeMS: int64(policy.MaxAge / time.Millisecond),
		Keep:     policy.Keep,
		DryRun:   policy.DryRun,
	}
}

// PruneResponse reports what a prune deleted, skipped and removed.
type PruneResponse struct {
	Deleted []session.Listing `json:"deleted"`
	Skipped []session.Listing `json:"skipped"`
	Removed []string          `json:"removed"`
}

// ForkRequest asks to fork a session at a sequence and build.
type ForkRequest struct {
	AtSeq int64          `json:"at_seq"`
	Build core.BuildInfo `json:"build"`
}

// ForkResponse carries the metadata of the session a fork made.
type ForkResponse struct {
	Metadata session.Metadata `json:"metadata"`
}
