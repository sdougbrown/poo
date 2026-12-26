package script

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestFeedbackDecodesSpillFilesAndElapsedSeconds verifies strict decoding in
// Feedback.Record preserves the concrete exit status when a bash envelope
// carries output_file, stderr_file, and elapsed_s.
func TestFeedbackDecodesSpillFilesAndElapsedSeconds(t *testing.T) {
	var fb Feedback
	ok := fb.Record(core.NestedResult{
		Handle:  "c1",
		Tool:    "bash",
		Outcome: core.OutcomeOK,
		Structured: json.RawMessage(`{
			"returncode": 2,
			"timed_out": false,
			"output_head": "start",
			"output_tail": "end",
			"output_file": "/tmp/poo-bash-1.out",
			"stderr_file": "/tmp/poo-bash-1.err",
			"elapsed_s": 42.5,
			"elided_chars": 1200,
			"hint": "see output_file"
		}`),
	})
	if ok {
		t.Fatal("nonzero bash exit recorded as success")
	}
	if len(fb.Samples) != 1 || !strings.Contains(fb.Samples[0], "exit 2") {
		t.Fatalf("samples = %v, want exit 2", fb.Samples)
	}
}

func TestFeedbackDecodesStdinIncomplete(t *testing.T) {
	var fb Feedback
	ok := fb.Record(core.NestedResult{
		Handle:  "c1",
		Tool:    "bash",
		Outcome: core.OutcomeOK,
		Structured: json.RawMessage(`{
			"returncode": 2,
			"timed_out": false,
			"output": "early exit",
			"stdin_incomplete": true,
			"hint": "The command exited before reading all of its stdin; its input was not fully delivered."
		}`),
	})
	if ok {
		t.Fatal("nonzero bash exit with stdin_incomplete recorded as success")
	}
	if len(fb.Samples) != 1 || !strings.Contains(fb.Samples[0], "exit 2") {
		t.Fatalf("samples = %v, want exit 2", fb.Samples)
	}
}
