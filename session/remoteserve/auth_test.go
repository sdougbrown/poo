package remoteserve

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sdougbrown/poo/session/remotewire"
)

func TestRequestsWithoutTheBearerTokenAreRefused(t *testing.T) {
	service := newSQLiteService(t)
	backend := &countingBackend{Backend: service}
	srv := newTestServer(t, backend)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := &http.Client{Timeout: 5 * time.Second}

	var grant remotewire.LeaseGrant
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionsPath, remotewire.CreateRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner", PID: 1, Host: "host", TTLMS: 60_000},
		Header:      headerLine(t, "s1"),
	}, &grant)
	if grant.Token == "" {
		t.Fatal("the authenticated create returned no lease token")
	}

	var initial remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", remotewire.RecordsSuffix), nil, &initial)
	if len(initial.Records) != 1 {
		t.Fatalf("the created session has %d records, want 1", len(initial.Records))
	}

	authCases := []struct {
		name   string
		header string
	}{
		{"missing header", ""},
		{"wrong token", remotewire.BearerPrefix + "wrong-token"},
		{"wrong scheme", "Basic " + testBearerToken},
		{"empty token", remotewire.BearerPrefix},
		{"bare scheme", "Bearer"},
	}
	operations := []struct {
		name, method, path string
		body               string
	}{
		{"create", http.MethodPost, remotewire.SessionsPath, `{}`},
		{"acquire", http.MethodPost, remotewire.SessionPath("s1", remotewire.LeaseSuffix), `{}`},
		{"renew", http.MethodPost, remotewire.SessionPath("s1", remotewire.RenewSuffix), `{}`},
		{"release", http.MethodPost, remotewire.SessionPath("s1", remotewire.ReleaseSuffix), `{}`},
		{"append", http.MethodPost, remotewire.SessionPath("s1", remotewire.AppendSuffix), `{}`},
		{"metadata", http.MethodGet, remotewire.SessionPath("s1", ""), ""},
		{"records", http.MethodGet, remotewire.SessionPath("s1", remotewire.RecordsSuffix), ""},
		{"list", http.MethodGet, remotewire.SessionsPath, ""},
		{"fork", http.MethodPost, remotewire.SessionPath("s1", remotewire.ForkSuffix), `{}`},
		{"discard", http.MethodPost, remotewire.SessionPath("s1", remotewire.DiscardSuffix), ""},
		{"prune", http.MethodPost, remotewire.PrunePath, `{}`},
	}

	before := backend.Calls()
	var fixedMessage string
	for _, authCase := range authCases {
		t.Run(authCase.name, func(t *testing.T) {
			for _, op := range operations {
				var payload []byte
				if op.body != "" {
					payload = []byte(op.body)
				}
				status, body := doRequest(t, client, op.method, ts.URL+op.path, payload, authCase.header)
				if status != http.StatusUnauthorized {
					t.Fatalf("%s %s returned status %d body %s, want 401", op.method, op.path, status, body)
				}
				if status >= 300 && status < 400 {
					t.Fatalf("%s %s returned redirect status %d", op.method, op.path, status)
				}
				env := decodeEnvelope(t, body)
				if env.OK || env.Error == nil || env.Error.Code != remotewire.CodeUnauthorized {
					t.Fatalf("%s %s returned envelope %s, want unauthorized", op.method, op.path, body)
				}
				if env.Error.Message == "" {
					t.Fatalf("%s %s returned an empty refusal message", op.method, op.path)
				}
				if fixedMessage == "" {
					fixedMessage = env.Error.Message
				} else if env.Error.Message != fixedMessage {
					t.Fatalf("%s %s returned message %q, want the fixed %q", op.method, op.path, env.Error.Message, fixedMessage)
				}
				if bytes.Contains(body, []byte(testBearerToken)) {
					t.Fatalf("%s %s echoed the configured token in %s", op.method, op.path, body)
				}
			}
		})
	}
	if got := backend.Calls(); got != before {
		t.Fatalf("refused requests made %d backend calls, want 0", got-before)
	}

	// The session, its records and its lease are unchanged.
	status, body := doRequest(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("intruder", ""), nil, bearer())
	env := decodeEnvelope(t, body)
	if status != http.StatusNotFound || env.Error == nil || env.Error.Code != "session_not_found" {
		t.Fatalf("the refused create left session intruder behind: status %d body %s", status, body)
	}
	var after remotewire.RecordsResponse
	callOK(t, client, http.MethodGet, ts.URL+remotewire.SessionPath("s1", remotewire.RecordsSuffix), nil, &after)
	assertRecordBytes(t, "records after refused requests", after.Records, initial.Records)
	var renewed remotewire.RenewResponse
	callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionPath("s1", remotewire.RenewSuffix), remotewire.RenewRequest{Token: grant.Token, TTLMS: 60_000}, &renewed)
	if renewed.ExpiresAt.IsZero() {
		t.Fatal("the lease was changed by a refused request: renew returned no expiry")
	}

	// The body of an unauthorized request never reaches the JSON decoder.
	status, body = doRequest(t, client, http.MethodPost, ts.URL+remotewire.SessionsPath, []byte("not json"), "")
	env = decodeEnvelope(t, body)
	if status != http.StatusUnauthorized || env.Error == nil || env.Error.Code != remotewire.CodeUnauthorized {
		t.Fatalf("an unauthorized malformed body returned status %d body %s, want 401", status, body)
	}
}

func assertRecordBytes(t *testing.T, what string, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s has %d records, want %d", what, len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("%s record %d = %q, want %q", what, i, got[i], want[i])
		}
	}
}
