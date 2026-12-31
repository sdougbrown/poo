package remoteserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

func sendDirect(t *testing.T, h http.Handler, method, target, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if auth != "" {
		req.Header.Set(remotewire.AuthorizationHeader, auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sendDirectBody(t *testing.T, h http.Handler, method, target, body string, unknownLength bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if unknownLength {
		req.ContentLength = -1
	}
	req.Header.Set(remotewire.AuthorizationHeader, bearer())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func expectEnvelopeError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) remotewire.Envelope {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("response carries a Location redirect %q", loc)
	}
	env := decodeEnvelope(t, rec.Body.Bytes())
	if env.OK || env.Error == nil || env.Error.Code != code {
		t.Fatalf("envelope = %s, want failure code %q", rec.Body.String(), code)
	}
	return env
}

func TestTheConfiguredBearerTokenAuthorizesEveryOperation(t *testing.T) {
	service := newSQLiteService(t)
	backend := &countingBackend{Backend: service}
	srv := newTestServer(t, backend)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := &http.Client{Timeout: 5 * time.Second}

	header := headerLine(t, "s1")
	var grant remotewire.LeaseGrant
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionsPath, remotewire.CreateRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner-a", PID: 123, Host: "host-a", TTLMS: 180_000},
		Header:      header,
	}, &grant)
	if grant.Token == "" || grant.Warning != "" || grant.ExpiresAt.IsZero() {
		t.Fatalf("create grant = %+v, want a token and expiry", grant)
	}
	if grant.TTL() != 3*time.Minute {
		t.Fatalf("create grant TTL = %s, want 3m", grant.TTL())
	}

	var meta remotewire.MetadataResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", ""), nil, &meta)
	if meta.Metadata.SessionID != "s1" || meta.Metadata.WorkingDir != "/tmp" {
		t.Fatalf("metadata = %+v", meta.Metadata)
	}

	var list remotewire.ListResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionsPath, nil, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].ID != "s1" {
		t.Fatalf("list = %+v", list.Sessions)
	}

	var renew remotewire.RenewResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.RenewSuffix), remotewire.RenewRequest{Token: grant.Token, TTLMS: 120_000}, &renew)
	if renew.TTL() != 2*time.Minute || renew.ExpiresAt.IsZero() {
		t.Fatalf("renew = %+v, want a 2m effective TTL", renew)
	}

	named := namedLine(t, 2, "demo")
	var appended remotewire.AppendResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.AppendSuffix), remotewire.AppendRequest{
		Token:    grant.Token,
		BatchID:  "batch-1",
		FirstSeq: 2,
		Records:  [][]byte{named},
	}, &appended)
	if appended.NextSeq != 3 {
		t.Fatalf("append next_seq = %d, want 3", appended.NextSeq)
	}

	var records remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", remotewire.RecordsSuffix), nil, &records)
	assertRecordBytes(t, "all records", records.Records, [][]byte{header, named})
	var tail remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", remotewire.RecordsSuffix)+"?from_seq=2", nil, &tail)
	assertRecordBytes(t, "records from seq 2", tail.Records, [][]byte{named})
	var empty remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", remotewire.RecordsSuffix)+"?from_seq=99", nil, &empty)
	if len(empty.Records) != 0 {
		t.Fatalf("records from beyond the tail = %d, want 0", len(empty.Records))
	}

	var forked remotewire.ForkResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.ForkSuffix), remotewire.ForkRequest{
		AtSeq: 2,
		Build: core.BuildInfo{Name: "poo", Version: "test"},
	}, &forked)
	if forked.Metadata.SessionID == "" || forked.Metadata.SessionID == "s1" {
		t.Fatalf("fork metadata = %+v, want a new session id", forked.Metadata)
	}
	if forked.Metadata.Lineage == nil || forked.Metadata.Lineage.SessionID != "s1" || forked.Metadata.Lineage.Seq != 2 {
		t.Fatalf("fork lineage = %+v, want the source at 2", forked.Metadata.Lineage)
	}
	var forkRecords remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath(forked.Metadata.SessionID, remotewire.RecordsSuffix), nil, &forkRecords)
	if len(forkRecords.Records) != 2 {
		t.Fatalf("fork has %d records, want 2", len(forkRecords.Records))
	}
	if !bytes.Equal(forkRecords.Records[1], named) {
		t.Fatalf("fork copied record bytes changed:\n got %q\nwant %q", forkRecords.Records[1], named)
	}

	var pruned remotewire.PruneResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.PrunePath, remotewire.PruneRequest{Keep: 10, DryRun: true}, &pruned)
	if len(pruned.Deleted) != 0 {
		t.Fatalf("dry-run prune deleted %+v, want none", pruned.Deleted)
	}
	status, body := doRequest(t, client, http.MethodPost, ts.URL+remotewire.PrunePath, []byte(`{}`), bearer())
	env := decodeEnvelope(t, body)
	if status != http.StatusBadRequest || env.Error == nil || env.Error.Code != "no_policy" {
		t.Fatalf("prune without a policy returned status %d body %s, want 400 no_policy", status, body)
	}

	var discarded struct{}
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath(forked.Metadata.SessionID, remotewire.DiscardSuffix), nil, &discarded)
	status, body = doRequest(t, client, http.MethodGet, ts.URL+remotewire.SessionPath(forked.Metadata.SessionID, ""), nil, bearer())
	env = decodeEnvelope(t, body)
	if status != http.StatusNotFound || env.Error == nil || env.Error.Code != "session_not_found" {
		t.Fatalf("discarded fork metadata returned status %d body %s, want 404", status, body)
	}

	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.ReleaseSuffix), remotewire.ReleaseRequest{Token: grant.Token}, nil)
	status, body = doRequest(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.RenewSuffix), mustJSON(t, remotewire.RenewRequest{Token: grant.Token, TTLMS: 60_000}), bearer())
	env = decodeEnvelope(t, body)
	if status != http.StatusConflict || env.Error == nil || env.Error.Code != "lease_lost" {
		t.Fatalf("renew after release returned status %d body %s, want 409 lease_lost", status, body)
	}

	var acquired remotewire.LeaseGrant
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.LeaseSuffix), remotewire.AcquireRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner-b", PID: 456, Host: "host-b", TTLMS: 60_000},
	}, &acquired)
	if acquired.Token == "" || acquired.Warning != "" || acquired.TTL() != time.Minute {
		t.Fatalf("acquire grant = %+v, want a fresh 1m lease", acquired)
	}
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.ReleaseSuffix), remotewire.ReleaseRequest{Token: acquired.Token}, nil)

	status, body = doRequest(t, client, http.MethodPost, ts.URL+remotewire.SessionsPath, mustJSON(t, remotewire.CreateRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner-c", PID: 7, TTLMS: 1000},
		Header:      header,
	}), bearer())
	env = decodeEnvelope(t, body)
	if status != http.StatusConflict || env.Error == nil || env.Error.Code != "session_exists" {
		t.Fatalf("duplicate create returned status %d body %s, want 409 session_exists", status, body)
	}

	status, body = doRequest(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("missing", ""), nil, bearer())
	env = decodeEnvelope(t, body)
	if status != http.StatusNotFound || env.Error == nil || env.Error.Code != "session_not_found" {
		t.Fatalf("missing metadata returned status %d body %s, want 404", status, body)
	}

	// A fork cut that holds no settled point maps to fork_cut.
	status, body = doRequest(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.ForkSuffix), mustJSON(t, remotewire.ForkRequest{AtSeq: 0}), bearer())
	env = decodeEnvelope(t, body)
	if status != http.StatusConflict || env.Error == nil || env.Error.Code != "fork_cut" {
		t.Fatalf("unsettled fork returned status %d body %s, want 409 fork_cut", status, body)
	}
}

