package cliregistry_test

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// jsonTool writes a registry with one tool that takes its json-bound
// object on stdin and decodes its stdout as json. The command is a
// script through /bin/sh -c; a script that does not read its input
// drains it through /dev/null last, the way the stdin fixture drains
// it, so the write of the bound JSON never meets a closed pipe.
func jsonTool(t *testing.T, script string) string {
	t.Helper()
	return writeManifest(t, t.TempDir(), "json.json", map[string]any{
		"json": map[string]any{
			"description": "Take a json object on stdin and print json",
			"command":     []string{shellPath(), "-c", script},
			"output":      map[string]any{"mode": "json"},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"data": map[string]any{
						"type":                 "object",
						"properties":           map[string]any{"op": map[string]any{"type": "string"}},
						"required":             []any{"op"},
						"additionalProperties": true,
					},
				},
				"required":             []any{"data"},
				"additionalProperties": false,
			},
			"bindings": []map[string]any{{"property": "data", "style": "json", "flag": "--data-stdin"}},
		},
	})
}

// TestACallCLIToolReturnsItsDecodedJSON covers the success path: a tool
// whose manifest decodes its stdout returns the decoded JSON as the
// result, and the bash exit-code envelope is bypassed.
func TestACallCLIToolReturnsItsDecodedJSON(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `printf '%s' '{"sum":3,"op":"add"}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add","a":1,"b":2}}}`, core.ToolEnv{})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	want := `{"op":"add","sum":3}`
	if got := string(res.Structured); got != want {
		t.Errorf("the structured result is %s, want %s", got, want)
	}
	if res.Text != want {
		t.Errorf("the text is %q, want %q", res.Text, want)
	}
}

// TestACallCLIToolCarriesStderrOnTheDecodedPath covers a successful
// call whose tool wrote a warning to stderr before succeeding: the
// warning rides on the decoded text after a newline, and the
// structured result stays the byte-exact JSON, without the HTML
// escaping a plain Marshal would add.
func TestACallCLIToolCarriesStderrOnTheDecodedPath(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `printf 'warning: the cache is cold\n' >&2; printf '%s' '{"sum":3,"op":"add&<>"}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add","a":1,"b":2}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: 10000},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	want := `{"op":"add&<>","sum":3}`
	got := string(res.Structured)
	if got != want {
		t.Errorf("the structured result is %s, want the byte-exact JSON %s", got, want)
	}
	for _, escaped := range []string{`\u0026`, `\u003c`, `\u003e`} {
		if strings.Contains(got, escaped) {
			t.Errorf("the structured result %s HTML-escaped: %s", got, escaped)
		}
	}
	if !strings.Contains(res.Text, want) {
		t.Errorf("the text %q has no JSON", res.Text)
	}
	if !strings.Contains(res.Text, "warning: the cache is cold") {
		t.Errorf("the text %q has no stderr warning", res.Text)
	}
}

// TestACallCLIToolReportsADecodeFailure covers a successful exit whose
// stdout does not decode: the call is a recoverable error that names the
// decode failure.
func TestACallCLIToolReportsADecodeFailure(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `echo not-json; cat > /dev/null`)))

	prepared, err := prepare(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tool.Call(context.Background(), prepared, core.ToolEnv{})
	if err == nil {
		t.Fatal("a stdout that does not decode was accepted")
	}
	if !strings.Contains(err.Error(), "decode output:") {
		t.Errorf("the error %q does not name the decode failure", err)
	}
}

// TestACallCLIToolNullGoesThroughTheEnvelope pins the fall-through
// edge: a decoded null is not a result, so a json tool that prints
// null comes back through the exit-status envelope, which carries the
// exit code and the output.
func TestACallCLIToolNullGoesThroughTheEnvelope(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `printf 'null'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	obs := observation(t, res)
	if code, ok := obs[bash.EnvelopeReturncode].(float64); !ok || code != 0 {
		t.Errorf("the observation has no exit code 0: %v", obs[bash.EnvelopeReturncode])
	}
	if out, _ := obs[bash.EnvelopeOutput].(string); out != "null" {
		t.Errorf("the output is %q, want the null the tool printed", out)
	}
}

