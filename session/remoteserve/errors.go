package remoteserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

const (
	genericFailureMessage = "the store failed"
	redactedText          = "[redacted]"
)

// statusForCode maps an envelope code to its HTTP status. A code the
// service does not know is an internal failure.
func statusForCode(code string) int {
	switch code {
	case remotewire.CodeUnauthorized:
		return http.StatusUnauthorized
	case remotewire.CodeInvalidRequest, session.CodeInvalidSessionID, session.CodeUnsupportedMode, session.CodeNoPolicy:
		return http.StatusBadRequest
	case remotewire.CodeNotFound, session.CodeSessionNotFound:
		return http.StatusNotFound
	case remotewire.CodeMethodNotAllowed:
		return http.StatusMethodNotAllowed
	case session.CodeSessionLocked, session.CodeSessionExists, session.CodeLeaseLost, session.CodeForkCut, session.CodeCodecMismatch:
		return http.StatusConflict
	case remotewire.CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	default:
		return http.StatusInternalServerError
	}
}

// writeError writes one failure envelope with the status its code maps
// to.
func writeError(w http.ResponseWriter, code, message string) {
	if code == "" {
		code = session.CodeStoreError
	}
	payload, err := json.Marshal(remotewire.Envelope{
		OK:    false,
		Error: &remotewire.Error{Code: code, Message: message},
	})
	if err != nil {
		payload = []byte(`{"ok":false,"error":{"code":"store_error","message":"the store failed"}}`)
	}
	writeEnvelope(w, statusForCode(code), payload)
}

// writeResult writes one success envelope carrying result.
func (s *Server) writeResult(w http.ResponseWriter, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		s.logger.Error("remoteserve: encoding a result failed")
		writeError(w, session.CodeStoreError, genericFailureMessage)
		return
	}
	payload, err := json.Marshal(remotewire.Envelope{OK: true, Result: raw})
	if err != nil {
		s.logger.Error("remoteserve: encoding an envelope failed")
		writeError(w, session.CodeStoreError, genericFailureMessage)
		return
	}
	writeEnvelope(w, http.StatusOK, payload)
}

// writeEnvelope writes the JSON response body and status.
func writeEnvelope(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// errorClass returns a safe label for a backend failure. It names the
// error's kind and, for a session error, its code, never its message.
func errorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	}
	var storeErr *session.Error
	if errors.As(err, &storeErr) {
		if storeErr.Code != "" {
			return "session_error_" + storeErr.Code
		}
		return "session_error"
	}
	return "backend_error"
}

// writeBackendError maps a backend failure to the envelope.
//
// A session error keeps its code and sanitized message, without its
// wrapped detail. A cancelled request is a store error with a fixed
// message. Any other failure is logged only as the operation and a safe
// error class, and answered with a generic message.
func (s *Server) writeBackendError(w http.ResponseWriter, op string, err error, secrets ...string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeError(w, session.CodeStoreError, "request canceled")
		return
	}
	var storeErr *session.Error
	if errors.As(err, &storeErr) {
		code := storeErr.Code
		if code == "" {
			code = session.CodeStoreError
		}
		writeError(w, code, s.sanitize(storeErr.Message, secrets...))
		return
	}
	s.logger.Error("remoteserve: store operation failed", "op", op, "error_class", errorClass(err))
	writeError(w, session.CodeStoreError, genericFailureMessage)
}

// sanitize replaces the bearer token and any request lease token in
// text so no secret reaches a response body or log line.
func (s *Server) sanitize(text string, secrets ...string) string {
	text = strings.ReplaceAll(text, s.token, redactedText)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		text = strings.ReplaceAll(text, secret, redactedText)
	}
	return text
}

// writeBodyError maps a request body read failure to its envelope.
func writeBodyError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, remotewire.CodeBodyTooLarge, "the request body is too large")
		return
	}
	writeError(w, remotewire.CodeInvalidRequest, "reading the request body failed")
}

// readBody reads a request body under the configured limit. A body over
// the limit is refused with body_too_large before any unmarshalling.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength > s.maxBodyBytes {
		writeError(w, remotewire.CodeBodyTooLarge, "the request body is too large")
		return nil, false
	}
	limited := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		writeBodyError(w, err)
		return nil, false
	}
	return body, true
}

// limitBody enforces the configured request-body limit on an endpoint
// that does not decode a body. It drains the body under the limit so an
// unknown-length body is checked too.
func (s *Server) limitBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength > s.maxBodyBytes {
		writeError(w, remotewire.CodeBodyTooLarge, "the request body is too large")
		return false
	}
	limited := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	if _, err := io.Copy(io.Discard, limited); err != nil {
		writeBodyError(w, err)
		return false
	}
	return true
}

// decodeBody reads one JSON request body and refuses an empty or
// malformed body before the handler touches the backend.
func (s *Server) decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, ok := s.readBody(w, r)
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeError(w, remotewire.CodeInvalidRequest, "the request body is empty")
		return false
	}
	if bytes.Equal(trimmed, []byte("null")) {
		writeError(w, remotewire.CodeInvalidRequest, "the request body is not a JSON object")
		return false
	}
	if err := json.Unmarshal(body, dst); err != nil {
		writeError(w, remotewire.CodeInvalidRequest, "the request body is not valid JSON")
		return false
	}
	return true
}

// decodeEmptyBody bounds an operation whose body is optional and empty:
// an empty or JSON null body is accepted and anything malformed is
// refused.
func (s *Server) decodeEmptyBody(w http.ResponseWriter, r *http.Request) bool {
	body, ok := s.readBody(w, r)
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return true
	}
	var ignored struct{}
	if err := json.Unmarshal(trimmed, &ignored); err != nil {
		writeError(w, remotewire.CodeInvalidRequest, "the request body is not valid JSON")
		return false
	}
	return true
}
