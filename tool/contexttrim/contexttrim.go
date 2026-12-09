// Package contexttrim offers model-directed trims of recent tool results.
package contexttrim

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sdougbrown/poo"
)

type Tool struct{}

func (Tool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:        poo.ContextTrimToolName,
		Description: "Trim a text result from the previous model turn out of the next request. The session log keeps the original.",
		Class:       poo.ClassSideEffecting, PrimaryArg: "handle",
		Schema: json.RawMessage(`{
   "type":"object",
   "required":["handle"],
   "properties":{
    "handle":{"type":"string","description":"The result handle, for example r12."},
    "keep_lines":{"type":"array","description":"Ordered inclusive [first,last] ranges in the result body, counted from 1 without the handle header. Omit to keep only a marker.","items":{"type":"array","items":{"type":"integer"},"minItems":2,"maxItems":2}}
   },
   "additionalProperties":false
  }`),
	}
}

type args struct {
	Handle    string  `json:"handle"`
	KeepLines [][]int `json:"keep_lines"`
}

type prepared struct {
	handle string
	keep   [][2]int
}

func (p prepared) Summary() string { return "trim " + p.handle }

func (Tool) Prepare(raw json.RawMessage, _ poo.PrepareEnv) (poo.Prepared, error) {
	var a args
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, poo.InvalidArgsf("context_trim: %v", err)
	}
	if a.Handle == "" {
		return nil, poo.InvalidArgsf("context_trim: handle is required")
	}
	p := prepared{handle: a.Handle}
	for _, line := range a.KeepLines {
		if len(line) != 2 {
			return nil, poo.InvalidArgsf("context_trim: each range needs two line numbers")
		}
		p.keep = append(p.keep, [2]int(line))
	}
	return p, nil
}

func (Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	p := in.(prepared)
	if env.TrimResult == nil {
		return poo.ToolResult{Text: "context_trim is only available as a foreground model call", IsError: true}, nil
	}
	if err := env.TrimResult(ctx, p.handle, p.keep); err != nil {
		return poo.ToolResult{Text: "context_trim: " + err.Error(), IsError: true}, nil
	}
	return poo.ToolResult{Text: fmt.Sprintf("Trimmed %s from the active context; the original is retained.", p.handle)}, nil
}
