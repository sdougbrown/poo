package bash

import (
	"context"
	"encoding/json"
	"math"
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
		settings  core.ToolSettings
		tool      time.Duration
		want      time.Duration
	}{
		{"unconfigured call", 5 * time.Minute, core.ToolSettings{}, 0, 5 * time.Minute},
		{"unconfigured default", 0, core.ToolSettings{}, 0, DefaultTimeout},
		{"configured call below", 2 * time.Second, core.ToolSettings{BashTimeoutS: 3}, 0, 2 * time.Second},
		{"configured is the ceiling", 5 * time.Minute, core.ToolSettings{BashTimeoutS: 3}, 0, 3 * time.Second},
		{"configured default", 0, core.ToolSettings{BashTimeoutS: 3}, 0, 3 * time.Second},
		{"tool timeout is the ceiling", 5 * time.Minute, core.ToolSettings{}, time.Second, time.Second},
		{"settings beat the tool", 0, core.ToolSettings{BashTimeoutS: 3}, time.Second, 3 * time.Second},
		{"nanosecond timeout is the ceiling", 5 * time.Minute, core.ToolSettings{BashTimeoutNS: 1500500000}, 0, 1500500000 * time.Nanosecond},
		{"call below the nanosecond ceiling", time.Second, core.ToolSettings{BashTimeoutNS: 1500500000}, 0, time.Second},
		{"maximum duration is the ceiling", 0, core.ToolSettings{BashTimeoutNS: math.MaxInt64}, 0, time.Duration(math.MaxInt64)},
		{"negative nanosecond timeout is unset", 0, core.ToolSettings{BashTimeoutNS: -1}, time.Second, time.Second},
		{"seconds beat the nanosecond timeout", 5 * time.Minute, core.ToolSettings{BashTimeoutS: 2, BashTimeoutNS: int64(500 * time.Millisecond)}, 0, 2 * time.Second},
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

func TestStopTimeout(t *testing.T) {
	started := time.Now()
	elapsed := 175*time.Millisecond + 400*time.Microsecond
	wantElapsed := 175 * time.Millisecond

	t.Run("local timeout without enclosing context deadline", func(t *testing.T) {
		got := StopTimeout(context.Background(), 500*time.Millisecond, started, elapsed, true)
		if got != 500*time.Millisecond {
			t.Errorf("got %v, want 500ms", got)
		}
	})

	t.Run("shorter enclosing deadline overrides local timeout", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), started.Add(200*time.Millisecond))
		defer cancel()
		got := StopTimeout(ctx, 500*time.Millisecond, started, elapsed, true)
		if got != 200*time.Millisecond {
			t.Errorf("got %v, want 200ms", got)
		}
	})

	t.Run("longer enclosing deadline keeps local timeout", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), started.Add(2*time.Second))
		defer cancel()
		got := StopTimeout(ctx, 500*time.Millisecond, started, elapsed, true)
		if got != 500*time.Millisecond {
			t.Errorf("got %v, want 500ms", got)
		}
	})

	t.Run("job with deadline reports deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), started.Add(250*time.Millisecond))
		defer cancel()
		got := StopTimeout(ctx, 0, started, elapsed, true)
		if got != 250*time.Millisecond {
			t.Errorf("got %v, want 250ms", got)
		}
	})

	t.Run("job with expired deadline falls back to elapsed", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), started.Add(-5*time.Millisecond))
		defer cancel()
		got := StopTimeout(ctx, 0, started, elapsed, true)
		if got != wantElapsed {
			t.Errorf("got %v, want %v", got, wantElapsed)
		}
	})

	t.Run("job without deadline reports elapsed", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.DeadlineExceeded)
		got := StopTimeout(ctx, 0, started, elapsed, true)
		if got != wantElapsed {
			t.Errorf("got %v, want %v", got, wantElapsed)
		}
	})

	t.Run("foreground stopped by cancel-cause deadline reports elapsed", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.DeadlineExceeded)
		got := StopTimeout(ctx, 2*time.Minute, started, elapsed, true)
		if got != wantElapsed {
			t.Errorf("got %v, want %v", got, wantElapsed)
		}
	})

	t.Run("foreground non-timeout keeps local timeout", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.DeadlineExceeded)
		got := StopTimeout(ctx, 2*time.Minute, started, elapsed, false)
		if got != 2*time.Minute {
			t.Errorf("got %v, want 2m", got)
		}
	})
}
