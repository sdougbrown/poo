package bash_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestACallTimeoutBoundsTheCall covers a model-supplied deadline: it ends a
// command that runs longer, with no configured timeout to beat.
func TestACallTimeoutBoundsTheCall(t *testing.T) {
	tool := bash.New()
	p, err := tool.Prepare([]byte(`{"command":"sleep 2","timeout":50}`), core.PrepareEnv{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Call(context.Background(), p, core.ToolEnv{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || structured(t, res)["timed_out"] != true {
		t.Fatalf("expected a timeout error, got %s", res.Text)
	}
}

// TestTheConfiguredTimeoutCapsACallTimeout covers the operator's bound: a
// call that asks for longer than tools.bash.timeout_s still ends there.
func TestTheConfiguredTimeoutCapsACallTimeout(t *testing.T) {
	tool := bash.New()
	p, err := tool.Prepare([]byte(`{"command":"sleep 3","timeout":600000}`), core.PrepareEnv{})
	if err != nil {
		t.Fatal(err)
	}
	env := core.ToolEnv{}
	env.Settings.BashTimeoutS = 1
	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || structured(t, res)["timed_out"] != true {
		t.Fatalf("the configured 1s timeout did not end the call: %s", res.Text)
	}
}

// TestATimeoutLeavesThePermissionKeyAlone covers identity: a rule, a
// decision and the summary see the command and never the timeout.
func TestATimeoutLeavesThePermissionKeyAlone(t *testing.T) {
	tool := bash.New()
	plain, err := tool.Prepare([]byte(`{"command":"true"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatal(err)
	}
	timed, err := tool.Prepare([]byte(`{"command":"true","timeout":1000}`), core.PrepareEnv{})
	if err != nil {
		t.Fatal(err)
	}
	if a, b := plain.(core.CanonicalKeyer).CanonicalKey(), timed.(core.CanonicalKeyer).CanonicalKey(); string(a) != string(b) {
		t.Errorf("the timeout changed the canonical key: %s vs %s", a, b)
	}
	if a, b := plain.(core.EvidenceArgumenter).EvidenceArguments(), timed.(core.EvidenceArgumenter).EvidenceArguments(); string(a) != string(b) {
		t.Errorf("the timeout changed the evidence: %s vs %s", a, b)
	}
	if timed.Summary() != plain.Summary() {
		t.Errorf("the timeout changed the summary: %q", timed.Summary())
	}
}

// TestAnyJSONNumberIsATimeout covers decoding: a huge value and an
// exponent form are accepted, so a call never fails over its timeout.
func TestAnyJSONNumberIsATimeout(t *testing.T) {
	tool := bash.New()
	for _, raw := range []string{
		`{"command":"true","timeout":999999999999999999999999999999999999}`,
		`{"command":"true","timeout":3e5}`,
		`{"command":"true","timeout":1500.5}`,
	} {
		if _, err := tool.Prepare([]byte(raw), core.PrepareEnv{}); err != nil {
			t.Errorf("%s was rejected: %v", raw, err)
		}
	}
}

// TestCancelCauseDeadlineReportsTimedOutAndDuration covers the context shape
// used by session job timers: context.WithCancelCause cancelled with
// context.DeadlineExceeded, plus plain cancellation staying non-timeout.
func TestCancelCauseDeadlineReportsTimedOutAndDuration(t *testing.T) {
	tool := bash.New()
	p, err := tool.Prepare([]byte(`{"command":"sleep 30"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("mid-run job cancel-cause deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(150*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
		defer timer.Stop()

		res, err := tool.Call(ctx, p, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatal(err)
		}
		obs := structured(t, res)
		if !res.IsError || obs["timed_out"] != true {
			t.Fatalf("want timed_out error, got %s", res.Text)
		}
		if hint, _ := obs["hint"].(string); !strings.Contains(hint, "timed out after ") {
			t.Errorf("hint = %q, want duration", hint)
		}
	})

	t.Run("pre-cancelled job cancel-cause deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.DeadlineExceeded)

		res, err := tool.Call(ctx, p, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatal(err)
		}
		obs := structured(t, res)
		if !res.IsError || obs["timed_out"] != true {
			t.Fatalf("want timed_out error, got %s", res.Text)
		}
	})

	t.Run("foreground call beaten by parent cancel-cause deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(150*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
		defer timer.Stop()

		res, err := tool.Call(ctx, p, core.ToolEnv{})
		if err != nil {
			t.Fatal(err)
		}
		obs := structured(t, res)
		if !res.IsError || obs["timed_out"] != true {
			t.Fatalf("want timed_out error, got %s", res.Text)
		}
		hint, _ := obs["hint"].(string)
		if !strings.Contains(hint, "timed out after ") {
			t.Errorf("hint = %q, want duration", hint)
		}
		if strings.Contains(hint, "after 2m00s") {
			t.Errorf("hint reported the local 2m00s default instead of elapsed time: %q", hint)
		}
	})

	t.Run("plain cancel stays not timed out", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(150*time.Millisecond, func() { cancel(context.Canceled) })
		defer timer.Stop()

		res, err := tool.Call(ctx, p, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatal(err)
		}
		obs := structured(t, res)
		if !res.IsError || obs["timed_out"] != false {
			t.Fatalf("want cancelled non-timeout error, got %s", res.Text)
		}
	})
}