func TestTheServicePreservesNoncanonicalRecordBytes(t *testing.T) {
	service := newSQLiteService(t)
	srv := newTestServer(t, &countingBackend{Backend: service})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := &http.Client{Timeout: 5 * time.Second}

	header := headerLine(t, "s1")
	var grant remotewire.LeaseGrant
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionsPath, remotewire.CreateRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner", PID: 1, Host: "host", TTLMS: 60_000},
		Header:      header,
	}, &grant)
	noncanonical := []byte(" { \"record\" : \"future.event.v9\" , \"seq\" : 2 , \"ts\" : \"2026-12-31T00:00:01Z\" , \"unknown_extension\" : {\"flag\":true}, \"text\" : \"caf\\u00e9 \\n \\\" \" } ")
	var appended remotewire.AppendResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.AppendSuffix), remotewire.AppendRequest{
		Token:    grant.Token,
		BatchID:  "batch-1",
		FirstSeq: 2,
		Records:  [][]byte{noncanonical},
	}, &appended)
	var read remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", remotewire.RecordsSuffix)+"?from_seq=2", nil, &read)
	assertRecordBytes(t, "read records", read.Records, [][]byte{noncanonical})

	var forked remotewire.ForkResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.ForkSuffix), remotewire.ForkRequest{AtSeq: 2}, &forked)
	var forkRecords remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath(forked.Metadata.SessionID, remotewire.RecordsSuffix), nil, &forkRecords)
	if len(forkRecords.Records) != 2 {
		t.Fatalf("the fork has %d records, want 2", len(forkRecords.Records))
	}
	if !bytes.Equal(forkRecords.Records[1], noncanonical) {
		t.Fatalf("the fork changed the copied record bytes:\n got %q\nwant %q", forkRecords.Records[1], noncanonical)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshalling %T: %v", v, err)
	}
	return data
}

