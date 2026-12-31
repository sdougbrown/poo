package remote

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

func TestALostAppendResponseRetriesWithoutDuplicating(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	var mu sync.Mutex
	appends := 0
	var bodies [][]byte
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			body := requestBody(t, req)
			mu.Lock()
			appends++
			n := appends
			bodies = append(bodies, body)
			mu.Unlock()
			resp, err := next(req)
			if err != nil {
				return nil, err
			}
			if n == 1 {
				// The service committed the batch; its response is lost.
				resp.Body.Close()
				return nil, errTransport
			}
			return resp, nil
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
	)
	createSession(t, a, "s1")
	if err := a.Append(ctx, note("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if appends != 2 {
		t.Fatalf("append attempts = %d, want 2", appends)
	}
	if len(bodies) != 2 || string(bodies[0]) != string(bodies[1]) {
		t.Fatalf("append retry bodies = %q, want the identical batch body", bodies)
	}
	lines := serviceRecords(t, env.svc, "s1")
	if got := recordSeqs(t, lines); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("stored sequences = %v, want [1 2] with one copy", got)
	}
	if err := a.Append(ctx, note("r1")); err != nil {
		t.Fatalf("second Append: %v", err)
	}
	if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
		t.Fatalf("stored sequences after the second append = %v, want 1..3", got)
	}
}

func TestAnAppendThatNeverReachedTheServiceIsRetried(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	var mu sync.Mutex
	appends := 0
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			mu.Lock()
			appends++
			n := appends
			mu.Unlock()
			if n == 1 {
				return nil, errTransport
			}
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
	)
	createSession(t, a, "s1")
	if err := a.Append(ctx, note("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if appends != 2 {
		t.Fatalf("append attempts = %d, want 2", appends)
	}
	lines := serviceRecords(t, env.svc, "s1")
	if got := recordSeqs(t, lines); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("stored sequences = %v, want [1 2] stored once", got)
	}
}

func TestAppendDoesNotRetryALeaseLostRefusal(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			return response(req, http.StatusConflict, `{"ok":false,"error":{"code":"lease_lost","message":"the lease was lost"}}`), nil
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
	)
	createSession(t, a, "s1")
	lost := a.LeaseLost()
	if err := a.Append(ctx, note("r1")); !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("Append error = %v, want lease lost", err)
	}
	if appends := transport.CountSuffix(remotewire.AppendSuffix); appends != 1 {
		t.Fatalf("append attempts = %d, want 1", appends)
	}
	waitClosed(t, lost, "the refused lease's loss")
}

