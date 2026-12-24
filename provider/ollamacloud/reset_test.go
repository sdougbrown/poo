package ollamacloud_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/ollamacloud"
	"github.com/sdougbrown/poo/provider/openai"
)

func TestAUsageLimitSaysWhenItResets(t *testing.T) {
	const refusal = `{"error":{"message":"you have reached your session usage limit"}}`
	const spent = `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T06:00:00Z"}}}`
	for _, tc := range []struct {
		name, refusal, balance string
		status                 int
		want                   string
		asked                  bool
	}{
		{"exhausted session", refusal, `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T06:00:00Z"},"weekly":{"remaining_percent":62,"resets_at":"2030-01-05T00:00:00Z"}}}}`, 200, "2030-01-01T06:00:00Z", true},
		{"both exhausted", refusal, `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T06:00:00Z"},"weekly":{"remaining_percent":0,"resets_at":"2030-01-05T00:00:00Z"}}}}`, 200, "2030-01-05T00:00:00Z", true},
		{"named window with some left", refusal, `{"included":{"session":{"remaining_percent":0.4,"resets_at":"2030-01-01T06:00:00Z"}}}`, 200, "2030-01-01T06:00:00Z", true},
		{"window with no count", refusal, `{"included":{"weekly":{"resets_at":"2030-01-05T00:00:00Z"}}}`, 200, "", true},
		{"spent credits", refusal, `{"included":{"balance_usd":0,"period":{"until":"2030-02-01T00:00:00Z"}},"purchased":{"balance_usd":0}}`, 200, "2030-02-01T00:00:00Z", true},
		{"purchased credits left", refusal, `{"included":{"balance_usd":0,"period":{"until":"2030-02-01T00:00:00Z"}},"purchased":{"balance_usd":5}}`, 200, "", true},
		{"balance unavailable", refusal, spent, 503, "", true},
		{"too many requests at once", `{"error":{"message":"too many concurrent requests"}}`, spent, 200, "", false},
		{"another error code", `{"error":{"code":"busy","message":"you have reached your session usage limit"}}`, spent, 200, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/balance" {
					asked = true
					if got := r.Header.Get("Authorization"); got != "Bearer key" {
						t.Errorf("the lookup carried %q", got)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.balance)
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.refusal)
			}))
			defer server.Close()

			endpoint := server.URL + "/v1"
			next := openai.New(openai.Options{Endpoint: endpoint, Model: "m", APIKey: "key", ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 1}}})
			_, _, err := ollamacloud.Transport(next, endpoint, "key", nil).Stream(context.Background(), core.ChatRequest{
				Model:    "m",
				Messages: []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
			})
			var perr *core.ProviderError
			if !errors.As(err, &perr) {
				t.Fatalf("error = %v, want a provider failure", err)
			}
			got := ""
			if !perr.ResetsAt.IsZero() {
				got = perr.ResetsAt.UTC().Format(time.RFC3339)
			}
			if got != tc.want || asked != tc.asked {
				t.Errorf("%s resets at %q (balance asked: %t), want %q (%t)", perr.Kind, got, asked, tc.want, tc.asked)
			}
			if tc.want != "" && perr.Kind != core.ProviderKindUsageLimit {
				t.Errorf("kind = %q, want usage_limit", perr.Kind)
			}
		})
	}
}
