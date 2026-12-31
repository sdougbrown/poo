package remote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/session"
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
		{name: "non-loopback plaintext", url: "http://example.com", token: "tok"},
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
