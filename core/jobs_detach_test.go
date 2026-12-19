package core

import (
	"errors"
	"strings"
	"testing"
)

func TestApplyDetachDisclosure(t *testing.T) {
	raw := ToolResult{
		Text:        "Detached PID 4242 (log: ./secret.log)",
		Attachments: []Attachment{{MediaType: "text/plain", Data: []byte("secret")}},
	}
	rich := afterToolOutcome{
		result:     raw,
		original:   &raw,
		redacted:   true,
		redactedBy: "guard",
		decisions:  []HookDecision{{Hook: "guard", Action: ResultActionReplace}},
	}

	t.Run("foreground jobs detach withholds on hook error", func(t *testing.T) {
		hookErr := errors.New("hook failed on Detached PID 4242")
		outcome, out, err, withheld := applyDetachDisclosure(JobsToolName, "detach", "", OutcomeOK, rich, hookErr)
		if !withheld || outcome != OutcomeError {
			t.Fatalf("expected withheld error, got withheld=%v outcome=%q", withheld, outcome)
		}
		if out.result.Text != detachWithheldDiagnostic || !out.result.IsError {
			t.Fatalf("unexpected sanitized result: %+v", out.result)
		}
		if out.original != nil || len(out.result.Attachments) != 0 || len(out.decisions) != 0 || out.redacted {
			t.Fatalf("metadata leaked: %+v", out)
		}
		if err == nil || strings.Contains(err.Error(), "4242") || err.Error() != detachWithheldDiagnostic {
			t.Fatalf("hook error leaked receipt: %v", err)
		}
	})

	t.Run("foreground jobs detach withholds on interruption", func(t *testing.T) {
		interrupted := rich
		interrupted.interrupted = true
		outcome, out, err, withheld := applyDetachDisclosure(JobsToolName, "detach", "", OutcomeOK, interrupted, nil)
		if !withheld || outcome != OutcomeError || !out.interrupted || err == nil || out.result.Text != detachWithheldDiagnostic {
			t.Fatalf("unexpected interrupted outcome: %q %+v %v %v", outcome, out, err, withheld)
		}
	})

	t.Run("foreground jobs detach keeps approved receipt and normal tool errors", func(t *testing.T) {
		outcome, out, err, withheld := applyDetachDisclosure(JobsToolName, "detach", "", OutcomeOK, rich, nil)
		if withheld || outcome != OutcomeOK || err != nil || out.result.Text != raw.Text {
			t.Fatalf("approved receipt altered: %q %+v %v %v", outcome, out, err, withheld)
		}
		toolErr := afterToolOutcome{result: ToolResult{Text: "unknown job", IsError: true}}
		outcome, out, err, withheld = applyDetachDisclosure(JobsToolName, "detach", "", OutcomeError, toolErr, nil)
		if withheld || outcome != OutcomeError || err != nil || out.result.Text != "unknown job" {
			t.Fatalf("normal tool error altered: %q %+v %v %v", outcome, out, err, withheld)
		}
	})

	t.Run("job CauseDetached strips on hook error, interruption, or non-OK outcome", func(t *testing.T) {
		cases := []struct {
			name        string
			outcome     Outcome
			interrupted bool
			hookErr     error
			wantOutcome Outcome
		}{
			{"hook_error", OutcomeOK, false, errors.New("boom PID 4242"), OutcomeError},
			{"interrupted", OutcomeOK, true, nil, OutcomeOK},
			{"non_ok", OutcomeError, false, nil, OutcomeError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				in := rich
				in.interrupted = tc.interrupted
				outcome, out, err, withheld := applyDetachDisclosure("bash", "", CauseDetached, tc.outcome, in, tc.hookErr)
				if !withheld || outcome != tc.wantOutcome || err != nil {
					t.Fatalf("got withheld=%v outcome=%q err=%v", withheld, outcome, err)
				}
				if out.result.Text != "" || out.original != nil || len(out.result.Attachments) != 0 || len(out.decisions) != 0 || out.redacted {
					t.Fatalf("receipt fields leaked: %+v", out)
				}
				if out.interrupted != tc.interrupted {
					t.Fatalf("interrupted = %v, want %v", out.interrupted, tc.interrupted)
				}
			})
		}
	})

	t.Run("job CauseDetached keeps approved receipt and ignores non-detach calls", func(t *testing.T) {
		outcome, out, err, withheld := applyDetachDisclosure("bash", "", CauseDetached, OutcomeOK, rich, nil)
		if withheld || outcome != OutcomeOK || err != nil || out.result.Text != raw.Text {
			t.Fatalf("approved CauseDetached altered: %q %+v %v %v", outcome, out, err, withheld)
		}
		hookErr := errors.New("unrelated hook failure")
		outcome, out, err, withheld = applyDetachDisclosure(JobsToolName, "list", "", OutcomeOK, rich, hookErr)
		if withheld || outcome != OutcomeOK || err != hookErr || out.result.Text != raw.Text {
			t.Fatalf("non-detach call altered: %q %+v %v %v", outcome, out, err, withheld)
		}
	})
}
