package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// ambiguousError reports that a request's outcome is unknown: the
// request may have reached the service and committed, or the response
// was lost or malformed. Only an idempotent operation retries one.
type ambiguousError struct {
	err error
}

// Error returns the failure's message.
func (e *ambiguousError) Error() string { return e.err.Error() }

// Unwrap returns the failure underneath.
func (e *ambiguousError) Unwrap() error { return e.err }

// isAmbiguous reports whether err is an ambiguous transport or protocol
// failure.
func isAmbiguous(err error) bool {
	if err == nil {
		return false
	}
	_, ok := err.(*ambiguousError)
	return ok
}

// knownCodes reports whether code is one of the session package's store
// codes. A code the session package does not know is a store error: the
// service's protocol codes (unauthorized, invalid_request, ...) are
// refusals a caller cannot act on differently.
func knownCodes(code string) bool {
	switch code {
	case session.CodeCodecMismatch,
		session.CodeSessionLocked,
		session.CodeLeaseLost,
		session.CodeSessionNotFound,
		session.CodeSessionExists,
		session.CodeUnsupportedMode,
		session.CodeNoPolicy,
		session.CodeCorruptLog,
		session.CodeStoreError,
		session.CodeInvalidSessionID,
		session.CodeForkCut:
		return true
	}
	return false
}

// envelopeError maps a wire failure to a store error.
func envelopeError(e *remotewire.Error) *session.Error {
	code := e.Code
	if !knownCodes(code) {
		code = session.CodeStoreError
	}
	return &session.Error{Code: code, Message: e.Message}
}

// endpoint returns the URL of one service path. The path is already
// percent-escaped (remotewire.SessionPath escapes the id); the base
// URL's own path prefix is kept.
func (s *Store) endpoint(escapedPath string, query url.Values) *url.URL {
	u := *s.base
	full := s.basePath + escapedPath
	if unescaped, err := url.PathUnescape(full); err == nil {
		u.Path = unescaped
		u.RawPath = full
	} else {
		u.Path = full
		u.RawPath = ""
	}
	u.RawQuery = query.Encode()
	return &u
}

// do performs one request and decodes the envelope.
//
// A decodable failure envelope is authoritative: it returns the mapped
// *session.Error and is never retried. A transport failure is ambiguous.
// A response that does not decode is ambiguous too, as is a success
// envelope whose result does not decode. A success-status envelope
// without a valid success or coded refusal, and an untyped 5xx, are
// ambiguous. Any other refusal is a store error.
func (s *Store) do(ctx context.Context, method, escapedPath string, query url.Values, body []byte, out any) error {
	if err := ctx.Err(); err != nil {
		return &ambiguousError{err: fmt.Errorf("the request was canceled before it was sent: %w", err)}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint(escapedPath, query).String(), reader)
	if err != nil {
		return &session.Error{Code: session.CodeStoreError, Message: "building the remote store request", Err: err}
	}
	req.Header.Set(remotewire.AuthorizationHeader, remotewire.BearerPrefix+s.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return &ambiguousError{err: err}
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return &ambiguousError{err: err}
	}
	var env remotewire.Envelope
	if err := json.Unmarshal(payload, &env); err != nil {
		if isSuccessStatus(resp.StatusCode) || resp.StatusCode >= http.StatusInternalServerError {
			return &ambiguousError{err: fmt.Errorf("the remote store answered %d without a readable envelope: %w", resp.StatusCode, err)}
		}
		return &session.Error{Code: session.CodeStoreError, Message: fmt.Sprintf("the remote store answered %d", resp.StatusCode)}
	}
	if !env.OK {
		if env.Error != nil && env.Error.Code != "" {
			return envelopeError(env.Error)
		}
		if isSuccessStatus(resp.StatusCode) || resp.StatusCode >= http.StatusInternalServerError {
			return &ambiguousError{err: fmt.Errorf("the remote store answered %d without a usable envelope", resp.StatusCode)}
		}
		return &session.Error{Code: session.CodeStoreError, Message: "the remote store refused the request"}
	}
	if resp.StatusCode != http.StatusOK {
		return &ambiguousError{err: fmt.Errorf("the remote store answered %d with a success envelope", resp.StatusCode)}
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return &ambiguousError{err: fmt.Errorf("decoding the remote store's result: %w", err)}
		}
	}
	return nil
}

// isSuccessStatus reports whether status is an HTTP success status.
func isSuccessStatus(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

// call performs one request whose failure is a store error. An
// ambiguous failure is not retried: the operation carries no
// caller-supplied key.
func (s *Store) call(ctx context.Context, method, escapedPath string, query url.Values, req, out any) error {
	var body []byte
	if req != nil {
		encoded, err := json.Marshal(req)
		if err != nil {
			return &session.Error{Code: session.CodeStoreError, Message: "encoding the remote store request", Err: err}
		}
		body = encoded
	}
	if err := s.do(ctx, method, escapedPath, query, body, out); err != nil {
		if amb, ok := err.(*ambiguousError); ok {
			return &session.Error{Code: session.CodeStoreError, Message: "the remote store request failed", Err: amb.err}
		}
		return err
	}
	return nil
}

// newBatchID returns the id of one append batch: sixteen random bytes in
// hex. The id names one batch across every retry, so the service dedupes
// a retry of a committed batch.
func newBatchID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", &session.Error{Code: session.CodeStoreError, Message: "generating the append batch id", Err: err}
	}
	return hex.EncodeToString(b[:]), nil
}

// pathQuery returns the query for a record read from from_seq.
func pathQuery(fromSeq int64) url.Values {
	q := url.Values{}
	q.Set("from_seq", fmt.Sprintf("%d", fromSeq))
	return q
}
