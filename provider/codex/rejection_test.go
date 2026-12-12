package codex_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/codex"
)

const expiredBody = `{"error":{"code":"token_expired","message":"expired"}}`

func TestOnlyAnExplicitPreStream401CanRefreshCodex(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		attempts int
	}{
		{"other code", 401, `{"error":{"code":"invalid_token","message":"token_expired"}}`, 3},
		{"message only", 401, `{"error":{"message":"token_expired"}}`, 3},
		{"forbidden", 403, expiredBody, 3},
		{"JSON in a 200", 200, expiredBody, 3},
		{"after output", 200, frame(`{"type":"response.output_text.delta","delta":"partial"}`) + frame(`{"type":"error","code":"token_expired"}`), 3},
		{"retry disabled", 401, expiredBody, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			tr := newTransport(srv.URL, func(o *codex.Options) {
				o.ModelInfo.Retry = &core.Retry{Attempts: tc.attempts, BackoffMS: []int{1}}
				o.RefreshRejected = func(context.Context, codex.Credential) (codex.Credential, error) {
					t.Fatal("unexpected credential refresh")
					return codex.Credential{}, nil
				}
			})
			reader, _, err := tr.Stream(t.Context(), core.ChatRequest{Messages: []core.Message{core.NewTextMessage(core.RoleUser, "hi")}})
			if tc.name == "after output" && err != nil {
				t.Fatalf("stream failed before delivering the partial answer: %v", err)
			}
			if err == nil {
				defer reader.Close()
				var events []core.StreamItem
				events, err = readUntilFailure(t, reader)
				if len(events) == 0 || events[0].Kind != "delta" {
					t.Error("did not receive the partial answer")
				}
			}
			if err == nil || requests.Load() != 1 {
				t.Errorf("wanted one failed request, got %d requests and %v", requests.Load(), err)
			}
		})
	}
}

func TestCodexDoesNotSendAnUnusableReplacement(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement codex.Credential
		cancel      bool
	}{
		{name: "different account", replacement: codex.Credential{Token: "new", AccountID: "other"}},
		{name: "rejected token", replacement: codex.Credential{Token: "test-token", AccountID: "acct-1"}},
		{name: "cancelled refresh", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(401)
				_, _ = io.WriteString(w, expiredBody)
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var refreshes int
			tr := newTransport(srv.URL, func(o *codex.Options) {
				o.RefreshRejected = func(ctx context.Context, _ codex.Credential) (codex.Credential, error) {
					refreshes++
					if tc.cancel {
						cancel()
					}
					return tc.replacement, ctx.Err()
				}
			})
			_, _, err := tr.Stream(ctx, core.ChatRequest{Messages: []core.Message{core.NewTextMessage(core.RoleUser, "hi")}})
			if err == nil || errors.Is(err, context.Canceled) != tc.cancel || requests.Load() != 1 || refreshes != 1 {
				t.Errorf("got %d requests, %d refreshes and %v", requests.Load(), refreshes, err)
			}
		})
	}
}

func TestCodexRefreshIsSingleShotAcrossTransientRetries(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n > 1 && (r.Header.Get("Authorization") != "Bearer replacement" || r.Header.Get("chatgpt-account-id") != "acct-1") {
			t.Error("retry changed credentials after recovery")
		}
		if n == 2 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(401)
		_, _ = io.WriteString(w, expiredBody)
	}))
	defer srv.Close()
	var refreshes int
	var attempts []core.Attempt
	current := codex.Credential{Token: "test-token", AccountID: "acct-1"}
	tr := newTransport(srv.URL, func(o *codex.Options) {
		o.Credentials = func(context.Context) (codex.Credential, error) { return current, nil }
		o.ModelInfo.Retry = &core.Retry{Attempts: 5, BackoffMS: []int{1}}
		o.OnAttempt = func(a core.Attempt) { attempts = append(attempts, a) }
		o.RefreshRejected = func(_ context.Context, rejected codex.Credential) (codex.Credential, error) {
			refreshes++
			if rejected.Token != "test-token" || rejected.AccountID != "acct-1" {
				t.Error("the callback did not receive the sent credential")
			}
			current = codex.Credential{Token: "other-token", AccountID: "other-account"}
			return codex.Credential{Token: "replacement", AccountID: rejected.AccountID}, nil
		}
	})
	_, _, err := tr.Stream(t.Context(), core.ChatRequest{Messages: []core.Message{core.NewTextMessage(core.RoleUser, "hi")}})
	var failure *core.ProviderError
	if !errors.As(err, &failure) || failure.Kind != core.ProviderKindAuthFailed || !strings.Contains(failure.Message, "poo login codex") {
		t.Errorf("wanted a terminal sign-in error, got %v", err)
	}
	if refreshes != 1 || requests.Load() != 3 || len(attempts) != 3 || !attempts[0].Retried || !attempts[1].Retried || attempts[2].Retried {
		t.Errorf("got %d refreshes, %d requests, attempts: %+v", refreshes, requests.Load(), attempts)
	}
}
