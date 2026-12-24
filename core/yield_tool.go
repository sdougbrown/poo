package core

import (
	"bytes"
	"context"
	"encoding/json"
	"time"
)

// YieldTool yields the turn to the next input.
//
// The tool changes nothing in the world. A call is successful and carries
// no text: the session decides what the yield waits for.
type YieldTool struct {
	// timerFeed reports that the session offers the timer feed, so a call
	// may name a timeout.
	timerFeed bool
}

// Spec describes the tool.
func (t *YieldTool) Spec() ToolSpec {
	description := yieldToolDescription
	properties := `{}`
	if t.timerFeed {
		description = yieldTimeoutToolDescription
		properties = `{
    "timeout": {
      "type": "string",
      "description": "An optional positive Go duration such as 5m: the run continues at the timeout when no input arrives first."
    }
  }`
	}
	return ToolSpec{
		Name:        YieldToolName,
		Description: description,
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": ` + properties + `,
  "additionalProperties": false
}`),
		Class: ClassReadOnly,
	}
}

// Prepare validates the call's arguments.
func (t *YieldTool) Prepare(raw json.RawMessage, _ PrepareEnv) (Prepared, error) {
	timeout, err := yieldTimeout(raw)
	if err != nil {
		return nil, err
	}
	if timeout > 0 && !t.timerFeed {
		return nil, InvalidArgsf("%s: this session offers no timeout", YieldToolName)
	}
	return yieldPrepared{}, nil
}

// Call returns the call's successful, empty result.
//
// The yield itself belongs to the run, not to the tool.
func (*YieldTool) Call(context.Context, Prepared, ToolEnv) (ToolResult, error) {
	return ToolResult{}, nil
}

// yieldPrepared is a validated yield call.
type yieldPrepared struct{}

// Summary describes the call.
func (yieldPrepared) Summary() string { return YieldToolName }

// yieldTimeout returns the timeout a yield call names, or 0 when it names
// none.
//
// Prepare reads the duration with it to validate a call, and the run reads
// it again after the call succeeds.
func yieldTimeout(args json.RawMessage) (time.Duration, error) {
	if len(bytes.TrimSpace(args)) == 0 {
		return 0, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil {
		return 0, InvalidArgsf("%s: expected a JSON object", YieldToolName)
	}
	for key := range fields {
		if key != "timeout" {
			return 0, InvalidArgsf("%s: the call takes no %q", YieldToolName, key)
		}
	}
	raw, ok := fields["timeout"]
	if !ok {
		return 0, nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, InvalidArgsf("%s: the timeout is not a JSON value", YieldToolName)
	}
	text, ok := value.(string)
	if !ok {
		return 0, InvalidArgsf("%s: the timeout must be a Go duration string", YieldToolName)
	}
	timeout, err := time.ParseDuration(text)
	if err != nil {
		return 0, InvalidArgsf("%s: the timeout %q is not a Go duration", YieldToolName, text)
	}
	if timeout <= 0 {
		return 0, InvalidArgsf("%s: the timeout %q must be positive", YieldToolName, text)
	}
	return timeout, nil
}