func TestAnInvalidSessionIDIsRefusedBeforeTheBackend(t *testing.T) {
	backend := &countingBackend{}
	srv := newTestServer(t, backend)
	handler := srv.Handler()

	invalidTargets := []struct {
		name, method, target string
	}{
		{"dotdot id", http.MethodGet, "/v1/sessions/.."},
		{"dotdot records", http.MethodGet, "/v1/sessions/../records"},
		{"encoded slash", http.MethodGet, "/v1/sessions/a%2Fb/records"},
		{"encoded backslash", http.MethodGet, "/v1/sessions/a%5Cb/records"},
		{"encoded dotdot", http.MethodGet, "/v1/sessions/%2e%2e/records"},
		{"empty id", http.MethodGet, "/v1/sessions/"},
		{"double slash", http.MethodGet, "/v1/sessions//records"},
		{"dotdot append", http.MethodPost, "/v1/sessions/../append"},
	}
	for _, tc := range invalidTargets {
		t.Run("authenticated "+tc.name, func(t *testing.T) {
			rec := sendDirect(t, handler, tc.method, tc.target, bearer())
			expectEnvelopeError(t, rec, http.StatusBadRequest, session.CodeInvalidSessionID)
			if rec.Code >= 300 && rec.Code < 400 {
				t.Fatalf("invalid path redirected with status %d", rec.Code)
			}
		})
		t.Run("unauthenticated "+tc.name, func(t *testing.T) {
			rec := sendDirect(t, handler, tc.method, tc.target, "")
			expectEnvelopeError(t, rec, http.StatusUnauthorized, remotewire.CodeUnauthorized)
		})
	}

	// A literal backslash in the path is refused as an invalid id too.
	literal := httptest.NewRequest(http.MethodGet, "/v1/sessions/placeholder/records", nil)
	literal.URL.Path = "/v1/sessions/a\\b/records"
	literal.URL.RawPath = ""
	literal.Header.Set(remotewire.AuthorizationHeader, bearer())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, literal)
	expectEnvelopeError(t, rec, http.StatusBadRequest, session.CodeInvalidSessionID)

	// Wrong methods get the JSON envelope and the Allow header.
	wrongMethods := []struct {
		method, target, allow string
	}{
		{http.MethodPut, "/v1/sessions", "GET, POST"},
		{http.MethodDelete, "/v1/sessions/s1", "GET"},
		{http.MethodPost, "/v1/sessions/s1/records", "GET"},
		{http.MethodGet, "/v1/sessions/s1/append", "POST"},
		{http.MethodGet, "/v1/prune", "POST"},
		{http.MethodGet, "/v1/sessions/s1/lease", "POST"},
	}
	for _, tc := range wrongMethods {
		name := tc.method + " " + tc.target
		t.Run("method "+name, func(t *testing.T) {
			rec := sendDirect(t, handler, tc.method, tc.target, bearer())
			expectEnvelopeError(t, rec, http.StatusMethodNotAllowed, remotewire.CodeMethodNotAllowed)
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Fatalf("Allow = %q, want %q", got, tc.allow)
			}
		})
	}

	// Unknown paths get a JSON 404 and never a redirect.
	for _, target := range []string{"/v1/unknown", "/v1/sessions/s1/unknown", "/", "/v1/sessions/s1/records/"} {
		t.Run("unknown "+target, func(t *testing.T) {
			rec := sendDirect(t, handler, http.MethodGet, target, bearer())
			expectEnvelopeError(t, rec, http.StatusNotFound, remotewire.CodeNotFound)
		})
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("refused requests made %d backend calls, want 0", got)
	}
}

