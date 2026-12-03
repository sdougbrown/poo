package wake

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestCapPayloadKeepsRunesWhole covers the byte cut: a payload longer
// than the cap must not end in half a multi-byte rune.
func TestCapPayloadKeepsRunesWhole(t *testing.T) {
	// "é" is two bytes, so a cut at either boundary would split one
	// before the fix.
	text := strings.Repeat("é", OutputCap)
	out := capPayload(text)
	if !utf8.ValidString(out) {
		t.Fatal("the capped payload is not valid UTF-8")
	}
	if len(out) > OutputCap {
		t.Errorf("the capped payload is %d bytes, want at most %d", len(out), OutputCap)
	}
	if !strings.Contains(out, "payload capped") {
		t.Error("the capped payload has no cap note")
	}
}
