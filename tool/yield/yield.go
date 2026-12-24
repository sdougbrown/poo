// Package yield implements the opt-in silent-yield tool.
//
// The tool changes nothing in the world: a successful standalone call
// ends the turn without requesting another model turn, and waits for
// the next input (or an optional timeout when enabled with WithTimeout).
package yield

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/internal/jsonutil"
)

// ToolName is the name the model calls the tool by.
const ToolName = "yield"

//go:embed prompt.md
var sectionText string

func compileSection(timeout bool) *prompt.Template {
	return prompt.MustCompile(ToolName, sectionText, func(env prompt.Env) any {
		return struct {
			prompt.Env
			Timeout bool
		}{env, timeout}
	})
}

var (
	section        = compileSection(false)
	sectionTimeout = compileSection(true)
)

// Option configures a yield tool.
type Option func(*Tool)

// WithTimeout allows calls to pass an optional positive Go duration
// timeout argument.
func WithTimeout() Option {
	return func(t *Tool) {
		t.timeout = true
	}
}

// Tool is the silent-yield tool.
type Tool struct {
	timeout bool
}

// New returns a yield tool configured by opts.
func New(opts ...Option) *Tool {
	t := &Tool{}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	return t
}

// PromptSection renders the system-prompt guidance for yielding.
func (t *Tool) PromptSection(env prompt.Env) string {
	if t.timeout {
		return sectionTimeout.Render(env)
	}
	return section.Render(env)
}

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	description := "Yield silently to the next user message, job result or feed input. Call it alone, with no text."
	properties := `{}`
	if t.timeout {
		description = "Yield silently to the next user message, job result or feed input, or to the timeout, whichever comes first. Call it alone, with no text."
		properties = `{
    "timeout": {
      "type": "string",
      "description": "An optional positive Go duration such as 5m: the run continues at the timeout when no input arrives first."
    }
  }`
	}
	return core.ToolSpec{
		Name:        ToolName,
		Description: description,
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": ` + properties + `,
  "additionalProperties": false
}`),
		Class: core.ClassReadOnly,
	}
}

// Prepare validates the call's arguments.
func (t *Tool) Prepare(raw json.RawMessage, _ core.PrepareEnv) (core.Prepared, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return prepared{}, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, core.InvalidArgsf("%s: expected a JSON object", ToolName)
	}
	var a struct {
		Timeout json.RawMessage `json:"timeout"`
	}
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, core.InvalidArgsf("%s: %v", ToolName, err)
	}
	if len(a.Timeout) == 0 {
		return prepared{}, nil
	}
	if !t.timeout {
		return nil, core.InvalidArgsf("%s: this session offers no timeout", ToolName)
	}
	if bytes.Equal(bytes.TrimSpace(a.Timeout), []byte("null")) {
		return nil, core.InvalidArgsf("%s: the timeout must be a Go duration string", ToolName)
	}
	var text string
	if err := json.Unmarshal(a.Timeout, &text); err != nil {
		return nil, core.InvalidArgsf("%s: the timeout must be a Go duration string", ToolName)
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return nil, core.InvalidArgsf("%s: the timeout %q is not a Go duration", ToolName, text)
	}
	if d <= 0 {
		return nil, core.InvalidArgsf("%s: the timeout %q must be positive", ToolName, text)
	}
	return prepared{timeout: d}, nil
}

// Call returns a successful empty result.
//
// The yield itself belongs to the session, not to the tool.
func (t *Tool) Call(_ context.Context, in core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	if _, ok := in.(prepared); !ok {
		return core.ToolResult{}, core.InvalidArgsf("%s: the call was not prepared", ToolName)
	}
	return core.ToolResult{}, nil
}

// prepared is a validated yield call.
type prepared struct {
	timeout time.Duration
}

// Summary describes the call.
func (prepared) Summary() string { return ToolName }

// YieldTimeout returns the validated timeout duration, or 0 when absent.
func (p prepared) YieldTimeout() time.Duration { return p.timeout }
