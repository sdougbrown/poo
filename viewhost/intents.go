package viewhost

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/umpire-tools/umpire-go"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// protectedIntents answer a permission ask. Consent is the person's at the
// client's own ask UI, so the view surface never routes them.
var protectedIntents = []string{"ask.allow", "ask.deny"}

// intentTable is the base intent table, built once per host.
type intentTable struct {
	engine *umpire.Umpire
	// order is the table's intents in their declared order.
	order []string
}

// newIntentTable builds the embedded table. The table is the client
// contract's own data, checked by its package's tests, so a table that does
// not build is a broken binary rather than a runtime condition.
func newIntentTable() *intentTable {
	schema, err := umpire.ParseSchema(base.Intents)
	if err != nil {
		panic(fmt.Sprintf("viewhost: the base intent table is not an umpire schema: %v", err))
	}
	engine, err := umpire.NewFromSchema(schema)
	if err != nil {
		panic(fmt.Sprintf("viewhost: the base intent table does not build: %v", err))
	}
	return &intentTable{engine: engine, order: schema.FieldOrder}
}

// availability judges every routable intent against the state.
//
// The host holds no permission ask — the client does — so the condition
// only a client answers is supplied false, and the protected intents it
// gates are left out: the client computes their availability itself.
func (t *intentTable) availability(state client.State) map[string]protocol.Availability {
	conditions := client.Conditions(state)
	conditions[client.ConditionAskOutstanding] = false
	checked, err := t.engine.Check(map[string]any{}, conditions, nil)
	out := make(map[string]protocol.Availability, len(t.order))
	for _, id := range t.order {
		if slices.Contains(protectedIntents, id) {
			continue
		}
		if err != nil {
			out[id] = protocol.Availability{Reason: "the host could not judge the intent: " + err.Error()}
			continue
		}
		field := checked[id]
		availability := protocol.Availability{Enabled: field.Enabled}
		if !field.Enabled {
			availability.Reason = field.Reason
		}
		out[id] = availability
	}
	return out
}

// intent is one routable intent: what a client shows for it, and how its
// arguments become the call it routes to.
type intent struct {
	title string
	// args is the JSON schema of the arguments, nil for none.
	args json.RawMessage
	// route decodes the arguments and builds the routed call from the
	// view's own session and the state it is judged against.
	route func(r router, raw json.RawMessage) (method string, params any, rerr *protocol.Error)
}

// router is what a route reads: the session the view renders and its state.
type router struct {
	sessionID string
	state     client.State
}

// intents are the intents the host routes, by id. Each takes its own
// argument type, decoded strictly, and builds the routed params itself: the
// view surface names no session, no run and no wire field the intent does
// not, so it is narrower than the methods it reaches.
var intents = map[string]intent{
	"prompt.submit": {
		title: "Send the prompt",
		args:  json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			var args struct {
				Text string `json:"text"`
			}
			if rerr := decodeArgs(raw, &args); rerr != nil {
				return "", nil, rerr
			}
			if strings.TrimSpace(args.Text) == "" {
				return "", nil, argsInvalid("prompt.submit takes a text that is not empty")
			}
			return protocol.MethodRunPrompt, protocol.PromptParams{SessionID: r.sessionID, Text: args.Text}, nil
		},
	},
	"run.steer": {
		title: "Steer the run",
		args:  json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			var args struct {
				Text string `json:"text"`
			}
			if rerr := decodeArgs(raw, &args); rerr != nil {
				return "", nil, rerr
			}
			if strings.TrimSpace(args.Text) == "" {
				return "", nil, argsInvalid("run.steer takes a text that is not empty")
			}
			return protocol.MethodRunMessage, protocol.MessageParams{SessionID: r.sessionID, Text: args.Text, Mode: "steer"}, nil
		},
	},
	"run.cancel": {
		title: "Cancel the run",
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			if rerr := decodeArgs(raw, &struct{}{}); rerr != nil {
				return "", nil, rerr
			}
			return protocol.MethodRunCancel, protocol.CancelParams{SessionID: r.sessionID, RunID: runID(r.state)}, nil
		},
	},
	"run.background": {
		title: "Move the call to the background",
		args:  json.RawMessage(`{"type":"object","properties":{"handle":{"type":"string"}},"additionalProperties":false}`),
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			var args struct {
				Handle string `json:"handle,omitempty"`
			}
			if rerr := decodeArgs(raw, &args); rerr != nil {
				return "", nil, rerr
			}
			handle := args.Handle
			if handle == "" {
				handle = newestBackgroundable(r.state.Calls)
			}
			if call, ok := r.state.Calls[handle]; !ok || !call.Eligible {
				return "", nil, argsInvalid("run.background names %q, which is no call of this session's that can move to the background", handle)
			}
			return protocol.MethodRunBackground, protocol.BackgroundParams{SessionID: r.sessionID, RunID: runID(r.state), Handle: handle}, nil
		},
	},
	"job.cancel": {
		title: "Cancel the job",
		args:  json.RawMessage(`{"type":"object","properties":{"job":{"type":"string"}},"required":["job"],"additionalProperties":false}`),
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			var args struct {
				Job string `json:"job"`
			}
			if rerr := decodeArgs(raw, &args); rerr != nil {
				return "", nil, rerr
			}
			if job, ok := r.state.Jobs[args.Job]; !ok || !client.JobAlive(job) {
				return "", nil, argsInvalid("job.cancel names %q, which is no running job of this session's", args.Job)
			}
			return protocol.MethodJobCancel, protocol.JobCancelParams{SessionID: r.sessionID, JobID: args.Job}, nil
		},
	},
	"model.select": {
		title: "Switch the chat model",
		args:  json.RawMessage(`{"type":"object","properties":{"model":{"type":"string"}},"required":["model"],"additionalProperties":false}`),
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			var args struct {
				Model string `json:"model"`
			}
			if rerr := decodeArgs(raw, &args); rerr != nil {
				return "", nil, rerr
			}
			entry, ok := r.state.Catalog[args.Model]
			if !ok || !slices.Contains(entry.Ops, string(poo.OpChat)) {
				return "", nil, argsInvalid("model.select names %q, which is no chat model of the catalog's", args.Model)
			}
			return protocol.MethodSessionConfigure, protocol.ConfigureParams{
				SessionID: r.sessionID,
				Models:    &protocol.ModelRoles{Chat: args.Model},
			}, nil
		},
	},
	"reasoning.set": {
		title: "Set the reasoning level",
		args:  json.RawMessage(`{"type":"object","properties":{"level":{"type":"string"}},"required":["level"],"additionalProperties":false}`),
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			var args struct {
				Level string `json:"level"`
			}
			if rerr := decodeArgs(raw, &args); rerr != nil {
				return "", nil, rerr
			}
			levels := reasoningLevels(r.state)
			if args.Level == "" || (len(levels) > 0 && !slices.Contains(levels, args.Level)) {
				return "", nil, argsInvalid("reasoning.set names %q, which is not one of the chat model's levels %v", args.Level, levels)
			}
			return protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: r.sessionID, Reasoning: args.Level}, nil
		},
	},
	"reasoning.cycle": {
		title: "Cycle the reasoning level",
		route: func(r router, raw json.RawMessage) (string, any, *protocol.Error) {
			if rerr := decodeArgs(raw, &struct{}{}); rerr != nil {
				return "", nil, rerr
			}
			next, ok := nextReasoning(r.state)
			if !ok {
				return "", nil, unavailable("the chat model has no levels to climb and no switch to flip")
			}
			return protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: r.sessionID, Reasoning: next}, nil
		},
	},
}