func TestTheServiceBoundsRequestBody(t *testing.T) {
	backend := &countingBackend{}
	srv := newTestServer(t, backend, WithMaxBodyBytes(128))
	handler := srv.Handler()

	oversized := `{"owner_id":"` + strings.Repeat("a", 200) + `","pid":1,"ttl_ms":1000}`
	rec := sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/lease", oversized, false)
	expectEnvelopeError(t, rec, http.StatusRequestEntityTooLarge, remotewire.CodeBodyTooLarge)

	rec = sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/lease", oversized, true)
	expectEnvelopeError(t, rec, http.StatusRequestEntityTooLarge, remotewire.CodeBodyTooLarge)

	// A raw record line shorter than the limit becomes a longer base64 body.
	expanded := mustJSON(t, remotewire.AppendRequest{
		Token:    "tok",
		BatchID:  "batch-1",
		FirstSeq: 2,
		Records:  [][]byte{[]byte(strings.Repeat("x", 96))},
	})
	if len(expanded) <= 128 {
		t.Fatalf("the encoded append body is %d bytes, want the base64 expansion over 128", len(expanded))
	}
	rec = sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/append", string(expanded), false)
	expectEnvelopeError(t, rec, http.StatusRequestEntityTooLarge, remotewire.CodeBodyTooLarge)

	for _, tc := range []struct {
		name string
		body string
	}{
		{"trailing JSON value", `{"owner_id":"o","pid":1,"ttl_ms":1000} {"extra":true}`},
		{"malformed JSON", `{"owner_id":`},
		{"null body", `null`},
		{"empty body", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/lease", tc.body, false)
			expectEnvelopeError(t, rec, http.StatusBadRequest, remotewire.CodeInvalidRequest)
		})
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("refused bodies made %d backend calls, want 0", got)
	}

	valid := `{"owner_id":"o","pid":1,"ttl_ms":1000}`
	rec = sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/lease", valid+" \n", false)
	env := decodeEnvelope(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || !env.OK {
		t.Fatalf("a valid body within the limit returned status %d body %s", rec.Code, rec.Body.String())
	}
	if got := backend.Calls(); got != 1 {
		t.Fatalf("the accepted request made %d backend calls, want 1", got)
	}
}

