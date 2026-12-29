package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveToolCWDRootsPreservesNumbers(t *testing.T) {
	base := t.TempDir()
	abs, err := json.Marshal(filepath.Join(t.TempDir(), "abs"))
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"cwd":{"mode":"allow","roots":["sub",` + string(abs) + `]},"inputSchema":{"type":"object","properties":{"n":{"type":"integer","default":9007199254740993,"minimum":1.0}},"additionalProperties":false}}`)

	got, err := resolveToolCWDRoots(raw, base)
	if err != nil {
		t.Fatalf("resolveToolCWDRoots: %v", err)
	}
	text := string(got)
	wantRoot, err := json.Marshal(filepath.Join(base, "sub"))
	if err != nil {
		t.Fatalf("marshal wantRoot: %v", err)
	}
	for _, want := range []string{string(wantRoot), string(abs), `"default":9007199254740993`, `"minimum":1.0`} {
		if !strings.Contains(text, want) {
			t.Errorf("rewritten tool body %s does not preserve %s", text, want)
		}
	}

	// When no relative root exists, the input bytes return unchanged.
	unchangedInput := json.RawMessage(`{"cwd":{"mode":"allow","roots":[` + string(abs) + `]},"inputSchema":{"default":9007199254740993}}`)
	unchanged, err := resolveToolCWDRoots(unchangedInput, base)
	if err != nil {
		t.Fatalf("resolveToolCWDRoots unchanged: %v", err)
	}
	if string(unchanged) != string(unchangedInput) {
		t.Errorf("unchanged body = %s, want %s", unchanged, unchangedInput)
	}
}
