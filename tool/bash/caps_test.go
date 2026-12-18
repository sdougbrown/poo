package bash_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestTheObservationCapCountsCharacters covers a cap in characters, not
// bytes: a multi-byte rune does not eat three of them.
func TestTheObservationCapCountsCharacters(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	tool := &bash.Tool{ObservationCap: 99, Timeout: 5 * time.Second}

	// 100 euro signs: 100 characters, 300 bytes. Only one must be elided.
	res := call(t, tool, "for i in $(seq 1 100); do printf '€'; done", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})

	obs := structured(t, res)
	// The elision happened: the full output is not in the observation.
	if _, ok := obs["output"]; ok {
		t.Errorf("the observation holds the plain output, want the elided form")
	}
	head, _ := obs["output_head"].(string)
	tail, _ := obs["output_tail"].(string)
	if got := utf8.RuneCountInString(head); got != 33 {
		t.Errorf("the head holds %d characters, want 33", got)
	}
	if got := utf8.RuneCountInString(tail); got != 66 {
		t.Errorf("the tail holds %d characters, want 66", got)
	}
	// The elided count is in characters, not bytes.
	if elided, _ := obs["elided_chars"].(float64); elided != 1 {
		t.Errorf("elided_chars is %v, want 1", elided)
	}
	// A cut never splits a rune.
	if !utf8.ValidString(head) || !utf8.ValidString(tail) {
		t.Errorf("the elided observation split a rune: head %q tail %q", head, tail)
	}
}

// TestTheElidedCountIsInCharacters covers a long output whose middle is
// elided: the count is in characters.
func TestTheElidedCountIsInCharacters(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	tool := &bash.Tool{ObservationCap: 10, Timeout: 5 * time.Second}

	// 100 euro signs: 100 characters, 300 bytes.
	res := call(t, tool, "for i in $(seq 1 100); do printf '€'; done", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})

	obs := structured(t, res)
	elided, _ := obs["elided_chars"].(float64)
	if elided != 90 {
		t.Errorf("elided_chars is %v, want 90 characters", elided)
	}
}

// TestPrepareRejectsTrailingData covers arguments that carry something
// after the object: the first object is not silently the whole call.
func TestPrepareRejectsTrailingData(t *testing.T) {
	tool := bash.New()
	for _, raw := range []string{
		`{"command":"ls"} garbage`,
		`{"command":"ls"}{"command":"rm -rf /"}`,
		`{"command":"ls"} {"command":"rm -rf /"}`,
	} {
		if _, err := tool.Prepare(json.RawMessage(raw), core.PrepareEnv{}); err == nil {
			t.Errorf("Prepare accepted %s", raw)
		}
	}
}

// TestACutCaptureSaysSo covers output past the capture buffer: the
// buffer drops the rest, and the observation says the output is not
// whole, even when what was kept fits under the observation cap.
func TestACutCaptureSaysSo(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	tool := &bash.Tool{ObservationCap: core.NestedOutputCapChars, Timeout: 10 * time.Second}
	env := core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	}

	obs := structured(t, call(t, tool, "head -c 2000000 /dev/zero | tr '\\0' a", env))
	if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
		t.Errorf("the observation of a cut capture does not say it was cut: %v keys", len(obs))
	}

	obs = structured(t, call(t, tool, "echo whole", env))
	if _, ok := obs[bash.EnvelopeTruncated]; ok {
		t.Errorf("the observation of a whole capture says it was cut")
	}
}

// TestAnOverflowingOutputKeepsTheCommandActualTail covers the failure
// the old capture hid: padding past the capture cap followed by a unique
// final line leaves that line in output_tail, with truncated=true and
// the rolling-tail hint.
func TestAnOverflowingOutputKeepsTheCommandActualTail(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	tool := &bash.Tool{ObservationCap: core.NestedOutputCapChars, Timeout: 20 * time.Second}
	env := core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	}
	// 1.4 MiB of padding, then the only diagnostic the model can use.
	cmd := "head -c 1400000 /dev/zero | tr '\\0' a; echo; echo UNIQUE-FINAL-ERROR-7f3a"
	obs := structured(t, call(t, tool, cmd, env))
	if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
		t.Fatalf("the observation does not report capture truncation: keys %v", len(obs))
	}
	tail, _ := obs[bash.EnvelopeOutputTail].(string)
	if !strings.Contains(tail, "UNIQUE-FINAL-ERROR-7f3a") {
		t.Errorf("output_tail is %q, want the command's final diagnostic", tail)
	}
	if got := text(obs, "hint"); !strings.Contains(got, "output_tail") || !strings.Contains(got, "lines 1–1 of 2") || strings.Contains(got, "Redirect") {
		t.Errorf("wrong rolling-tail hint: %q", got)
	}
	if data, err := os.ReadFile(text(obs, "output_file")); err != nil || string(data) != strings.Repeat("a", 1400000)+"\nUNIQUE-FINAL-ERROR-7f3a\n" {
		t.Errorf("saved %d bytes, want complete stream: %v", len(data), err)
	}
	if _, ok := obs[bash.EnvelopeOutput]; ok {
		t.Errorf("the observation has a continuous output field: %v", obs)
	}
}