func TestTheServiceNeverEchoesTheToken(t *testing.T) {
	capture := &logCapture{}
	backend := &countingBackend{}
	srv := newTestServer(t, backend, WithLogger(slog.New(capture)))
	handler := srv.Handler()
	leaseSecret := "lease-secret-token-abc"
	rawMarker := "raw-backend-detail-marker-9c2f"
	rawCredential := "db-password-7b41e6"

	t.Run("authentication failures do not log or echo secrets", func(t *testing.T) {
		other := "other-unconfigured-token-xyz"
		rec := sendDirect(t, handler, http.MethodPost, remotewire.SessionsPath, remotewire.BearerPrefix+other)
		expectEnvelopeError(t, rec, http.StatusUnauthorized, remotewire.CodeUnauthorized)
		for _, secret := range []string{testBearerToken, other} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("the refusal echoed %q: %s", secret, rec.Body.String())
			}
			if strings.Contains(capture.String(), secret) {
				t.Fatalf("the log carries %q: %s", secret, capture.String())
			}
		}
	})

	t.Run("a session error hides wrapped details and secrets", func(t *testing.T) {
		backend.SetFail(&session.Error{
			Code:    session.CodeStoreError,
			Message: "the store failed for " + testBearerToken + " and " + leaseSecret,
			Err:     errors.New(rawMarker + " " + rawCredential + " " + testBearerToken),
		})
		body := mustJSON(t, remotewire.AppendRequest{
			Token:    leaseSecret,
			BatchID:  "batch-1",
			FirstSeq: 2,
			Records:  [][]byte{[]byte(`{"record":"x","seq":2}`)},
		})
		rec := sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/append", string(body), false)
		env := expectEnvelopeError(t, rec, http.StatusInternalServerError, session.CodeStoreError)
		for _, secret := range []string{testBearerToken, leaseSecret, rawMarker, rawCredential} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("the response echoed %q: %s", secret, rec.Body.String())
			}
			if strings.Contains(capture.String(), secret) {
				t.Fatalf("the log carries %q: %s", secret, capture.String())
			}
		}
		if !strings.Contains(env.Error.Message, "[redacted]") {
			t.Fatalf("the sanitized message = %q, want the secrets redacted", env.Error.Message)
		}
	})

	t.Run("a raw backend error is classified in the log and hidden from the response", func(t *testing.T) {
		before := capture.String()
		backend.SetFail(errors.New(rawMarker + ": postgres://poo:" + rawCredential + "@db.invalid/sessions bearer=" + testBearerToken + " lease=" + leaseSecret))
		body := mustJSON(t, remotewire.AppendRequest{
			Token:    leaseSecret,
			BatchID:  "batch-1",
			FirstSeq: 2,
			Records:  [][]byte{[]byte(`{"record":"x","seq":2}`)},
		})
		rec := sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/append", string(body), false)
		expectEnvelopeError(t, rec, http.StatusInternalServerError, session.CodeStoreError)
		for _, secret := range []string{testBearerToken, leaseSecret, rawMarker, rawCredential} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("the response echoed %q: %s", secret, rec.Body.String())
			}
			if strings.Contains(capture.String(), secret) {
				t.Fatalf("the log carries %q: %s", secret, capture.String())
			}
		}
		added := strings.TrimPrefix(capture.String(), before)
		if !strings.Contains(added, "op=append") || !strings.Contains(added, "error_class=backend_error") {
			t.Fatalf("the log does not carry a safe operation and error classification: %q", added)
		}
	})
	backend.SetFail(nil)
}

