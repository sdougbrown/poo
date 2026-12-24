package ollamacloud_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/ollamacloud"
)

func TestARefusalForUsageCarriesTheResetTime(t *testing.T) {
	const refusal = `{"error":{"message":"you have reached your session usage limit"}}`
	for _, tc := range []struct {
		name, refusal, balance string
		status                 int
		want                   string
	}{
		{"exhausted session", refusal, `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T06:00:00Z"},"weekly":{"remaining_percent":62,"resets_at":"2030-01-05T00:00:00Z"}}}}`, 200, "2030-01-01T06:00:00Z"},
		{"both exhausted", refusal, `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T06:00:00Z"},"weekly":{"remaining_percent":0,"resets_at":"2030-01-05T00:00:00Z"}}}}`, 200, "2030-01-05T00:00:00Z"},
		{"named window with some left", refusal, `{"included":{"session":{"remaining_percent":0.4,"resets_at":"2030-01-01T06:00:00Z"}}}`, 200, "2030-01-01T06:00:00Z"},
		{"spent credits", refusal, `{"included":{"balance_usd":0,"period":{"until":"2030-02-01T00:00:00Z"}},"purchased":{"balance_usd":0}}`, 200, "2030-02-01T00:00:00Z"},
		{"purchased credits left", refusal, `{"included":{"balance_usd":0,"period":{"until":"2030-02-01T00:00:00Z"}},"purchased":{"balance_usd":5}}`, 200, ""},
		{"balance unavailable", refusal, `{"error":"later"}`, 503, ""},
		{"too many requests at once", `{"error":"too many concurrent requests"}`, `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T06:00:00Z"}}}`, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer key" {
					t.Errorf("%s carried %q", r.URL.Path, r.Header.Get("Authorization"))
				}
				if r.URL.Path == "/api/balance" {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.balance)
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.refusal)
			}))
			defer server.Close()

			req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer key")
			resp, err := ollamacloud.Client(nil).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if body, _ := io.ReadAll(resp.Body); string(body) != tc.refusal {
				t.Errorf("body = %q, want the refusal as it arrived", body)
			}
			want := ""
			if tc.want != "" {
				at, _ := time.Parse(time.RFC3339, tc.want)
				want = strconv.FormatInt(at.Unix(), 10)
			}
			if got := resp.Header.Get("X-Ratelimit-Reset"); got != want {
				t.Errorf("reset header = %q, want %q", got, want)
			}
		})
	}
}
