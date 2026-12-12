package responses

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/support"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// ShapeReasoning returns the request's reasoning control.
//
// The model info holds the rule. A Responses endpoint takes an effort level.
// A model that controls its reasoning another way is a configuration error.
// Its request would silently reason as much as it likes.
//
// The default names a request that carries no reasoning, and it sends none.
// Off is spelled "none" here whatever word the model's catalog uses. The
// subject names the endpoint in a failure, so the reader knows which
// transport refused the setting.
func ShapeReasoning(setting string, info core.ModelInfo, subject, summary string) (*Reasoning, error) {
	fields, err := info.ReasoningFields(setting)
	if err != nil {
		return nil, support.ConfigErrorf("%s", support.ReasonError(err))
	}
	effort := ""
	off := false
	for _, field := range fields {
		if field.Path != core.ReasoningPathEffort {
			return nil, support.ConfigErrorf("%s takes an effort level, not %s", subject, field.Path)
		}
		value, ok := field.Value.(string)
		if !ok {
			return nil, support.ConfigErrorf("the reasoning effort %v is not a level", field.Value)
		}
		effort = value
		off = slices.Contains(core.ReasoningOffWords, effort)
	}
	if IsPersistent(effort) {
		return &Reasoning{Experimental: &ReasoningExperimental{
			Persistent: &ReasoningPersistent{Deadline: PersistentDeadline},
		}}, nil
	}
	if effort == "" {
		return nil, nil
	}
	if off {
		return &Reasoning{Effort: "none"}, nil
	}
	return &Reasoning{Effort: effort, Summary: summary}, nil
}

// PersistentDeadline is the only deadline the API takes.
const PersistentDeadline = "24h"

// IsPersistent reports whether a reasoning setting asks for persistent
// reasoning.
func IsPersistent(setting string) bool {
	return strings.EqualFold(strings.TrimSpace(setting), core.ReasoningLevelPersistent)
}

// SilenceBound returns the progress and idle bound a request body needs.
//
// A persistent turn may reason for its whole deadline without sending an
// event, and the default bounds would end a healthy one. The bound is the
// deadline plus the default margin, which still catches a stream that never
// ends. A body that asks for anything else keeps the defaults, and returns
// zero.
//
// The body is read, not the request it came from: a fork sends the snapshot's
// body, and that is where its reasoning setting lives.
func SilenceBound(body []byte) time.Duration {
	var req struct {
		Reasoning *Reasoning `json:"reasoning"`
	}
	if err := json.Unmarshal(body, &req); err != nil || !req.Reasoning.Persistent() {
		return 0
	}
	deadline, err := time.ParseDuration(PersistentDeadline)
	if err != nil {
		return support.DefaultProgressTimeout
	}
	return deadline + support.DefaultProgressTimeout
}

// WithClock returns the tools with the hosted clock added when the request
// asks for persistent reasoning.
//
// A persistent request includes the clock: the model checks the time it has
// left against the deadline. The endpoint runs the clock, so no tool result
// is sent for it.
func WithClock(tools []Tool, reasoning *Reasoning) []Tool {
	if !reasoning.Persistent() {
		return tools
	}
	return append(tools, Tool{Type: "clock", Hosted: true})
}

// WithoutHostedTools returns the tools without the ones the endpoint hosts.
//
// A compaction offers none of them: the hosted clock belongs to a persistent
// turn, and a compaction is not one.
func WithoutHostedTools(tools []Tool) []Tool {
	out := make([]Tool, 0, len(tools))
	for _, tool := range tools {
		if !tool.Hosted {
			out = append(out, tool)
		}
	}
	return out
}

// ShapeTools returns the tools the request offers, in the order it sends
// them.
//
// A Responses endpoint makes native tool calls only. A model that asks for
// the tools to be described in the prompt is a configuration error: its calls
// would never reach the wire. The subject names the endpoint in a failure.
func ShapeTools(specs []core.ToolSpec, mode, subject string) ([]Tool, error) {
	switch mode {
	case "none":
		return nil, nil
	case "native", "auto", "":
	default:
		return nil, support.ConfigErrorf("%s makes native tool calls, so %q is not a tools mode it serves", subject, mode)
	}
	out := make([]Tool, 0, len(specs))
	for _, spec := range transport.SortedTools(specs) {
		parameters := spec.Schema
		if len(parameters) == 0 {
			parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, Tool{
			Type:        "function",
			Name:        spec.Name,
			Description: spec.Description,
			Parameters:  parameters,
			Strict:      false,
		})
	}
	return out, nil
}