func TestHandlerErrorsMapToStatuses(t *testing.T) {
	backend := &countingBackend{}
	capture := &logCapture{}
	srv := newTestServer(t, backend, WithLogger(slog.New(capture)))
	handler := srv.Handler()

	cases := []struct {
		code   string
		status int
	}{
		{session.CodeInvalidSessionID, http.StatusBadRequest},
		{session.CodeUnsupportedMode, http.StatusBadRequest},
		{session.CodeNoPolicy, http.StatusBadRequest},
		{session.CodeSessionNotFound, http.StatusNotFound},
		{session.CodeSessionLocked, http.StatusConflict},
		{session.CodeSessionExists, http.StatusConflict},
		{session.CodeLeaseLost, http.StatusConflict},
		{session.CodeForkCut, http.StatusConflict},
		{session.CodeCodecMismatch, http.StatusConflict},
		{session.CodeStoreError, http.StatusInternalServerError},
		{session.CodeCorruptLog, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			backend.SetFail(&session.Error{Code: tc.code, Message: "the failure"})
			rec := sendDirect(t, handler, http.MethodGet, "/v1/sessions/s1", bearer())
			env := expectEnvelopeError(t, rec, tc.status, tc.code)
			if env.Error.Message != "the failure" {
				t.Fatalf("message = %q, want the session error message", env.Error.Message)
			}
		})
	}

	t.Run("cancelled request", func(t *testing.T) {
		backend.SetFail(context.Canceled)
		rec := sendDirect(t, handler, http.MethodGet, "/v1/sessions/s1", bearer())
		env := expectEnvelopeError(t, rec, http.StatusInternalServerError, session.CodeStoreError)
		if env.Error.Message != "request canceled" {
			t.Fatalf("message = %q, want request canceled", env.Error.Message)
		}
	})

	t.Run("unknown error", func(t *testing.T) {
		backend.SetFail(errors.New("raw failure with " + testBearerToken))
		rec := sendDirect(t, handler, http.MethodGet, "/v1/sessions/s1", bearer())
		env := expectEnvelopeError(t, rec, http.StatusInternalServerError, session.CodeStoreError)
		if env.Error.Message != genericFailureMessage {
			t.Fatalf("message = %q, want the generic failure", env.Error.Message)
		}
		if strings.Contains(rec.Body.String(), "raw failure") || strings.Contains(rec.Body.String(), testBearerToken) {
			t.Fatalf("the response leaked the raw failure: %s", rec.Body.String())
		}
		if strings.Contains(capture.String(), testBearerToken) {
			t.Fatalf("the log carries the token: %s", capture.String())
		}
	})
	backend.SetFail(nil)
}

