package core

import (
	"testing"
	"time"
)

// TestJobTimeoutAsk covers the bound a job runs under: the call's ask
// extends the session's timeout, an ask below it changes nothing, and
// the ceiling bounds the ask rather than the operator's setting.
func TestJobTimeoutAsk(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session time.Duration
		ask     time.Duration
		want    time.Duration
	}{
		{"no ask", 30 * time.Minute, 0, 30 * time.Minute},
		{"ask extends", 30 * time.Minute, 2 * time.Hour, 2 * time.Hour},
		{"ask below the session", 30 * time.Minute, time.Minute, 30 * time.Minute},
		{"ask past the ceiling", 30 * time.Minute, 8 * time.Hour, MaxJobTimeout},
		{"operator past the ceiling", 6 * time.Hour, 8 * time.Hour, 6 * time.Hour},
		{"operator past the ceiling, small ask", 6 * time.Hour, time.Hour, 6 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := jobTimeoutAsk(tc.session, tc.ask); got != tc.want {
				t.Errorf("job timeout = %v, want %v", got, tc.want)
			}
		})
	}
}