// TestACallCLIToolOverCapGoesThroughTheEnvelope pins the over-cap
// fall-through edge: a decoded result whose marshalled form is longer
// than the observation cap is not returned whole, so the call comes
// back through the exit-status envelope, which carries the exit code
// and elides the output in the middle.
func TestACallCLIToolOverCapGoesThroughTheEnvelope(t *testing.T) {
	// The tool prints a JSON object whose marshalled form is well
	// over the 40-character observation cap.
	long := strings.Repeat("a", 200)
	tool := cliregistry.NewCall(load(t, jsonTool(t, `printf '%s' '{"key":"`+long+`"}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: 40},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	obs := observation(t, res)
	if code, ok := obs[bash.EnvelopeReturncode].(float64); !ok || code != 0 {
		t.Errorf("the observation has no exit code 0: %v", obs[bash.EnvelopeReturncode])
	}
	if _, ok := obs[bash.EnvelopeElidedChars].(float64); !ok {
		t.Errorf("the observation %q has no elided count", obs)
	}
	if !strings.Contains(res.Text, `"returncode": 0`) {
		t.Errorf("the text %q has no exit code", res.Text)
	}
	if !strings.Contains(res.Text, `elided_chars`) {
		t.Errorf("the text %q has no elision marker", res.Text)
	}
	want := `{"key":"` + long + `"}`
	if strings.Contains(res.Text, want) {
		t.Errorf("the text holds the full unelided JSON: %q", res.Text)
	}
}

// TestACallCLIToolAtCapStaysDecoded covers the cap boundary: a decoded
// result that is exactly the observation cap long still returns as the
// JSON, not the envelope.
func TestACallCLIToolAtCapStaysDecoded(t *testing.T) {
	// The tool prints a JSON object whose marshalled form is exactly
	// 40 characters, the cap.
	val := strings.Repeat("a", 30)
	tool := cliregistry.NewCall(load(t, jsonTool(t, `printf '%s' '{"key":"`+val+`"}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: 40},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	want := `{"key":"` + val + `"}`
	if got := string(res.Structured); got != want {
		t.Errorf("the structured result is %s, want %s", got, want)
	}
	if res.Text != want {
		t.Errorf("the text is %q, want %q", res.Text, want)
	}
}

// TestACallCLIToolCapIsCountedInRunes covers the cap's unit: a
// decoded result whose marshalled form is longer than the cap in
// bytes but fits in characters still returns as the JSON, not the
// envelope.
func TestACallCLIToolCapIsCountedInRunes(t *testing.T) {
	// 雪 is three bytes. Thirteen of them make the marshalled form 50
	// bytes and 24 characters, inside the 40-character cap.
	val := strings.Repeat("雪", 13)
	tool := cliregistry.NewCall(load(t, jsonTool(t, `printf '%s' '{"key":"`+val+`"}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: 40},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	want := `{"key":"` + val + `"}`
	if got := string(res.Structured); got != want {
		t.Errorf("the structured result is %s, want %s", got, want)
	}
	if res.Text != want {
		t.Errorf("the text is %q, want %q", res.Text, want)
	}
}

// TestACallCLIToolSaysSoWhenTheCaptureIsCut covers a successful json
// call whose stderr capture is cut: the decoded JSON comes back whole,
// and the text says the capture is not whole, the way the envelope
// does.
func TestACallCLIToolSaysSoWhenTheCaptureIsCut(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `head -c 2000000 /dev/zero | tr '\0' a >&2; printf '%s' '{"ok":true}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: core.NestedOutputCapChars},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	want := `{"ok":true}`
	if got := string(res.Structured); got != want {
		t.Errorf("the structured result is %s, want the JSON the tool printed %s", got, want)
	}
	if !strings.Contains(res.Text, "truncat") {
		t.Errorf("the text %q has no truncation signal", res.Text)
	}
}

// TestACallCLIToolCarriesJSONBoundArgsToTheChild covers the round trip:
// the json-bound object is written to the child's stdin intact, and what
// the child prints comes back as the tool result.
func TestACallCLIToolCarriesJSONBoundArgsToTheChild(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `cat`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"echo","msg":"雪","zeta":1,"alpha":2}}}`, core.ToolEnv{})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	want := `{"alpha":2,"msg":"雪","op":"echo","zeta":1}`
	if got := string(res.Structured); got != want {
		t.Errorf("the structured result is %s, want %s", got, want)
	}
	if res.Text != want {
		t.Errorf("the text is %q, want %q", res.Text, want)
	}
}

// TestADecodedCLIWhoseStderrOverflowedNamesTheStderrStream covers the
// decoded path: when the decoded JSON fits the cap but stderr overflowed
// the capture, the truncation note names stderr and the rolling tail
// hint rather than claiming the stream's rest was dropped.
func TestADecodedCLIWhoseStderrOverflowedNamesTheStderrStream(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `head -c 1400000 /dev/zero | tr '\0' a >&2; printf 'STDERR-TAIL-UNIQUE-7c2e\n' >&2; printf '%s' '{"ok":true}'; cat > /dev/null`)))

	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: core.NestedOutputCapChars},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	if !strings.Contains(res.Text, "Stderr passed the capture limit") {
		t.Errorf("the text %q does not name stderr as the overflowed stream", res.Text)
	}
	if strings.Contains(res.Text, "and the rest was dropped") {
		t.Errorf("the text %q claims the tail is gone", res.Text)
	}
	if !strings.Contains(res.Text, "… stderr elided …") {
		t.Errorf("the text %q has no elision marker for the kept stderr tail", res.Text)
	}
	if !strings.Contains(res.Text, "STDERR-TAIL-UNIQUE-7c2e") {
		t.Errorf("the text %q does not show the kept stderr suffix marker", res.Text)
	}
}

// TestADecodedCLIStaysWithinTheObservationCap covers the budget: a
// decoded JSON result with a huge stderr capture never grows the tool
// text past the observation cap, and still shows the kept tail when room
// remains.
func TestADecodedCLIStaysWithinTheObservationCap(t *testing.T) {
	tool := cliregistry.NewCall(load(t, jsonTool(t, `head -c 1400000 /dev/zero | tr '\0' b >&2; printf 'STDERR-TAIL-CAP-4b1f\n' >&2; printf '%s' '{"ok":true}'; cat > /dev/null`)))
	const cap = 4096
	res := call(t, tool, `{"command":"json","args":{"data":{"op":"add"}}}`, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: cap},
	})
	if res.IsError {
		t.Fatalf("the call is an error: %q", res.Text)
	}
	if n := utf8.RuneCountInString(res.Text); n > cap {
		t.Errorf("the text holds %d characters, over the %d cap", n, cap)
	}
	if !strings.Contains(res.Text, "Stderr passed the capture limit") {
		t.Errorf("the text lacks the stderr truncation hint: %q", res.Text[:min(200, len(res.Text))])
	}
	if !strings.Contains(res.Text, "STDERR-TAIL-CAP-4b1f") {
		t.Errorf("a %d-character cap left no room for the kept stderr tail", cap)
	}
}