func TestPruneRejectsAnUnrepresentableRetentionPolicy(t *testing.T) {
	backend := &countingBackend{}
	srv := newTestServer(t, backend)
	handler := srv.Handler()

	for _, ms := range []int64{18446744073710, math.MaxInt64, math.MinInt64} {
		body := mustJSON(t, remotewire.PruneRequest{MaxAgeMS: ms, Keep: 1})
		rec := sendDirectBody(t, handler, http.MethodPost, remotewire.PrunePath, string(body), false)
		expectEnvelopeError(t, rec, http.StatusBadRequest, remotewire.CodeInvalidRequest)
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("rejected prune requests made %d backend calls, want 0", got)
	}

	maxMS := int64(math.MaxInt64 / int64(time.Millisecond))
	body := mustJSON(t, remotewire.PruneRequest{MaxAgeMS: maxMS, Keep: 1, DryRun: true})
	rec := sendDirectBody(t, handler, http.MethodPost, remotewire.PrunePath, string(body), false)
	env := decodeEnvelope(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || !env.OK {
		t.Fatalf("the boundary retention returned status %d body %s, want 200", rec.Code, rec.Body.String())
	}
	if got := backend.Calls(); got != 1 {
		t.Fatalf("the accepted prune request made %d backend calls, want 1", got)
	}
}

func TestDiscardRejectsUnsupportedBodiesAndKeepsTheSession(t *testing.T) {
	service := newSQLiteService(t)
	backend := &countingBackend{Backend: service}
	srv := newTestServer(t, backend)
	handler := srv.Handler()

	create := func(id string) {
		t.Helper()
		token, _, _, err := service.Create(context.Background(), headerLine(t, id), "owner", 1, "host", time.Minute)
		if err != nil {
			t.Fatalf("creating session %s: %v", id, err)
		}
		if err := service.Release(context.Background(), id, token); err != nil {
			t.Fatalf("releasing session %s: %v", id, err)
		}
	}
	create("s1")

	before := backend.Calls()
	for _, tc := range []struct {
		name string
		body string
	}{
		{"arbitrary object", `{"dry_run":true}`},
		{"empty object", `{}`},
		{"JSON scalar", `true`},
		{"non-JSON whitespace", "\u00a0"},
		{"non-JSON whitespace before null", "\u00a0null"},
		{"null with trailing value", `null null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/s1/discard", tc.body, false)
			expectEnvelopeError(t, rec, http.StatusBadRequest, remotewire.CodeInvalidRequest)
		})
	}
	if got := backend.Calls() - before; got != 0 {
		t.Fatalf("rejected discard requests made %d backend calls, want 0", got)
	}

	rec := sendDirect(t, handler, http.MethodGet, "/v1/sessions/s1", bearer())
	env := decodeEnvelope(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || !env.OK {
		t.Fatalf("metadata after rejected discards returned status %d body %s, want 200", rec.Code, rec.Body.String())
	}
	rec = sendDirect(t, handler, http.MethodGet, "/v1/sessions/s1/records", bearer())
	env = decodeEnvelope(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || !env.OK {
		t.Fatalf("records after rejected discards returned status %d body %s, want 200", rec.Code, rec.Body.String())
	}
	var records remotewire.RecordsResponse
	if err := json.Unmarshal(env.Result, &records); err != nil {
		t.Fatalf("decoding records: %v", err)
	}
	if len(records.Records) != 1 {
		t.Fatalf("the surviving session has %d records, want 1", len(records.Records))
	}

	for i, tc := range []struct {
		name string
		body string
	}{
		{"empty body", ``},
		{"JSON whitespace", " \t\r\n"},
		{"JSON null", ` null `},
	} {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			id := fmt.Sprintf("accepted-%d", i)
			create(id)
			rec := sendDirectBody(t, handler, http.MethodPost, "/v1/sessions/"+id+"/discard", tc.body, false)
			env := decodeEnvelope(t, rec.Body.Bytes())
			if rec.Code != http.StatusOK || !env.OK {
				t.Fatalf("discard with %s returned status %d body %s, want 200", tc.name, rec.Code, rec.Body.String())
			}
			if _, err := service.Metadata(context.Background(), id); !errors.Is(err, session.ErrSessionNotFound) {
				t.Fatalf("metadata after discard returned %v, want session not found", err)
			}
		})
	}
}

func TestHandlerRefusesMalformedRequestsBeforeTheBackend(t *testing.T) {
	backend := &countingBackend{}
	srv := newTestServer(t, backend)
	handler := srv.Handler()

	cases := []struct {
		name, method, target, body string
	}{
		{"create without a header", http.MethodPost, "/v1/sessions", `{"owner_id":"o","pid":1,"ttl_ms":1000}`},
		{"append without a batch id", http.MethodPost, "/v1/sessions/s1/append", `{"token":"t","batch_id":"","first_seq":2,"records":["e30="]}`},
		{"append without records", http.MethodPost, "/v1/sessions/s1/append", `{"token":"t","batch_id":"b","first_seq":2,"records":[]}`},
		{"append with zero first_seq", http.MethodPost, "/v1/sessions/s1/append", `{"token":"t","batch_id":"b","first_seq":0,"records":["e30="]}`},
		{"records with zero from_seq", http.MethodGet, "/v1/sessions/s1/records?from_seq=0", ``},
		{"records with negative from_seq", http.MethodGet, "/v1/sessions/s1/records?from_seq=-1", ``},
		{"records with text from_seq", http.MethodGet, "/v1/sessions/s1/records?from_seq=abc", ``},
		{"records with empty from_seq", http.MethodGet, "/v1/sessions/s1/records?from_seq=", ``},
		{"renew with malformed JSON", http.MethodPost, "/v1/sessions/s1/lease/renew", `{`},
		{"prune with malformed JSON", http.MethodPost, "/v1/prune", `{`},
		{"discard with malformed body", http.MethodPost, "/v1/sessions/s1/discard", `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			req.Header.Set(remotewire.AuthorizationHeader, bearer())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			expectEnvelopeError(t, rec, http.StatusBadRequest, remotewire.CodeInvalidRequest)
		})
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("malformed requests made %d backend calls, want 0", got)
	}

	for _, tc := range []struct {
		name, rawQuery string
	}{
		{"records with a malformed from_seq encoding", "from_seq=%zz"},
		{"records with a malformed unrelated query pair", "from_seq=2&other=%zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/sessions/s1/records", nil)
			req.URL.RawQuery = tc.rawQuery
			req.Header.Set(remotewire.AuthorizationHeader, bearer())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			expectEnvelopeError(t, rec, http.StatusBadRequest, remotewire.CodeInvalidRequest)
		})
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("malformed query requests made %d backend calls, want 0", got)
	}
}

