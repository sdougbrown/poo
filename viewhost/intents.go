package viewhost

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/umpire-tools/umpire-go"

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

// intent is one routable intent and what a client shows for it. The call
// its arguments route to is the client's one table (client.RouteIntent),
// which the view and every client's own path read.
type intent struct {
	title string
	// args is the JSON schema of the arguments, nil for none.
	args json.RawMessage
}

// intents are the intents the host routes, by id. Each takes its own
// argument type, decoded strictly, and builds the routed params itself: the
// view surface names no session, no run and no wire field the intent does
// not, so it is narrower than the methods it reaches.
var intents = map[string]intent{
	"prompt.submit": {
		title: "Send the prompt",
		args:  json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
	},
	"run.steer": {
		title: "Steer the run",
		args:  json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
	},
	"run.cancel": {
		title: "Cancel the run",
	},
	"run.background": {
		title: "Move the call to the background",
		args:  json.RawMessage(`{"type":"object","properties":{"handle":{"type":"string"}},"additionalProperties":false}`),
	},
	"job.cancel": {
		title: "Cancel the job",
		args:  json.RawMessage(`{"type":"object","properties":{"job":{"type":"string"}},"required":["job"],"additionalProperties":false}`),
	},
	"model.select": {
		title: "Switch the chat model",
		args:  json.RawMessage(`{"type":"object","properties":{"model":{"type":"string"}},"required":["model"],"additionalProperties":false}`),
	},
	"reasoning.set": {
		title: "Set the reasoning level",
		args:  json.RawMessage(`{"type":"object","properties":{"level":{"type":"string"}},"required":["level"],"additionalProperties":false}`),
	},
	"reasoning.cycle": {
		title: "Cycle the reasoning level",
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
	if _, ok := intents[params.Intent]; !ok {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownIntent,
			"the view routes no intent %q", params.Intent)
	}
	state, rerr := p.current()
	if rerr != nil {
		return nil, rerr
	}
	method, routed, rerr := client.RouteIntent(client.Router{SessionID: p.id, State: state}, params.Intent, params.Args)
	if rerr != nil {
		return nil, rerr
	}
	if availability := h.static.table.availability(state)[params.Intent]; !availability.Enabled {
		return nil, unavailable(availability.Reason)
	}
	return h.conn.Dispatch(method, routed)
}

// decodeArgs decodes an intent's arguments strictly: a field the intent does

// unavailable is the refusal for an intent the state does not allow now.
func unavailable(reason string) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "%s", reason)
}

// newestBackgroundable returns the newest call that can move to the
// background, and "" when none can.
//
// The newest is the core's rule: handles number in call order, so the
