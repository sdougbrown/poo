package responses_test

import (
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/internal/responses"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// TestSilenceBoundFollowsTheBody covers the stream bound a request needs. A
// persistent body gets the deadline plus the default margin, because the model
// may reason for hours without an event. Every other body keeps the defaults.
func TestSilenceBoundFollowsTheBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want time.Duration
	}{
		{
			name: "an effort body",
			body: `{"reasoning":{"effort":"high","summary":"auto"}}`,
			want: 0,
		},
		{
			name: "no reasoning",
			body: `{"model":"gpt-6.3-astra"}`,
			want: 0,
		},
		{
			name: "a persistent body",
			body: `{"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			want: 24*time.Hour + support.DefaultProgressTimeout,
		},
		{
			name: "a body that is not JSON",
			body: `not json`,
			want: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := responses.SilenceBound([]byte(c.body)); got != c.want {
				t.Errorf("the bound is %v, want %v", got, c.want)
			}
		})
	}
}
