package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/auth"
	"github.com/sdougbrown/poo/provider/codex"
)

const expiredRejection = `{"error":{"code":"token_expired","message":"live-token rt_live"}}`

// Even a replacement inside the normal refresh leeway must serve both retries.
const rotatedGrant = `{"access_token":"replacement","refresh_token":"rt_rotated","expires_in":60}`

func codexAnswer(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func rejectingCodex(t *testing.T, path string, readOnly bool, send roundTripFunc) core.ChatTransport {
	t.Helper()
	r := Runtime{Settings: &Settings{AuthFile: path, AuthReadonly: &readOnly}, httpClient: &http.Client{Transport: send}}
	transport, err := r.codexTransport(core.ModelInfo{
		API: core.APIResponses, ModelID: "gpt-6.1-sol", Endpoint: codex.DefaultEndpoint,
		Retry: &core.Retry{Attempts: 4, BackoffMS: []int{1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return transport
}

func TestCodexConcurrentRejectionsShareOneRotation(t *testing.T) {
	path := writeCodexAuthFile(t, liveCodexAuth)
	var rejected, trades, retries atomic.Int32
	bothSent := make(chan struct{})
	transport := rejectingCodex(t, path, false, func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case auth.DefaultTokenURL:
			trades.Add(1)
			if req.FormValue("refresh_token") != "rt_live" {
				t.Error("traded the wrong refresh token")
			}
			return codexAnswer(200, rotatedGrant)
		case codex.ResponsesURL(""):
			if req.Header.Get("chatgpt-account-id") != "acct_live" {
				t.Error("request changed accounts")
			}
			switch req.Header.Get("Authorization") {
			case "Bearer live-token":
				if rejected.Add(1) == 2 {
					close(bothSent)
				}
				select {
				case <-bothSent:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				return codexAnswer(401, expiredRejection)
			case "Bearer replacement":
				retries.Add(1)
				return codexAnswer(200, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
			}
		}
		return nil, errors.New("unexpected request")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			var attempts []core.Attempt
			reader, _, err := transport.Stream(ctx, core.ChatRequest{
				Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
				OnAttempt: func(a core.Attempt) { attempts = append(attempts, a) },
			})
			if err != nil {
				t.Errorf("opening the stream: %v", err)
				return
			}
			defer reader.Close()
			event, err := reader.Next()
			if err != nil || event.Kind != "delta" || event.Attempt != 2 {
				t.Errorf("wanted a delta from attempt 2, got %+v, %v", event, err)
			}
			if len(attempts) != 1 || !attempts[0].Retried || attempts[0].Number != 1 || attempts[0].Delay != 0 {
				t.Errorf("want an immediate retry, got %+v", attempts)
				return
			}
			checkCodexRejection(t, attempts[0].Err)
		})
	}
	wg.Wait()
	if rejected.Load() != 2 || retries.Load() != 2 || trades.Load() != 1 {
		t.Errorf("got %d rejections, %d retries and %d trades, want 2, 2, 1", rejected.Load(), retries.Load(), trades.Load())
	}
	stored, err := (auth.Credentials{Path: path}).Read(auth.Codex)
	if err != nil || stored.Access != "replacement" || stored.Refresh != "rt_rotated" {
		t.Errorf("did not persist the rotated pair: %v", err)
	}
}

func checkCodexRejection(t *testing.T, err error) {
	t.Helper()
	var failure *core.ProviderError
	if !errors.As(err, &failure) || failure.Kind != core.ProviderKindAuthFailed || failure.Status != 401 || failure.Code != "token_expired" {
		t.Errorf("lost the rejected credential's status or code: %v", err)
	}
	for _, secret := range []string{"live-token", "rt_live", "rt_rotated", "secret-body"} {
		if strings.Contains(fmt.Sprint(err), secret) {
			t.Errorf("auth failure disclosed %q", secret)
		}
	}
}

func TestCodexTransientFailureAfterRefreshDoesNotRotateAgain(t *testing.T) {
	path := writeCodexAuthFile(t, liveCodexAuth)
	var requests, trades int
	transport := rejectingCodex(t, path, false, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == auth.DefaultTokenURL {
			trades++
			return codexAnswer(200, rotatedGrant)
		}
		requests++
		if requests == 1 {
			return codexAnswer(401, expiredRejection)
		}
		if req.Header.Get("Authorization") != "Bearer replacement" {
			t.Error("expected the same replacement on both attempts")
		}
		if requests == 2 {
			return codexAnswer(503, `{"error":{"code":"replacement","message":"Bearer replacement"}}`)
		}
		return codexAnswer(200, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
	})
	reader, _, err := transport.Stream(t.Context(), core.ChatRequest{
		Messages: []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
		OnAttempt: func(a core.Attempt) {
			var failure *core.ProviderError
			if errors.As(a.Err, &failure) && (strings.Contains(failure.Message, "Bearer replacement") || failure.Code == "replacement") {
				t.Error("attempt report contains the replacement token")
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if requests != 3 || trades != 1 {
		t.Errorf("got %d requests and %d trades, want 3 and 1", requests, trades)
	}
}

func TestCodexForbiddenReadOnlyReplacementKeepsTheStatus(t *testing.T) {
	path := writeCodexAuthFile(t, liveCodexAuth)
	var requests int
	transport := rejectingCodex(t, path, true, func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != codex.ResponsesURL("") {
			t.Fatal("traded a read-only credential")
		}
		if requests == 1 {
			replacement := strings.Replace(liveCodexAuth, "live-token", "other-token", 1)
			if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
				t.Fatal(err)
			}
			return codexAnswer(401, expiredRejection)
		}
		if req.Header.Get("Authorization") != "Bearer other-token" {
			t.Error("did not reuse the owner's new credential")
		}
		return codexAnswer(403, `{"error":{"code":"secret-code","message":"secret-body rate limit"}}`)
	})
	_, _, err := transport.Stream(t.Context(), core.ChatRequest{Messages: []core.Message{core.NewTextMessage(core.RoleUser, "hi")}})
	var failure *core.ProviderError
	if requests != 2 || !errors.As(err, &failure) || failure.Status != 403 || failure.Kind != core.ProviderKindAuthFailed || failure.Code != "" {
		t.Fatalf("wanted a 403 without the untrusted code after two requests, got %d requests and %+v", requests, failure)
	}
	if strings.Contains(failure.Message, "secret") || !strings.Contains(failure.Message, "read-only") {
		t.Errorf("wanted safe advice for a read-only credential: %v", err)
	}
}

func TestCodexRejectedCredentialStopsSafely(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		readOnly, switchAccount bool
		grantStatus             int
		grant                   string
		requests, trades        int
		action                  string
	}{
		{name: "read only", readOnly: true, requests: 1, action: "own"},
		{name: "changed account", switchAccount: true, requests: 1, action: "poo login codex"},
		{name: "refused grant", grantStatus: 400, grant: `{"error":"invalid_grant","error_description":"secret-body"}`, requests: 1, trades: 1, action: "poo login codex"},
		{name: "replacement rejected", grantStatus: 200, grant: rotatedGrant, requests: 2, trades: 1, action: "poo login codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCodexAuthFile(t, liveCodexAuth)
			var requests, trades int
			transport := rejectingCodex(t, path, tc.readOnly, func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == auth.DefaultTokenURL {
					trades++
					return codexAnswer(tc.grantStatus, tc.grant)
				}
				requests++
				if tc.switchAccount && requests == 1 {
					other := strings.NewReplacer("acct_live", "acct_other", "live-token", "other-token").Replace(liveCodexAuth)
					if err := os.WriteFile(path, []byte(other), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return codexAnswer(401, expiredRejection)
			})
			var attempts []core.Attempt
			_, _, err := transport.Stream(t.Context(), core.ChatRequest{
				Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
				OnAttempt: func(a core.Attempt) { attempts = append(attempts, a) },
			})
			checkCodexRejection(t, err)
			if !strings.Contains(fmt.Sprint(err), tc.action) {
				t.Errorf("wanted advice containing %q, got %v", tc.action, err)
			}
			if len(attempts) == 0 || attempts[len(attempts)-1].Retried {
				t.Errorf("missing terminal report: %+v", attempts)
			}
			for _, a := range attempts {
				checkCodexRejection(t, a.Err)
			}
			if requests != tc.requests || trades != tc.trades {
				t.Errorf("got %d requests and %d trades, want %d and %d", requests, trades, tc.requests, tc.trades)
			}
		})
	}
}
