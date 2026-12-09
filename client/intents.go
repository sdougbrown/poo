package client

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	umpire "github.com/umpire-tools/umpire-go"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/wire/protocol"
)

// OpChat is the catalog operation that serves chat: the one model.select
// switches to.
const OpChat = "chat"

// ChatConfigure builds the session/configure a chat-model switch routes, and
// says whether the model may take the chat role: the session's active model,
// which the catalog may have stopped naming, or a catalog entry with the
// chat operation. The model.select intent and the view host's session form
// share it, so the two surfaces cannot answer the same switch differently.
func ChatConfigure(sessionID string, state State, model string) (protocol.ConfigureParams, bool) {
	if model != state.Model.Chat {
		entry, ok := state.Catalog[model]
		if !ok || !slices.Contains(entry.Ops, OpChat) {
			return protocol.ConfigureParams{}, false
		}
	}
	return protocol.ConfigureParams{SessionID: sessionID, Models: &protocol.ModelRoles{Chat: model}}, true
}

// OpSystemOne and OpDecisions are the catalog operations a decision model
// serves: the decider role takes a model that serves either.
const (
	OpSystemOne = "systemone"
	OpDecisions = "decisions"
)

// RoleOps maps a role's name to the catalog operations the role's model
// must serve, in the listing order the role pickers show. The values read
// the catalog's own OpsForRole table — one mapping serves the picker that
// offers by operations and the validator that refuses by operations.
// The compaction role is absent: the wire's configure applies only the
// chat and decider roles, so no surface may offer its move.
var RoleOps = map[string][]string{
	string(catalog.RoleChat):    catalogOpsFor(catalog.RoleChat),
	string(catalog.RoleDecider): catalogOpsFor(catalog.RoleDecider),
}

// catalogOpsFor flattens the catalog's operations for one role into the
// plain names the client's checks compare against.
func catalogOpsFor(role catalog.Role) []string {
	ops := catalog.OpsForRole(role)
	names := make([]string, len(ops))
	for i, op := range ops {
		names[i] = string(op)
	}
	return names
}

// RoleConfigurable says whether the model may take the role: the role's
// current model, which the catalog may have stopped naming, or a catalog
// entry whose operations serve the role. The role pickers filter their
// lists with it, beside RoleConfigure's check.
func RoleConfigurable(state State, role, model string) bool {
	entry, ok := state.Catalog[model]
	if !ok {
		return false
	}
	for _, op := range RoleOps[role] {
		if slices.Contains(entry.Ops, op) {
			return true
		}
	}
	return false
}

// RoleConfigure builds the session/configure a role move routes, and says
// whether the model may take the role: the role's current model, which the
// catalog may have stopped naming, or a catalog entry whose operations
// serve the role. The chat role is a chat-model switch in every way the
// wire reads, so it goes the way ChatConfigure goes — one rule serves
// every surface that moves the chat model. The role picker and any other
// surface that moves one role share the rest, so no two surfaces answer
// one move differently.
func RoleConfigure(sessionID string, state State, role, model string) (protocol.ConfigureParams, bool) {
	changes := &protocol.ModelRoles{}
	switch role {
	case "chat":
		params, ok := ChatConfigure(sessionID, state, model)
		if !ok {
			return protocol.ConfigureParams{}, false
		}
		return params, true
	case "decider":
		changes.Decider = model
		if model != state.Roles.Decider && !RoleConfigurable(state, role, model) {
			return protocol.ConfigureParams{}, false
		}
	case "compaction":
		// The wire's configure applies no compaction step, so a move of
		// this role is a no-op the client would read as success. No
		// surface offers it, and one that iterates RoleOps never sees it.
		return protocol.ConfigureParams{}, false
	default:
		return protocol.ConfigureParams{}, false
	}
	return protocol.ConfigureParams{SessionID: sessionID, Models: changes}, true
}

// IntentEvaluator judges the base intent table over a state's conditions.
type IntentEvaluator struct {
	engine *umpire.Umpire
	// order is the table's intents in their declared order.
	order []string
}

// NewIntentEvaluator builds the base intent table's evaluator. The table is
// the contract's own data, checked by the client's tests, so a table that
// does not build is a broken binary rather than a runtime condition: the
// error names the fault for the caller's panic.
func NewIntentEvaluator() (*IntentEvaluator, error) {
	schema, err := umpire.ParseSchema(base.Intents)
	if err != nil {
		return nil, fmt.Errorf("the base intent table is not an umpire schema: %w", err)
	}
	engine, err := umpire.NewFromSchema(schema)
	if err != nil {
		return nil, fmt.Errorf("the base intent table does not build: %w", err)
	}
	return &IntentEvaluator{engine: engine, order: schema.FieldOrder}, nil
}

// Availability judges every intent in the table against the state's
// conditions, with the ask-outstanding answer the caller holds — the one
// condition only a client's own ask UI answers. The protected intents are
// judged like the rest; a surface that must not offer them leaves them out
// of what it shows.
func (e *IntentEvaluator) Availability(state State, askOutstanding bool) (map[string]protocol.Availability, error) {
	conditions := Conditions(state)
	conditions[ConditionAskOutstanding] = askOutstanding
	checked, err := e.engine.Check(map[string]any{}, conditions, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]protocol.Availability, len(checked))
	for intent, entry := range checked {
		out[intent] = protocol.Availability{Enabled: entry.Enabled, Reason: entry.Reason}
	}
	return out, nil
}

// Order is the table's intents in their declared order.
func (e *IntentEvaluator) Order() []string { return e.order }

