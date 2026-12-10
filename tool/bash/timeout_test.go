package bash

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// TestResolveTimeout covers the bound a call runs under: a call's own
// timeout bounds it, but never past the operator's configured timeout.
// requestedTimeout has already clamped it to MaxCallTimeout.
func TestResolveTimeout(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested time.Duration
		settings  int
		tool      time.Duration
		want      time.Duration
	}{
		{"unconfigured call", 5 * time.Minute, 0, 0, 5 * time.Minute},
		{"unconfigured default", 0, 0, 0, DefaultTimeout},
		{"configured call below", 2 * time.Second, 3, 0, 2 * time.Second},
		{"configured is the ceiling", 5 * time.Minute, 3, 0, 3 * time.Second},
		{"configured default", 0, 3, 0, 3 * time.Second},
		{"tool timeout is the ceiling", 5 * time.Minute, 0, time.Second, time.Second},
		{"settings beat the tool", 0, 3, time.Second, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveTimeout(tc.requested, tc.settings, tc.tool); got != tc.want {
				t.Errorf("timeout = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRequestedTimeout covers the arguments: any JSON number decodes,
// a value past MaxCallTimeout is clamped, and zero or below names none.
func TestRequestedTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		ms   float64
		want time.Duration
	}{
		{"plain", 1500, 1500 * time.Millisecond},
		{"fraction", 1500.5, 1500*time.Millisecond + 500*time.Microsecond},
		{"past the ceiling", 600001, MaxCallTimeout},
		{"huge", 1e100, MaxCallTimeout},
		{"zero", 0, 0},
		{"negative", -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.ms
			if got := requestedTimeout(&v); got != tc.want {
				t.Errorf("requested = %v, want %v", got, tc.want)
			}
		})
	}
	if got := requestedTimeout(nil); got != 0 {
		t.Errorf("no timeout requested = %v, want 0", got)
	}
}

// TestRequestedJobTimeout covers the job ask: the same argument, with
// the job ceiling instead of the foreground one, so a call that asks
// for hours keeps them up to poo.MaxJobTimeout.
func TestRequestedJobTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		ms   float64
		want time.Duration
	}{
		{"two hours", float64((2 * time.Hour).Milliseconds()), 2 * time.Hour},
		{"past the foreground ceiling", 900000, 15 * time.Minute},
		{"past the job ceiling", float64((core.MaxJobTimeout + time.Hour).Milliseconds()), core.MaxJobTimeout},
		{"huge", 1e100, core.MaxJobTimeout},
		{"zero", 0, 0},
		{"negative", -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.ms
			if got := requestedJobTimeout(&v); got != tc.want {
				t.Errorf("requested = %v, want %v", got, tc.want)
			}
		})
	}
	if got := requestedJobTimeout(nil); got != 0 {
		t.Errorf("no timeout requested = %v, want 0", got)
	}
}

// TestJobTimeoutIsTheCallsAsk covers the interface the core reads: a
// prepared call reports its job ask, and a call that asked for none
// reports zero.
func TestJobTimeoutIsTheCallsAsk(t *testing.T) {
	tool := New()
	asked, err := tool.Prepare(json.RawMessage(`{"command": "true", "timeout": 7200000}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := tool.JobTimeout(asked, core.ToolSettings{}); got != 2*time.Hour {
		t.Errorf("job timeout = %v, want 2h", got)
	}
	plain, err := tool.Prepare(json.RawMessage(`{"command": "true"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := tool.JobTimeout(plain, core.ToolSettings{}); got != 0 {
		t.Errorf("job timeout = %v, want 0", got)
	}
}
