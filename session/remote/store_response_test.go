package remote

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

func TestAMalformedMetadataResultIsRejected(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "null result",
			status: http.StatusOK,
			body:   `{"ok":true,"result":null}`,
		},
		{
			name:   "empty result object",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{}}`,
		},
		{
			name:   "missing identity",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{"metadata":{"session_id":""}}}`,
		},
		{
			name:   "foreign identity",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{"metadata":{"session_id":"other"}}}`,
		},
		{
			name:   "gateway error without ok",
			status: http.StatusBadGateway,
			body:   `{"error":{"code":"upstream_timeout","message":"the upstream timed out"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == remotewire.MethodMetadata && strings.HasSuffix(req.URL.EscapedPath(), "/sessions/s1") {
					return response(req, tc.status, tc.body), nil
				}
				return next(req)
			})
			s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			meta, err := s.Metadata(context.Background(), "s1")
			requireCode(t, err, session.CodeStoreError)
			if meta.SessionID != "" {
				t.Fatalf("Metadata returned session id %q with the error", meta.SessionID)
			}
			if got := len(transport.Requests()); got != 1 {
				t.Fatalf("metadata requests = %d, want 1 (no retry)", got)
			}
		})
	}
}

func TestAMalformedForkResultIsRejected(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "null result",
			status: http.StatusOK,
			body:   `{"ok":true,"result":null}`,
		},
		{
			name:   "empty result object",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{}}`,
		},
		{
			name:   "missing identity",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{"metadata":{"session_id":""}}}`,
		},
		{
			name:   "invalid identity",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{"metadata":{"session_id":"bad/id"}}}`,
		},
		{
			name:   "source identity",
			status: http.StatusOK,
			body:   `{"ok":true,"result":{"metadata":{"session_id":"s1"}}}`,
		},
		{
			name:   "gateway error without ok",
			status: http.StatusBadGateway,
			body:   `{"error":{"code":"upstream_timeout","message":"the upstream timed out"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if strings.HasSuffix(req.URL.EscapedPath(), remotewire.ForkSuffix) {
					return response(req, tc.status, tc.body), nil
				}
				return next(req)
			})
			s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			meta, err := s.Fork(context.Background(), "s1", 0, core.BuildInfo{Name: "fork-test"})
			requireCode(t, err, session.CodeStoreError)
			if meta.SessionID != "" {
				t.Fatalf("Fork returned session id %q with the error", meta.SessionID)
			}
			if got := transport.CountSuffix(remotewire.ForkSuffix); got != 1 {
				t.Fatalf("fork requests = %d, want 1 (no retry)", got)
			}
		})
	}
}