func TestAnAmbiguousAppendRequiresAFreshLoad(t *testing.T) {
	t.Run("lost response on every attempt", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				resp, err := next(req)
				if err != nil {
					return nil, err
				}
				resp.Body.Close()
				return nil, errTransport
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
		)
		createSession(t, a, "s1")
		err := a.Append(ctx, note("r1"))
		requireCode(t, err, session.CodeStoreError)
		if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
			t.Fatalf("append attempts = %d, want 3", attempts)
		}
		if flushErr := a.Flush(ctx); flushErr == nil || flushErr.Error() != err.Error() {
			t.Fatalf("Flush after the unresolved commit = %v, want %v", flushErr, err)
		}
		if err2 := a.Append(ctx, note("r2")); err2 == nil || err2.Error() != err.Error() {
			t.Fatalf("Append after the unresolved commit = %v, want %v", err2, err)
		}
		if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
			t.Fatalf("append attempts after the unresolved commit = %d, want 3", attempts)
		}

		b := env.newStore(t)
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("fresh Load: %v", err)
		}
		if len(loaded.Records) != 2 || loaded.Records[1].Meta().Seq != 2 {
			t.Fatalf("fresh Load records = %v, want the header and one copy of the batch", recordNames(loaded.Records))
		}
		if err := b.Append(ctx, note("r2")); err != nil {
			t.Fatalf("Append after the fresh Load: %v", err)
		}
		if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
			t.Fatalf("stored sequences after the reconcile = %v, want 1..3", got)
		}
	})

	t.Run("cancellation after commit", func(t *testing.T) {
		env := newTestEnv(t)
		transport := newFaultTransport()
		committed := make(chan struct{}, 1)
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				if _, err := next(req); err != nil {
					return nil, err
				}
				committed <- struct{}{}
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
		)
		createSession(t, a, "s1")
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- a.Append(ctx, note("r1")) }()
		waitValue(t, committed, "the committed batch")
		cancel()
		err := waitValue(t, errCh, "the canceled append")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Append error = %v, want context.Canceled", err)
		}
		if flushErr := a.Flush(context.Background()); flushErr == nil || !errors.Is(flushErr, context.Canceled) {
			t.Fatalf("Flush error = %v, want the unresolved cancel", flushErr)
		}
		b := env.newStore(t)
		loaded, err := b.Load(context.Background(), "s1")
		if err != nil {
			t.Fatalf("fresh Load: %v", err)
		}
		if len(loaded.Records) != 2 {
			t.Fatalf("fresh Load records = %v, want header plus one copy", recordNames(loaded.Records))
		}
	})

	t.Run("truncated 200 is retried", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		var mu sync.Mutex
		appends := 0
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				mu.Lock()
				appends++
				n := appends
				mu.Unlock()
				resp, err := next(req)
				if err != nil {
					return nil, err
				}
				if n == 1 {
					resp.Body.Close()
					return responseWithBody(req, http.StatusOK, &truncatedBody{data: []byte(`{"ok":true,"result":{"next_seq":2}}`)}), nil
				}
				return resp, nil
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
		)
		createSession(t, a, "s1")
		if err := a.Append(ctx, note("r1")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if appends != 2 {
			t.Fatalf("append attempts = %d, want 2", appends)
		}
		lines := serviceRecords(t, env.svc, "s1")
		if got := recordSeqs(t, lines); len(got) != 2 || got[1] != 2 {
			t.Fatalf("stored sequences = %v, want [1 2] stored once", got)
		}
	})

	t.Run("invalid next_seq is retried and reconciled by a fresh Load", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				resp, err := next(req)
				if err != nil {
					return nil, err
				}
				resp.Body.Close()
				return response(req, http.StatusOK, `{"ok":true,"result":{"next_seq":99}}`), nil
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
		)
		createSession(t, a, "s1")
		err := a.Append(ctx, note("r1"))
		requireCode(t, err, session.CodeStoreError)
		if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
			t.Fatalf("append attempts = %d, want 3", attempts)
		}
		b := env.newStore(t)
		loaded, err := b.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("fresh Load: %v", err)
		}
		if len(loaded.Records) != 2 {
			t.Fatalf("fresh Load records = %v, want header plus one copy", recordNames(loaded.Records))
		}
		if err := b.Append(ctx, note("r2")); err != nil {
			t.Fatalf("Append after the fresh Load: %v", err)
		}
		if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
			t.Fatalf("stored sequences after the reconcile = %v, want 1..3", got)
		}
	})

	t.Run("a typed refusal is not retried even at status 500", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				return response(req, http.StatusInternalServerError, `{"ok":false,"error":{"code":"store_error","message":"the store failed"}}`), nil
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
		)
		createSession(t, a, "s1")
		err := a.Append(ctx, note("r1"))
		requireCode(t, err, session.CodeStoreError)
		if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 1 {
			t.Fatalf("append attempts = %d, want 1", attempts)
		}
		if err := a.Flush(ctx); err != nil {
			t.Fatalf("Flush after an authoritative refusal: %v", err)
		}
		transport.SetHandler(nil)
		if err := a.Append(ctx, note("r1")); err != nil {
			t.Fatalf("Append after the refusal: %v", err)
		}
		if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 2 || got[1] != 2 {
			t.Fatalf("stored sequences = %v, want [1 2]", got)
		}
	})
}