// NewestHandle is the newest of the tool-call handles: handles number in
// call order — the core's r<n>, session-monotonic — so the newest is the
// longest and, among equals, the greatest. One order, for the readers of
// the live state's calls that pick a call as the latest.
func NewestHandle(handles []string) string {
	newest := ""
	for _, handle := range handles {
		if len(handle) > len(newest) || (len(handle) == len(newest) && handle > newest) {
			newest = handle
		}
	}
	return newest
}

// Router is what an intent's route reads: the session the view or the
// client drives, and the state the intent is judged against.
type Router struct {
	SessionID string
	State     State
}

// RouteIntent decodes an intent's arguments and names the wire call the
// intent routes to: the method and the params to send.
//
// The intents are the base table's (client/base), and every intent the
// table names but the protected ones has a route here — the intents'
// tests hold that rule, so an intent added to the table without a route
// is a failing test, not a key a client eats. The protected intents are
// absent: consent is the person's at the client's own ask UI, and no
// route answers them.
func RouteIntent(r Router, intent string, raw json.RawMessage) (method string, params any, rerr *protocol.Error) {
	route, ok := intentRoutes[intent]
	if !ok {
		return "", nil, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownIntent,
			"the client routes no intent %q", intent)
	}
	return route(r, raw)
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

// runID is the run an intent aimed at the current run names.
func runID(state State) string {
	if state.Run == nil {
		return ""
	}
	return state.Run.ID
}

// intentRoutes are the intents' routes, by id. Each takes its own argument
// type, decoded strictly, and builds the routed params itself: the surface
// names no session, no run and no wire field the intent does not, so it is
// narrower than the methods it reaches.
var intentRoutes = map[string]func(r Router, raw json.RawMessage) (string, any, *protocol.Error){
	"prompt.submit": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Text string `json:"text"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		if strings.TrimSpace(args.Text) == "" {
			return "", nil, argsInvalid("prompt.submit takes a text that is not empty")
		}
		return protocol.MethodRunPrompt, protocol.PromptParams{SessionID: r.SessionID, Text: args.Text}, nil
	},
	"run.steer": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Text string `json:"text"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		if strings.TrimSpace(args.Text) == "" {
			return "", nil, argsInvalid("run.steer takes a text that is not empty")
		}
		return protocol.MethodRunMessage, protocol.MessageParams{SessionID: r.SessionID, Text: args.Text, Mode: "steer"}, nil
	},
	"run.cancel": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		if rerr := decodeArgs(raw, &struct{}{}); rerr != nil {
			return "", nil, rerr
		}
		return protocol.MethodRunCancel, protocol.CancelParams{SessionID: r.SessionID, RunID: runID(r.State)}, nil
	},
	"run.background": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Handle string `json:"handle,omitempty"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		handle := args.Handle
		if handle == "" {
			var handles []string
			for handle, call := range r.State.Calls {
				if call.Eligible {
					handles = append(handles, handle)
				}
			}
			handle = NewestHandle(handles)
		}
		if call, ok := r.State.Calls[handle]; !ok || !call.Eligible {
			return "", nil, argsInvalid("run.background names %q, which is no call of this session's that can move to the background", handle)
		}
		return protocol.MethodRunBackground, protocol.BackgroundParams{SessionID: r.SessionID, RunID: runID(r.State), Handle: handle}, nil
	},
	"job.cancel": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Job string `json:"job"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		if job, ok := r.State.Jobs[args.Job]; !ok || !JobAlive(job) {
			return "", nil, argsInvalid("job.cancel names %q, which is no running job of this session's", args.Job)
		}
		return protocol.MethodJobCancel, protocol.JobCancelParams{SessionID: r.SessionID, JobID: args.Job}, nil
	},
	"model.select": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Model string `json:"model"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		params, ok := ChatConfigure(r.SessionID, r.State, args.Model)
		if !ok {
			return "", nil, argsInvalid("model.select names %q, which is no chat model of the catalog's", args.Model)
		}
		return protocol.MethodSessionConfigure, params, nil
	},

	"reasoning.set": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Level string `json:"level"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		// The levels a level is set to are the ones the availability
		// judge reads: the catalog's for the chat model when it lists
		// it, the snapshot's own row when it does not — a fitted
		// snapshot drops the row, and the check must not no-op with it.
		entry, listed := r.State.Catalog[r.State.Model.Chat]
		_, levels := reasoningOf(r.State, entry, listed)
		if args.Level == "" || (len(levels) > 0 && !slices.ContainsFunc(levels, func(level string) bool { return strings.EqualFold(level, args.Level) })) {
			return "", nil, argsInvalid("reasoning.set names %q, which is not one of the chat model's levels %v", args.Level, levels)
		}
		return protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: r.SessionID, Reasoning: args.Level}, nil
	},
	// A form's snapshot is the view's own method: a client without a host
	// has no form to open, and its call is refused as the surface it did
	// not negotiate.
	"form.open": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		var args struct {
			Form string `json:"form"`
		}
		if rerr := decodeArgs(raw, &args); rerr != nil {
			return "", nil, rerr
		}
		if args.Form == "" {
			return "", nil, argsInvalid("form.open takes the name of a form")
		}
		return protocol.MethodViewForm, protocol.FormParams{SessionID: r.SessionID, Form: args.Form}, nil
	},
	"reasoning.cycle": func(r Router, raw json.RawMessage) (string, any, *protocol.Error) {
		if rerr := decodeArgs(raw, &struct{}{}); rerr != nil {
			return "", nil, rerr
		}
		entry, listed := r.State.Catalog[r.State.Model.Chat]
		mode, levels := reasoningOf(r.State, entry, listed)
		level, ok := NextReasoningLevel(levels, r.State.Model.Reasoning, mode)
		if !ok {
			return "", nil, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable,
				"the chat model has no levels to climb and no switch to flip")
		}
		return protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: r.SessionID, Reasoning: level}, nil
	},
}