func TestGetEndpointsBoundTheRequestBody(t *testing.T) {
	backend := &countingBackend{}
	srv := newTestServer(t, backend, WithMaxBodyBytes(128))
	handler := srv.Handler()
	oversized := strings.Repeat("a", 200)
	getPaths := []struct {
		name, path string
	}{
		{"list", remotewire.SessionsPath},
		{"metadata", "/v1/sessions/s1"},
		{"records", "/v1/sessions/s1/records"},
	}
	for _, tc := range getPaths {
		t.Run(tc.name+" known-length body", func(t *testing.T) {
			rec := sendDirectBody(t, handler, http.MethodGet, tc.path, oversized, false)
			expectEnvelopeError(t, rec, http.StatusRequestEntityTooLarge, remotewire.CodeBodyTooLarge)
		})
		t.Run(tc.name+" unknown-length body", func(t *testing.T) {
			rec := sendDirectBody(t, handler, http.MethodGet, tc.path, oversized, true)
			expectEnvelopeError(t, rec, http.StatusRequestEntityTooLarge, remotewire.CodeBodyTooLarge)
		})
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("oversized GET requests made %d backend calls, want 0", got)
	}

	t.Run("chunked GET bodies over the limit are refused", func(t *testing.T) {
		ts := httptest.NewServer(handler)
		t.Cleanup(ts.Close)
		client := &http.Client{Timeout: 5 * time.Second}
		for _, tc := range getPaths {
			req, err := http.NewRequest(http.MethodGet, ts.URL+tc.path, io.NopCloser(strings.NewReader(oversized)))
			if err != nil {
				t.Fatalf("building the %s request: %v", tc.name, err)
			}
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
			req.Header.Set(remotewire.AuthorizationHeader, bearer())
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s chunked GET: %v", tc.name, err)
			}
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				t.Fatalf("reading the %s response: %v", tc.name, readErr)
			}
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("%s chunked GET returned status %d body %s, want 413", tc.name, resp.StatusCode, body)
			}
			env := decodeEnvelope(t, body)
			if env.OK || env.Error == nil || env.Error.Code != remotewire.CodeBodyTooLarge {
				t.Fatalf("%s chunked GET returned envelope %s, want body_too_large", tc.name, body)
			}
		}
		if got := backend.Calls(); got != 0 {
			t.Fatalf("oversized chunked GET requests made %d backend calls, want 0", got)
		}
	})

	for _, tc := range getPaths {
		t.Run(tc.name+" accepts a body within the limit", func(t *testing.T) {
			before := backend.Calls()
			rec := sendDirectBody(t, handler, http.MethodGet, tc.path, `{"ignored":true}`, false)
			env := decodeEnvelope(t, rec.Body.Bytes())
			if rec.Code != http.StatusOK || !env.OK {
				t.Fatalf("GET with a small body returned status %d body %s, want 200", rec.Code, rec.Body.String())
			}
			if got := backend.Calls() - before; got != 1 {
				t.Fatalf("GET with a small body made %d backend calls, want 1", got)
			}
		})
	}
}