func TestAMalformedSuccessResponseIsAmbiguous(t *testing.T) {
	cases := []struct {
		name    string
		malform func(*http.Request) *http.Response
	}{
		{
			name: "malformed JSON with clean EOF",
			malform: func(req *http.Request) *http.Response {
				return response(req, http.StatusOK, `{"ok":true,"result":`)
			},
		},
		{
			name: "empty envelope",
			malform: func(req *http.Request) *http.Response {
				return response(req, http.StatusOK, `{}`)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+" is retried after commit", func(t *testing.T) {
			env := newTestEnv(t)
			ctx := context.Background()
			transport := newFaultTransport()
			var mu sync.Mutex
			appends := 0
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
					mu.Lock()
					appends++
					n := appends
					mu.Unlock()
					if n == 1 {
						resp, err := next(req)
						if err != nil {
							return nil, err
						}
						resp.Body.Close()
						return tc.malform(req), nil
					}
				}
				return next(req)
			})
			a := env.newStore(t,
				WithHTTPClient(&http.Client{Transport: transport}),
				WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
			)
			createSession(t, a, "s1")
			if err := a.Append(ctx, note("r1")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if appends != 2 {
				t.Fatalf("append attempts = %d, want 2", appends)
			}
			if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 2 || got[1] != 2 {
				t.Fatalf("stored sequences = %v, want [1 2] stored once", got)
			}
			if err := a.Append(ctx, note("r2")); err != nil {
				t.Fatalf("Append after the retry: %v", err)
			}
			if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
				t.Fatalf("stored sequences after the next append = %v, want 1..3", got)
			}
		})

		t.Run(tc.name+" fences on exhaustion", func(t *testing.T) {
			env := newTestEnv(t)
			ctx := context.Background()
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
					resp, err := next(req)
					if err != nil {
						return nil, err
					}
					resp.Body.Close()
					return tc.malform(req), nil
				}
				return next(req)
			})
			a := env.newStore(t,
				WithHTTPClient(&http.Client{Transport: transport}),
				WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
			)
			createSession(t, a, "s1")
			err := a.Append(ctx, note("r1"))
			requireCode(t, err, session.CodeStoreError)
			if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
				t.Fatalf("append attempts = %d, want 3", attempts)
			}
			if flushErr := a.Flush(ctx); flushErr == nil || flushErr.Error() != err.Error() {
				t.Fatalf("Flush after the unresolved commit = %v, want %v", flushErr, err)
			}
			if err2 := a.Append(ctx, note("r2")); err2 == nil || err2.Error() != err.Error() {
				t.Fatalf("Append after the unresolved commit = %v, want %v", err2, err)
			}
			if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
				t.Fatalf("append attempts after the unresolved commit = %d, want 3", attempts)
			}
			b := env.newStore(t)
			loaded, err := b.Load(ctx, "s1")
			if err != nil {
				t.Fatalf("fresh Load: %v", err)
			}
			if len(loaded.Records) != 2 || loaded.Records[1].Meta().Seq != 2 {
				t.Fatalf("fresh Load records = %v, want the header and one copy of the batch", recordNames(loaded.Records))
			}
		})
	}
}