// intent routes a view/intent: the intent is one the host routes, its
// arguments are its own, it is available on the state as it stands, and the
// call it builds goes through the server's own dispatch.
//
// The routed call runs on the request that asked for it, off the owner: a
// view that closes meanwhile does not wait for it, and its result changes
// the view only through the live state it publishes.
func (h *Host) intent(p *projection, params protocol.ViewIntentParams) (json.RawMessage, *protocol.Error) {
	if slices.Contains(protectedIntents, params.Intent) {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataProtectedIntent,
			"%s answers a permission ask: only the client's own ask UI answers one", params.Intent)
	}
	spec, ok := intents[params.Intent]
	if !ok {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownIntent,
			"the view routes no intent %q", params.Intent)
	}
	state, rerr := p.current()
	if rerr != nil {
		return nil, rerr
	}
	r := router{sessionID: p.id, state: state}
	method, routed, rerr := spec.route(r, params.Args)
	if rerr != nil {
		return nil, rerr
	}
	if availability := h.static.table.availability(state)[params.Intent]; !availability.Enabled {
		return nil, unavailable(availability.Reason)
	}
	return h.conn.Dispatch(method, routed)
}

// decodeArgs decodes an intent's arguments strictly: a field the intent does
// not name is refused, as is a value of the wrong type.
func decodeArgs(raw json.RawMessage, v any) *protocol.Error {
	if err := protocol.DecodeParams(raw, v); err != nil {
		return argsInvalid("%v", err)
	}
	return nil
}

// argsInvalid is the refusal for arguments the intent does not take.
func argsInvalid(format string, args ...any) *protocol.Error {
	return protocol.Errorf(protocol.CodeInvalidParams, protocol.DataViewArgsInvalid, format, args...)
}

// unavailable is the refusal for an intent the state does not allow now.
func unavailable(reason string) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "%s", reason)
}

// runID is the run an intent aimed at the current run names.
func runID(state client.State) string {
	if state.Run == nil {
		return ""
	}
	return state.Run.ID
}

// newestBackgroundable returns the newest call that can move to the
// background, and "" when none can.
//
// A session numbers its call handles in the order it makes the calls, after
// a fixed prefix, so the newest handle is the longest and, among equals, the
// greatest.
func newestBackgroundable(calls map[string]protocol.LiveCall) string {
	newest := ""
	for handle, call := range calls {
		if !call.Eligible {
			continue
		}
		if len(handle) > len(newest) || (len(handle) == len(newest) && handle > newest) {
			newest = handle
		}
	}
	return newest
}

// reasoningLevels are the levels the chat model declares, read the way the
// conditions read them.
func reasoningLevels(state client.State) []string {
	levels, _ := client.Conditions(state)["reasoning_levels"].([]string)
	return levels
}

// nextReasoning returns the level a cycle moves the chat model to: the next
// declared level after the current one, wrapping, or — for a model that
// declares none and controls its reasoning with a switch — the switch's other
// setting, off or the endpoint's default.
func nextReasoning(state client.State) (string, bool) {
	if levels := reasoningLevels(state); len(levels) > 0 {
		at := slices.Index(levels, state.Model.Reasoning)
		return levels[(at+1)%len(levels)], true
	}
	if cyclable, _ := client.Conditions(state)["reasoning_cyclable"].(bool); !cyclable {
		return "", false
	}
	if state.Model.Reasoning == "off" {
		return "default", true
	}
	return "off", true
}
