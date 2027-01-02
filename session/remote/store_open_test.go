package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// countingTransport counts requests and fails every one.
type countingTransport struct {
	count atomic.Int64
}

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.count.Add(1)
	return nil, errTransport
}

func TestAMissingTokenOrURLIsAnOpenError(t *testing.T) {
	tests := []struct {
		name  string
		url   string
		token string
	}{
		{name: "empty token", url: "http://127.0.0.1:1", token: ""},
		{name: "blank token", url: "http://127.0.0.1:1", token: "   "},
		{name: "empty url", url: "", token: "tok"},
		{name: "invalid scheme", url: "ftp://127.0.0.1:1", token: "tok"},
		{name: "url without host", url: "http:///v1", token: "tok"},
		{name: "url with userinfo", url: "http://user:pass@127.0.0.1:1", token: "tok"},
		{name: "url with query", url: "http://127.0.0.1:1?x=1", token: "tok"},
		{name: "url with fragment", url: "http://127.0.0.1:1#frag", token: "tok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &countingTransport{}
			_, err := New(tt.url, tt.token, WithHTTPClient(&http.Client{Transport: transport}))
			if err == nil {
				t.Fatalf("New(%q, %q) succeeded, want a store error", tt.url, tt.token)
			}
			var storeErr *session.Error
			if !errors.As(err, &storeErr) || storeErr.Code != session.CodeStoreError {
				t.Fatalf("error = %v, want *session.Error with code %q", err, session.CodeStoreError)
			}
			if n := transport.count.Load(); n != 0 {
				t.Fatalf("New sent %d requests, want 0", n)
			}
		})
	}
}

func TestConstructingAStorePermitsAnyHostAndScheme(t *testing.T) {
	for _, rawURL := range []string{
		"http://store.example:8080",
		"http://192.0.2.10:8080",
		"http://[2001:db8::1]:8080",
		"https://store.example:8443",
	} {
		t.Run(rawURL, func(t *testing.T) {
			transport := &countingTransport{}
			s, err := New(rawURL, "tok", WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatalf("New(%q) = %v, want a store", rawURL, err)
			}
			defer s.Close()
			if n := transport.count.Load(); n != 0 {
				t.Fatalf("New sent %d requests, want 0", n)
			}
		})
	}
}

// schemeTransport records every request's URL scheme and forwards it.
type schemeTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	seen []string
}

func (t *schemeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.seen = append(t.seen, req.URL.Scheme)
	t.mu.Unlock()
	return t.base.RoundTrip(req)
}

func (t *schemeTransport) Schemes() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.seen...)
}

func TestANonLoopbackPlaintextStoreReachesTheServiceOverHTTP(t *testing.T) {
	svc := newTestService(t, newTestClock())
	target := strings.TrimPrefix(svc.url, "http://")
	transport := newFaultTransport()
	var mu sync.Mutex
	var schemes, hosts []string
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		mu.Lock()
		schemes = append(schemes, req.URL.Scheme)
		hosts = append(hosts, req.URL.Hostname())
		mu.Unlock()
		clone := req.Clone(req.Context())
		clone.URL.Host = target
		return next(clone)
	})
	s, err := New("http://store.example:8080", testToken,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if _, err := s.List(context.Background()); err != nil {
		t.Fatalf("List over a non-loopback plaintext URL: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(schemes) == 0 {
		t.Fatal("List sent no request")
	}
	for i := range schemes {
		if schemes[i] != "http" || hosts[i] != "store.example" {
			t.Fatalf("request %d used %s://%s, want http://store.example", i, schemes[i], hosts[i])
		}
	}
}

func TestAnHTTPSStoreUsesTLSWithTrustedCertificates(t *testing.T) {
	svc, client := newTestTLSService(t, newTestClock())
	transport := &schemeTransport{base: client.Transport}
	s, err := New(svc.url, testToken,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if _, err := s.List(context.Background()); err != nil {
		t.Fatalf("List over HTTPS: %v", err)
	}
	schemes := transport.Schemes()
	if len(schemes) == 0 {
		t.Fatal("List sent no request")
	}
	for i, scheme := range schemes {
		if scheme != "https" {
			t.Fatalf("request %d used scheme %q, want https", i, scheme)
		}
	}
}

func TestAnHTTPSStoreDoesNotFallBackToPlaintext(t *testing.T) {
	var hits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true,"result":{"sessions":[]}}`))
	}))
	defer plain.Close()
	httpsURL := strings.Replace(plain.URL, "http://", "https://", 1)
	transport := &schemeTransport{base: http.DefaultTransport}
	s, err := New(httpsURL, testToken,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	_, err = s.List(context.Background())
	requireCode(t, err, session.CodeStoreError)
	if n := hits.Load(); n != 0 {
		t.Fatalf("the plaintext endpoint served %d requests, want 0", n)
	}
	schemes := transport.Schemes()
	if len(schemes) == 0 {
		t.Fatal("List sent no request")
	}
	for i, scheme := range schemes {
		if scheme != "https" {
			t.Fatalf("request %d used scheme %q, want https", i, scheme)
		}
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true,"result":{"sessions":[]}}`))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/sessions", http.StatusFound)
	}))
	defer redirector.Close()

	s, err := New(redirector.URL, testToken)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if _, err := s.List(context.Background()); err == nil {
		t.Fatalf("List succeeded across a redirect")
	}
	if n := targetHits.Load(); n != 0 {
		t.Fatalf("the redirect target received %d requests, want 0", n)
	}
}