func TestAnInconsistentEnvelopeIsAmbiguous(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "missing ok with a coded error",
			status: http.StatusBadGateway,
			body:   `{"error":{"code":"upstream_timeout","message":"the upstream timed out"}}`,
		},
		{
			name:   "null ok with a coded error",
			status: http.StatusBadGateway,
			body:   `{"ok":null,"error":{"code":"lease_lost","message":"the upstream timed out"}}`,
		},
		{
			name:   "success envelope carrying an error",
			status: http.StatusOK,
			body:   `{"ok":true,"error":{"code":"store_error","message":"the upstream failed"},"result":{"next_seq":3}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+" is retried after commit", func(t *testing.T) {
			env := newTestEnv(t)
			ctx := context.Background()
			transport := newFaultTransport()
			var mu sync.Mutex
			appends := 0
			var bodies [][]byte
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
					body := requestBody(t, req)
					mu.Lock()
					appends++
					n := appends
					bodies = append(bodies, body)
					mu.Unlock()
					resp, err := next(req)
					if err != nil {
						return nil, err
					}
					if n == 1 {
						resp.Body.Close()
						return response(req, tc.status, tc.body), nil
					}
					return resp, nil
				}
				return next(req)
			})
			a := env.newStore(t,
				WithHTTPClient(&http.Client{Transport: transport}),
				WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
			)
			createSession(t, a, "s1")
			if err := a.Append(ctx, note("r1")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if appends != 2 {
				t.Fatalf("append attempts = %d, want 2", appends)
			}
			if len(bodies) != 2 || string(bodies[0]) != string(bodies[1]) {
				t.Fatalf("append retry bodies = %q, want the identical batch body", bodies)
			}
			if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 2 || got[1] != 2 {
				t.Fatalf("stored sequences = %v, want [1 2] stored once", got)
			}
			if err := a.Append(ctx, note("r2")); err != nil {
				t.Fatalf("Append after the retry: %v", err)
			}
			if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
				t.Fatalf("stored sequences after the next append = %v, want 1..3", got)
			}
		})

		t.Run(tc.name+" fences on exhaustion", func(t *testing.T) {
			env := newTestEnv(t)
			ctx := context.Background()
			transport := newFaultTransport()
			var mu sync.Mutex
			var bodies [][]byte
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
					body := requestBody(t, req)
					mu.Lock()
					bodies = append(bodies, body)
					mu.Unlock()
					resp, err := next(req)
					if err != nil {
						return nil, err
					}
					resp.Body.Close()
					return response(req, tc.status, tc.body), nil
				}
				return next(req)
			})
			a := env.newStore(t,
				WithHTTPClient(&http.Client{Transport: transport}),
				WithRetryPolicy(RetryPolicy{Attempts: 3, Delay: 0}),
			)
			createSession(t, a, "s1")
			err := a.Append(ctx, note("r1"))
			requireCode(t, err, session.CodeStoreError)
			if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
				t.Fatalf("append attempts = %d, want 3", attempts)
			}
			if len(bodies) != 3 {
				t.Fatalf("append retry bodies = %d, want 3", len(bodies))
			}
			for i := 1; i < len(bodies); i++ {
				if string(bodies[i]) != string(bodies[0]) {
					t.Fatalf("append attempt %d body = %q, want the identical batch body %q", i+1, bodies[i], bodies[0])
				}
			}
			if flushErr := a.Flush(ctx); flushErr == nil || flushErr.Error() != err.Error() {
				t.Fatalf("Flush after the unresolved commit = %v, want %v", flushErr, err)
			}
			if err2 := a.Append(ctx, note("r2")); err2 == nil || err2.Error() != err.Error() {
				t.Fatalf("Append after the unresolved commit = %v, want %v", err2, err)
			}
			if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 3 {
				t.Fatalf("append attempts after the unresolved commit = %d, want 3", attempts)
			}
			b := env.newStore(t)
			loaded, err := b.Load(ctx, "s1")
			if err != nil {
				t.Fatalf("fresh Load: %v", err)
			}
			if len(loaded.Records) != 2 || loaded.Records[1].Meta().Seq != 2 {
				t.Fatalf("fresh Load records = %v, want the header and one copy of the batch", recordNames(loaded.Records))
			}
			if err := b.Append(ctx, note("r2")); err != nil {
				t.Fatalf("Append after the fresh Load: %v", err)
			}
			if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
				t.Fatalf("stored sequences after the reconcile = %v, want 1..3", got)
			}
		})
	}
}

func TestATypedRefusalAfterAnAmbiguousAttemptRequiresReconciliation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	var mu sync.Mutex
	appends := 0
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			mu.Lock()
			appends++
			n := appends
			mu.Unlock()
			if n == 1 {
				resp, err := next(req)
				if err != nil {
					return nil, err
				}
				resp.Body.Close()
				return nil, errTransport
			}
			return response(req, http.StatusForbidden, `{"ok":false,"error":{"code":"unauthorized","message":"the bearer token was refused"}}`), nil
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 4, Delay: 0}),
	)
	createSession(t, a, "s1")
	err := a.Append(ctx, note("r1"))
	requireCode(t, err, session.CodeStoreError)
	if appends != 2 {
		t.Fatalf("append attempts = %d, want the retry to stop at the refusal", appends)
	}
	if flushErr := a.Flush(ctx); flushErr == nil || flushErr.Error() != err.Error() {
		t.Fatalf("Flush after the ambiguous commit and refusal = %v, want %v", flushErr, err)
	}
	if err2 := a.Append(ctx, note("r2")); err2 == nil || err2.Error() != err.Error() {
		t.Fatalf("Append after the ambiguous commit and refusal = %v, want %v", err2, err)
	}
	if attempts := transport.CountSuffix(remotewire.AppendSuffix); attempts != 2 {
		t.Fatalf("append attempts after the refusal = %d, want 2", attempts)
	}
	b := env.newStore(t)
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("fresh Load: %v", err)
	}
	if len(loaded.Records) != 2 || loaded.Records[1].Meta().Seq != 2 {
		t.Fatalf("fresh Load records = %v, want the committed append reconciled", recordNames(loaded.Records))
	}
	if err := b.Append(ctx, note("r2")); err != nil {
		t.Fatalf("Append after the fresh Load: %v", err)
	}
	if got := recordSeqs(t, serviceRecords(t, env.svc, "s1")); len(got) != 3 || got[2] != 3 {
		t.Fatalf("stored sequences after the reconcile = %v, want 1..3", got)
	}
}

func TestALaterLeaseLostRefusalAfterAnAmbiguousAttemptEstablishesLeaseLoss(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	var mu sync.Mutex
	appends := 0
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			mu.Lock()
			appends++
			n := appends
			mu.Unlock()
			if n == 1 {
				resp, err := next(req)
				if err != nil {
					return nil, err
				}
				resp.Body.Close()
				return nil, errTransport
			}
			return response(req, http.StatusConflict, `{"ok":false,"error":{"code":"lease_lost","message":"the lease was lost"}}`), nil
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 4, Delay: 0}),
	)
	createSession(t, a, "s1")
	lost := a.LeaseLost()
	requireLeaseLost(t, a.Append(ctx, note("r1")))
	if appends != 2 {
		t.Fatalf("append attempts = %d, want 2", appends)
	}
	waitClosed(t, lost, "the refused lease's loss")
	requireLeaseLost(t, a.Append(ctx, note("r2")))
	requireLeaseLost(t, a.Flush(ctx))
}
