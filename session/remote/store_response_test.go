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

func TestAnEmptyResultObjectIsRejectedForCollectionReads(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		method string
		suffix string
		run    func(t *testing.T, env *testEnv, transport *faultTransport) error
	}{
		{
			name:   "list",
			method: remotewire.MethodList,
			suffix: remotewire.SessionsPath,
			run: func(t *testing.T, env *testEnv, transport *faultTransport) error {
				s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
				_, err := s.List(ctx)
				return err
			},
		},
		{
			name:   "read records",
			method: remotewire.MethodRecords,
			suffix: remotewire.RecordsSuffix,
			run: func(t *testing.T, env *testEnv, transport *faultTransport) error {
				s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
				createSession(t, s, "s1")
				_, err := s.ReadRecords(ctx)
				return err
			},
		},
		{
			name:   "pending",
			method: remotewire.MethodRecords,
			suffix: remotewire.RecordsSuffix,
			run: func(t *testing.T, env *testEnv, transport *faultTransport) error {
				s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
				_, err := s.Pending(ctx, "s1")
				return err
			},
		},
		{
			name:   "prune",
			method: remotewire.MethodPrune,
			suffix: remotewire.PrunePath,
			run: func(t *testing.T, env *testEnv, transport *faultTransport) error {
				s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
				result, err := s.Prune(ctx, session.Policy{Keep: 1})
				if result != nil {
					t.Fatalf("Prune returned %+v with the error", result)
				}
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == tc.method && strings.HasSuffix(req.URL.EscapedPath(), tc.suffix) {
					return response(req, http.StatusOK, `{"ok":true,"result":{}}`), nil
				}
				return next(req)
			})
			err := tc.run(t, env, transport)
			requireCode(t, err, session.CodeStoreError)
			if got := countMethodSuffix(transport, tc.method, tc.suffix); got != 1 {
				t.Fatalf("%s %s requests = %d, want 1 (no retry)", tc.method, tc.suffix, got)
			}
		})
	}
}

func TestAPruneResultMissingAFieldIsRejected(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "missing deleted",
			body: `{"ok":true,"result":{"skipped":[],"removed":[]}}`,
		},
		{
			name: "missing skipped",
			body: `{"ok":true,"result":{"deleted":[],"removed":[]}}`,
		},
		{
			name: "missing removed",
			body: `{"ok":true,"result":{"deleted":[],"skipped":[]}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == remotewire.MethodPrune && strings.HasSuffix(req.URL.EscapedPath(), remotewire.PrunePath) {
					return response(req, http.StatusOK, tc.body), nil
				}
				return next(req)
			})
			s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			result, err := s.Prune(context.Background(), session.Policy{Keep: 1})
			requireCode(t, err, session.CodeStoreError)
			if result != nil {
				t.Fatalf("Prune returned %+v with the error", result)
			}
			if got := transport.CountSuffix(remotewire.PrunePath); got != 1 {
				t.Fatalf("prune requests = %d, want 1 (no retry)", got)
			}
		})
	}
}

func TestExplicitNullAndEmptyCollectionsAreValidResults(t *testing.T) {
	ctx := context.Background()
	bodies := []string{
		`{"records":null}`,
		`{"records":[]}`,
	}
	t.Run("list", func(t *testing.T) {
		for _, body := range []string{
			`{"ok":true,"result":{"sessions":null}}`,
			`{"ok":true,"result":{"sessions":[]}}`,
		} {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == remotewire.MethodList && strings.HasSuffix(req.URL.EscapedPath(), remotewire.SessionsPath) {
					return response(req, http.StatusOK, body), nil
				}
				return next(req)
			})
			s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			got, err := s.List(ctx)
			if err != nil {
				t.Fatalf("List with %s: %v", body, err)
			}
			if len(got) != 0 {
				t.Fatalf("List with %s = %+v, want no sessions", body, got)
			}
		}
	})
	t.Run("read records", func(t *testing.T) {
		for _, body := range bodies {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == remotewire.MethodRecords && strings.HasSuffix(req.URL.EscapedPath(), remotewire.RecordsSuffix) {
					return response(req, http.StatusOK, `{"ok":true,"result":`+body+`}`), nil
				}
				return next(req)
			})
			s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			createSession(t, s, "s1")
			got, err := s.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("ReadRecords with %s: %v", body, err)
			}
			if len(got) != 0 {
				t.Fatalf("ReadRecords with %s returned %d records, want none", body, len(got))
			}
		}
	})
	t.Run("prune", func(t *testing.T) {
		for _, body := range []string{
			`{"ok":true,"result":{"deleted":null,"skipped":null,"removed":null}}`,
			`{"ok":true,"result":{"deleted":[],"skipped":[],"removed":[]}}`,
		} {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == remotewire.MethodPrune && strings.HasSuffix(req.URL.EscapedPath(), remotewire.PrunePath) {
					return response(req, http.StatusOK, body), nil
				}
				return next(req)
			})
			s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			result, err := s.Prune(ctx, session.Policy{Keep: 1})
			if err != nil {
				t.Fatalf("Prune with %s: %v", body, err)
			}
			if len(result.Deleted) != 0 || len(result.Skipped) != 0 || len(result.Removed) != 0 {
				t.Fatalf("Prune with %s = %+v, want no deletions, skips or removals", body, result)
			}
		}
	})
}

func TestAPruneWhoseResultIsReplacedByAnEmptyObjectDoesNotReplay(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	seed := env.newStore(t)
	createSession(t, seed, "s1")
	if err := seed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	createSession(t, seed, "s2")
	if err := seed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	transport := newFaultTransport()
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if req.Method == remotewire.MethodPrune && strings.HasSuffix(req.URL.EscapedPath(), remotewire.PrunePath) {
			committed, err := next(req)
			if err != nil {
				return nil, err
			}
			committed.Body.Close()
			return response(req, http.StatusOK, `{"ok":true,"result":{}}`), nil
		}
		return next(req)
	})
	s := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
	result, err := s.Prune(ctx, session.Policy{Keep: 1})
	requireCode(t, err, session.CodeStoreError)
	if result != nil {
		t.Fatalf("Prune returned %+v with the error", result)
	}
	if got := transport.CountSuffix(remotewire.PrunePath); got != 1 {
		t.Fatalf("prune requests = %d, want exactly 1 (no replay)", got)
	}
	persisted, err := env.svc.service.List(ctx)
	if err != nil {
		t.Fatalf("service List: %v", err)
	}
	if len(persisted) != 1 {
		t.Fatalf("persisted sessions = %d, want 1 after the committed prune", len(persisted))
	}
}

// countMethodSuffix counts the requests a transport saw for one method
// and path suffix.
func countMethodSuffix(transport *faultTransport, method, suffix string) int {
	count := 0
	for _, req := range transport.Requests() {
		if strings.HasPrefix(req, method+" ") && strings.HasSuffix(req, suffix) {
			count++
		}
	}
	return count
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