func TestStoreOperationsMapToTheService(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t)
	createSession(t, a, "s1")
	if err := a.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	meta, err := a.Metadata(ctx, "s1")
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if meta.SessionID != "s1" {
		t.Fatalf("Metadata session id = %q, want s1", meta.SessionID)
	}
	if _, err := a.Metadata(ctx, "missing"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("Metadata of a missing session error = %v, want not found", err)
	}
	list, err := a.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != "s1" || !list[0].Locked {
		t.Fatalf("List = %+v, want s1 locked by the open lease", list)
	}
	pending, err := a.Pending(ctx, "s1")
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending.Runs) != 1 || pending.Runs[0].RunID != "r1" {
		t.Fatalf("Pending runs = %+v, want the open r1 run", pending.Runs)
	}
	if _, err := a.Prune(ctx, session.Policy{}); !errors.Is(err, session.ErrNoPolicy) {
		t.Fatalf("Prune without a policy error = %v, want no policy", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	b := env.newStore(t)
	createSession(t, b, "s2")
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	dry, err := b.Prune(ctx, session.Policy{Keep: 1, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run Prune: %v", err)
	}
	if len(dry.Deleted) != 1 {
		t.Fatalf("dry-run Prune deleted %d sessions, want 1 listed", len(dry.Deleted))
	}
	if got, err := b.List(ctx); err != nil || len(got) != 2 {
		t.Fatalf("sessions after the dry run = %+v, %v, want both", got, err)
	}
	real, err := b.Prune(ctx, session.Policy{Keep: 1})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(real.Deleted) != 1 {
		t.Fatalf("Prune deleted %d sessions, want 1", len(real.Deleted))
	}
	if got, err := b.List(ctx); err != nil || len(got) != 1 {
		t.Fatalf("sessions after the prune = %+v, %v, want one", got, err)
	}
}

func TestTheRemoteStoreIsNotADirStore(t *testing.T) {
	s, err := New("http://127.0.0.1:1", testToken)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if _, ok := any(s).(session.DirStore); ok {
		t.Fatal("the remote store implements session.DirStore, want a store with no directory")
	}
	if dir := session.StoreDir(s); dir != "" {
		t.Fatalf("StoreDir = %q, want the empty string", dir)
	}
}

func TestAnUnreachableRemoteStoreNeverFallsBack(t *testing.T) {
	dir := t.TempDir()
	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()

	s, err := New(url, testToken)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	if _, err := s.Create(ctx, createdRecord("s1")); !errors.Is(err, &session.Error{Code: session.CodeStoreError}) {
		t.Fatalf("Create error = %v, want a store error", err)
	}
	if _, err := s.Load(ctx, "s1"); !errors.Is(err, &session.Error{Code: session.CodeStoreError}) {
		t.Fatalf("Load error = %v, want a store error", err)
	}
	if _, err := s.List(ctx); !errors.Is(err, &session.Error{Code: session.CodeStoreError}) {
		t.Fatalf("List error = %v, want a store error", err)
	}
	if _, err := s.Prune(ctx, session.Policy{Keep: 1}); !errors.Is(err, &session.Error{Code: session.CodeStoreError}) {
		t.Fatalf("Prune error = %v, want a store error", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the temporary session directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("the session directory holds %d entries, want none", len(entries))
	}
}

func TestACanceledOperationLeavesTheOpenSessionIntact(t *testing.T) {
	env := newTestEnv(t)
	a := env.newStore(t)
	createSession(t, a, "s1")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < 50; i++ {
		if _, err := a.Create(canceled, createdRecord("other")); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Create %d = %v, want context.Canceled", i, err)
		}
		if _, err := a.Load(canceled, "s1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Load %d = %v, want context.Canceled", i, err)
		}
		if err := a.Flush(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Flush %d = %v, want context.Canceled", i, err)
		}
	}
	if err := a.Append(context.Background(), note("kept")); err != nil {
		t.Fatalf("Append after the canceled operations: %v", err)
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != 2 {
		t.Fatalf("the service holds %d records, want the header and one append", got)
	}

	unopened := env.newStore(t)
	for i := 0; i < 50; i++ {
		if err := unopened.Flush(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("Flush on an unopened store %d = %v, want context.Canceled", i, err)
		}
	}
}

func TestACreateAcknowledgementDelayedBeyondTheLeaseIsRefused(t *testing.T) {
	serviceClock := newTestClock()
	leaseClock := newTestClock()
	svc := newTestService(t, serviceClock)
	transport := newFaultTransport()
	created := make(chan struct{}, 1)
	gate := make(chan struct{})
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if req.Method == remotewire.MethodCreate && strings.HasSuffix(req.URL.EscapedPath(), remotewire.SessionsPath) {
			resp, err := next(req)
			if err != nil {
				return nil, err
			}
			created <- struct{}{}
			<-gate
			return resp, nil
		}
		return next(req)
	})
	a := openStore(t, svc.url, leaseClock,
		WithClock(leaseClock.Now),
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, leaseClock)),
	)
	result := make(chan error, 1)
	go func() {
		_, err := a.Create(context.Background(), createdRecord("s1"))
		result <- err
	}()
	waitValue(t, created, "the committed create")
	leaseClock.Advance(60 * time.Millisecond)
	close(gate)
	requireLeaseLost(t, waitValue(t, result, "the delayed create acknowledgement"))
	if err := a.Flush(context.Background()); err != nil {
		t.Fatalf("Flush after the refused create = %v, want nil with no open session", err)
	}
	if a.LeaseLost() != nil {
		t.Fatal("the refused create published an open session")
	}
	b := openStore(t, svc.url, leaseClock,
		WithClock(leaseClock.Now),
		WithHTTPClient(&http.Client{}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, leaseClock)),
	)
	if _, err := b.Load(context.Background(), "s1"); err != nil {
		t.Fatalf("the next worker's Load: %v", err)
	}
}

