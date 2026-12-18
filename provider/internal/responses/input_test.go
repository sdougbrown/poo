package responses_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/responses"
)

const maxCallArgs = 1 << 20

// callArguments sends one assistant tool call through InputItems and returns
// the arguments string the API receives.
func callArguments(t *testing.T, raw string) string {
	t.Helper()
	history := []core.Message{{
		Role: core.RoleAssistant,
		Content: []core.ContentBlock{{
			Kind:       core.ContentToolCall,
			ToolCallID: "call_1",
			Name:       "bash",
			Arguments:  json.RawMessage(raw),
		}},
	}}
	items, _, err := responses.InputItems(history, responses.Modalities{}, 0)
	if err != nil {
		t.Fatalf("encoding the tool call: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("the history became %d items, want one tool call", len(items))
	}
	var item struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(items[0], &item); err != nil {
		t.Fatalf("decoding the tool call item: %v", err)
	}
	if item.Type != "function_call" || item.CallID != "call_1" || item.Name != "bash" {
		t.Fatalf("the item is %s, want the function call", items[0])
	}
	return item.Arguments
}

// TestCallArgumentsAtTheWireLimitPassThrough covers the exact boundary: an
// arguments string of exactly the endpoint's maximum is sent unchanged.
func TestCallArgumentsAtTheWireLimitPassThrough(t *testing.T) {
	prefix := `{"k":"`
	suffix := `"}`
	arguments := prefix + strings.Repeat("a", maxCallArgs-len(prefix)-len(suffix)) + suffix
	if len(arguments) != maxCallArgs {
		t.Fatalf("the fixture is %d bytes, want %d", len(arguments), maxCallArgs)
	}
	if got := callArguments(t, arguments); got != arguments {
		t.Errorf("the arguments changed at the wire limit: got %d bytes, want the original %d", len(got), len(arguments))
	}
}

// TestOversizedWhitespaceBloatCompactsLosslessly covers valid JSON that
// exceeds the limit only because of insignificant whitespace. The compacted
// form fits, so the call is still sent with its real arguments.
func TestOversizedWhitespaceBloatCompactsLosslessly(t *testing.T) {
	bloat := strings.Repeat(" \t\n", maxCallArgs/3+1)
	arguments := `{` + bloat + `"command":"ls"}`
	if len(arguments) <= maxCallArgs {
		t.Fatalf("the fixture is %d bytes, want over %d", len(arguments), maxCallArgs)
	}
	const want = `{"command":"ls"}`
	if got := callArguments(t, arguments); got != want {
		t.Errorf("the arguments are %q, want the compacted %q", got, want)
	}
}

// TestOversizedCompactedJsonBecomesThePlaceholder covers valid JSON whose
// compacted form still exceeds the limit. The call is replaced by the
// deterministic placeholder, which keeps the turn replayable on the wire.
func TestOversizedCompactedJsonBecomesThePlaceholder(t *testing.T) {
	prefix := `{"k":"`
	suffix := `"}`
	arguments := prefix + strings.Repeat("a", maxCallArgs-len(prefix)-len(suffix)+1) + suffix
	if len(arguments) <= maxCallArgs {
		t.Fatalf("the fixture is %d bytes, want over %d", len(arguments), maxCallArgs)
	}
	want := fmt.Sprintf(
		`{"_omitted":true,"reason":"arguments exceeded Responses wire limit","original_bytes":%d}`,
		len(arguments),
	)
	if got := callArguments(t, arguments); got != want {
		t.Errorf("the arguments are %s, want the placeholder %s", got, want)
	}
}

// TestOversizedInvalidJsonBecomesThePlaceholder covers arguments that are not
// JSON at all and exceed the limit. They cannot be compacted, so the call
// becomes the same deterministic placeholder and records its original size.
func TestOversizedInvalidJsonBecomesThePlaceholder(t *testing.T) {
	arguments := strings.Repeat("x", maxCallArgs+1)
	want := fmt.Sprintf(
		`{"_omitted":true,"reason":"arguments exceeded Responses wire limit","original_bytes":%d}`,
		len(arguments),
	)
	if got := callArguments(t, arguments); got != want {
		t.Errorf("the arguments are %s, want the placeholder %s", got, want)
	}
}
