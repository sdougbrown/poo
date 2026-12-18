package bash_test

import (
	"encoding/json"
	"strings"
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

func validateBashSchema(t *testing.T, raw json.RawMessage) error {
	t.Helper()
	spec := bash.New().Spec()
	var schema map[string]any
	if err := json.Unmarshal(spec.Schema, &schema); err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	compiled, err := registry.Compile(schema)
	if err != nil {
		t.Fatalf("schema does not compile: %v", err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	issues := compiled.Validate(value)
	if len(issues) == 0 {
		return nil
	}
	text := ""
	for _, issue := range issues {
		if text != "" {
			text += "; "
		}
		text += issue.Code + " " + issue.Path
	}
	return &validationError{text: text}
}

type validationError struct{ text string }

func (e *validationError) Error() string { return e.text }

func decodeArgs(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return m
}

// TestNormalizeArgsBashCommandAliases covers cmd and script mapping to command.
func TestNormalizeArgsBashCommandAliases(t *testing.T) {
	tool := bash.New()
	for _, tt := range []struct {
		name string
		raw  string
	}{
		{"cmd", `{"cmd":"ls"}`},
		{"script", `{"script":"ls"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := tool.NormalizeArgs(json.RawMessage(tt.raw))
			m := decodeArgs(t, got)
			if m["command"] != "ls" {
				t.Errorf("command = %v, want ls", m["command"])
			}
			if _, ok := m[tt.name]; ok {
				t.Errorf("alias %q remained in %v", tt.name, m)
			}
			if err := validateBashSchema(t, got); err != nil {
				t.Errorf("normalized args failed schema: %v", err)
			}
		})
	}
}

// TestNormalizeArgsBashTimeoutNumericString covers a timeout sent as a string.
func TestNormalizeArgsBashTimeoutNumericString(t *testing.T) {
	tool := bash.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"command":"ls","timeout":"60000"}`))
	m := decodeArgs(t, got)
	if m["timeout"] != float64(60000) {
		t.Errorf("timeout = %v (%T), want number 60000", m["timeout"], m["timeout"])
	}
	if err := validateBashSchema(t, got); err != nil {
		t.Errorf("normalized args failed schema: %v", err)
	}
}

// TestNormalizeArgsBashSecondsAliasesConvertToMilliseconds covers the three
// seconds aliases, numbers and numeric strings alike, deleting the alias key.
func TestNormalizeArgsBashSecondsAliasesConvertToMilliseconds(t *testing.T) {
	tool := bash.New()
	for _, tc := range []struct {
		name string
		raw  string
		want float64
	}{
		{"timeout_seconds number", `{"command":"ls","timeout_seconds":2}`, 2000},
		{"timeoutSeconds number", `{"command":"ls","timeoutSeconds":1.5}`, 1500},
		{"timeout_sec number", `{"command":"ls","timeout_sec":3}`, 3000},
		{"timeout_seconds string", `{"command":"ls","timeout_seconds":"2.5"}`, 2500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tool.NormalizeArgs(json.RawMessage(tc.raw))
			m := decodeArgs(t, got)
			if m["timeout"] != tc.want {
				t.Errorf("timeout = %v (%T), want %v", m["timeout"], m["timeout"], tc.want)
			}
			if len(m) != 2 {
				t.Errorf("normalized args = %v, want only command and timeout", m)
			}
			if err := validateBashSchema(t, got); err != nil {
				t.Errorf("normalized args failed schema: %v", err)
			}
		})
	}
}

// TestNormalizeArgsBashInvalidSecondsAliasesStayRefused covers non-positive and
// non-numeric seconds values: the alias is not converted, so the schema rejects
// the unknown key cleanly.
func TestNormalizeArgsBashInvalidSecondsAliasesStayRefused(t *testing.T) {
	tool := bash.New()
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"command":"ls","timeout_seconds":0}`),
		json.RawMessage(`{"command":"ls","timeout_seconds":-1}`),
		json.RawMessage(`{"command":"ls","timeout_seconds":"abc"}`),
		json.RawMessage(`{"command":"ls","timeout_seconds":"NaN"}`),
		json.RawMessage(`{"command":"ls","timeout_seconds":"Inf"}`),
		json.RawMessage(`{"command":"ls","timeout":1000,"timeout_seconds":5}`),
	} {
		got := tool.NormalizeArgs(raw)
		if err := validateBashSchema(t, got); err == nil {
			t.Errorf("invalid seconds call %s validated after normalization: %s", raw, got)
		}
	}
}

// TestNormalizeArgsBashKeepsAmbiguousCommandAliases covers canonical-key
// precedence for command aliases.
func TestNormalizeArgsBashKeepsAmbiguousCommandAliases(t *testing.T) {
	tool := bash.New()
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"command":"keep","cmd":"extra"}`),
		json.RawMessage(`{"command":"keep","script":"extra"}`),
		json.RawMessage(`{"cmd":"one","script":"two"}`),
	} {
		got := tool.NormalizeArgs(raw)
		if err := validateBashSchema(t, got); err == nil {
			t.Errorf("ambiguous call %s validated after normalization: %s", raw, got)
		}
	}
}