func TestMalformedCredentialBearingURLsNeverLeakSecrets(t *testing.T) {
	tests := []struct {
		name   string
		url    string
		secret string
	}{
		{name: "malformed userinfo", url: "http://user:s3cret@127.0.0.1:1/%zz", secret: "s3cret"},
		{name: "malformed query", url: "http://127.0.0.1:1/?token=topsecret\x7f", secret: "topsecret"},
		{name: "userinfo", url: "http://user:s3cret@127.0.0.1:1", secret: "s3cret"},
		{name: "query", url: "http://127.0.0.1:1/?token=topsecret", secret: "topsecret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.url, "tok")
			if err == nil {
				t.Fatalf("New(%q) succeeded, want a store error", tt.url)
			}
			var storeErr *session.Error
			if !errors.As(err, &storeErr) || storeErr.Code != session.CodeStoreError {
				t.Fatalf("error = %v, want *session.Error with code %q", err, session.CodeStoreError)
			}
			for _, formatted := range []string{
				err.Error(),
				fmt.Sprintf("%v", err),
				fmt.Sprintf("%+v", err),
				fmt.Sprintf("%#v", err),
			} {
				if strings.Contains(formatted, tt.secret) {
					t.Fatalf("formatted error %q discloses the credential", formatted)
				}
			}
		})
	}
}