// TestNormalizeArgsBashRefusesUnknownKeys covers unknown argument rejection.
func TestNormalizeArgsBashRefusesUnknownKeys(t *testing.T) {
	tool := bash.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"command":"ls","bogus":1}`))
	if err := validateBashSchema(t, got); err == nil {
		t.Errorf("unknown key validated after normalization: %s", got)
	}
}

// TestNormalizeArgsBashReturnsInvalidJSONUnchanged pins the safe fallback.
func TestNormalizeArgsBashReturnsInvalidJSONUnchanged(t *testing.T) {
	tool := bash.New()
	for _, raw := range []json.RawMessage{json.RawMessage(`nope`), json.RawMessage(`[1]`), json.RawMessage(``)} {
		if got := tool.NormalizeArgs(raw); string(got) != string(raw) {
			t.Errorf("NormalizeArgs(%q) = %q, want unchanged", raw, got)
		}
	}
}

// TestBackgroundShorthandAcceptsCmdAlias covers a trailing & sent under the
// cmd alias: the shorthand normalizes before reading command, so the job
// request works without touching the core's call order.
func TestBackgroundShorthandAcceptsCmdAlias(t *testing.T) {
	got, err := bash.New().BackgroundShorthand(json.RawMessage(`{"cmd":"listen &"}`))
	if err != nil {
		t.Fatalf("BackgroundShorthand: %v", err)
	}
	if got == nil {
		t.Fatal("cmd alias with trailing & produced no rewrite")
	}
	m := decodeArgs(t, got)
	if m["command"] != "listen" {
		t.Errorf("command = %v, want listen", m["command"])
	}
	if _, ok := m["cmd"]; ok {
		t.Errorf("cmd alias remained in %v", m)
	}
}

// TestPrepareMissingCommandNamesAcceptedArguments covers the richer error
// when neither command nor saved is supplied, and verifies the listed
// parameters match the compiled tool schema.
func TestPrepareMissingCommandNamesAcceptedArguments(t *testing.T) {
	tool := bash.New()
	_, err := tool.Prepare(json.RawMessage(`{}`), core.PrepareEnv{})
	if err == nil {
		t.Fatal("empty bash call prepared")
	}
	msg := err.Error()
	for _, want := range []string{
		"supply exactly one of command or saved",
		"bash accepts:",
		"command (string)",
		"saved (string)",
		"args (array)",
		"input (string)",
		"timeout (number, ms)",
		"description (string)",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not carry %q", msg, want)
		}
	}
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Spec().Schema, &schema); err != nil {
		t.Fatalf("unmarshal bash schema: %v", err)
	}
	for name, prop := range schema.Properties {
		want := name + " (" + prop.Type
		if !strings.Contains(msg, want) {
			t.Errorf("error %q omits schema property %q", msg, want)
		}
	}
}
