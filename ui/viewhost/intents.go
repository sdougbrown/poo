package viewhost

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// availability judges every routable intent against the state, through the
// one evaluator the client holds.
//
// The host holds no permission ask — the client does — so the condition
// only a client answers is supplied false, and the protected intents it
// gates are left out: the client computes their availability itself. A
// judge that cannot run refuses every intent with why, rather than offer
// one the host cannot check.
func (s staticView) availability(state client.State) map[string]protocol.Availability {
	judged, err := s.evaluator.Availability(state, false)
	if err != nil {
		out := make(map[string]protocol.Availability, len(s.evaluator.Order()))
		for _, intent := range s.evaluator.Order() {
			if slices.Contains(base.ProtectedIntents, intent) {
				continue
			}
			out[intent] = protocol.Availability{Reason: "the host could not judge the intent: " + err.Error()}
		}
		return out
	}
	out := make(map[string]protocol.Availability, len(judged))
	for intent, entry := range judged {
		if slices.Contains(base.ProtectedIntents, intent) {
			continue
		}
		out[intent] = entry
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
	// served says the host answers the intent itself: its route is the
	// view's own method, which the server's dispatch never hands a host.
	served bool
}

// intents are the intents the host presents, by id: what a client shows
// for each, and the argument schema it asks for. The call the arguments
// route to is the client's own table (client.RouteIntent), which names no
// session, no run and no wire field the intent does not, so it is narrower
// than the methods it reaches.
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
	"form.open": {
		title:  "Open a form",
		args:   json.RawMessage(`{"type":"object","properties":{"form":{"type":"string"}},"required":["form"],"additionalProperties":false}`),
		served: true,
	},
}

// intent routes a view/intent: the intent is one the host routes, its
// arguments are its own, it is available on the state as it stands, and the
// call it builds goes through the server's own dispatch — except the served
// intents, whose routes the host answers itself.
//
// The routed call runs on the request that asked for it, off the owner: a
// view that closes meanwhile does not wait for it, and its result changes
// the view only through the live state it publishes.
func (h *Host) intent(p *projection, params protocol.ViewIntentParams) (json.RawMessage, *protocol.Error) {
	if slices.Contains(base.ProtectedIntents, params.Intent) {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataProtectedIntent,
			"%s answers a permission ask: only the client's own ask UI answers one", params.Intent)
	}
	if params.Intent == reloadIntent && h.opts.ReloadPlugins != nil {
		return p.reload(params.Args)
	}
	if strings.HasPrefix(params.Intent, plugin.IntentPrefix) {
		return p.pluginIntent(params.Intent, params.Args)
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
	if availability := h.static.availability(state)[params.Intent]; !availability.Enabled {
		return nil, unavailable(availability.Reason)
	}
	// A served intent's route is the view's own method, which the server's
	// dispatch never hands a host: the host answers it itself, and the
	// table's served flag names the intent so the exception is visible
	// where the routes are read.
	if intents[params.Intent].served {
		form, ok := routed.(protocol.FormParams)
		if !ok {
			return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
				"%s is served by the view but routed no form", params.Intent)
		}
		snapshot, rerr := h.form(p, form.Form)
		if rerr != nil {
			return nil, rerr
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
				"the form could not be encoded: %v", err)
		}
		return encoded, nil
	}
	return h.conn.Dispatch(method, routed)
}

// pluginIntent runs a plugin intent's handler on the owner, where every call
// into the session's plugins runs. The handler changes only its plugin's own
// state, and what it changes reaches the client as the view's next update.
//
// A slash command's intent is the exception the declaration makes: its call is
// read on the owner, and the registered command itself runs off it, so a long
// command never holds the view's rendering.
func (p *projection) pluginIntent(id string, args json.RawMessage) (json.RawMessage, *protocol.Error) {
	var (
		rerr     *protocol.Error
		registry *plugin.SlashRun
		owner    *plugin.Session
		panel    *protocol.Panel
		pending  []plugin.Rename
		dir      string
		ctx      = context.Background()
	)
	if err := p.call(func() {
		if p.view == nil {
			rerr = viewNotOpen(p.id)
			return
		}
		p.refresh()
		run, err := p.plugins.SlashIntent(id, args, p.pluginView())
		if run.Handled {
			if run.Changed {
				p.view.stale = true
			}
			if err == nil {
				registry = &run
				owner = p.plugins
				dir = p.state.Session.WorkingDir
				// The view's context ends the command with the view:
				// a person who closes it stops what it started.
				ctx = p.view.ctx
			}
			pending = p.plugins.TakeRenames()
			rerr = err
			return
		}
		changed, err := p.plugins.Intent(id, args, p.pluginView())
		panel = p.plugins.LivePanel(id)
		if changed {
			p.view.stale = true
		}
		pending = p.plugins.TakeRenames()
		rerr = err
	}); err != nil {
		return nil, err
	}
	if rerr != nil {
		return nil, rerr
	}
	if panel != nil {
		return commandResult(protocol.CommandResult{Panel: panel})
	}
	if registry != nil {
		if len(registry.Commands) != 0 {
			return p.renderCommands(ctx, id, dir, registry.Commands, owner)
		}
		answer, rerr := p.host.runRegistry(ctx, p.id, dir, registry.Call)
		if rerr == nil {
			// The before-handler asked for the name, and the command ran:
			// now it lands. A refused command leaves the session unnamed.
			for _, name := range pending {
				p.queueRename(name)
			}
		}
		return answer, rerr
	}
	for _, name := range pending {
		p.queueRename(name)
	}
	return json.RawMessage("{}"), nil
}

// runRegistry runs a slash command's registered command off the owner, on the
// request that asked for it, and answers the client with what it wrote.
//
// The command is the session's: its id is what a manifest's session:id
// resolves to, and it runs in the directory the session works in. The answer
// is the person's to read, so the client shows the text and the exit status
// together.
func (h *Host) runRegistry(ctx context.Context, sessionID, dir string, call plugin.SlashCall) (json.RawMessage, *protocol.Error) {
	if h.opts.Registry == nil {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable,
			"this process runs no CLI registry, so %s cannot run", call.Command)
	}
	text, err := h.opts.Registry.Run(ctx, RegistryCall{
		SessionID: sessionID,
		Dir:       dir,
		Command:   call.Command,
		Args:      call.Args,
	})
	if err != nil {
		var refusal *RegistryRefusal
		if errors.As(err, &refusal) {
			return nil, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataViewArgsInvalid, "%s: %v", call.Command, refusal)
		}
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "%s did not run: %v", call.Command, err)
	}
	return commandResult(protocol.CommandResult{Notice: text})
}

func (p *projection) renderCommands(ctx context.Context, id, dir string, commands []string, owner *plugin.Session) (json.RawMessage, *protocol.Error) {
	registry := p.host.opts.Registry
	if registry == nil {
		return nil, unavailable("this process runs no CLI registry")
	}
	results := make([]plugin.SlashResult, len(commands))
	var group sync.WaitGroup
	for i, name := range commands {
		group.Go(func() {
			text, err := registry.Run(ctx, RegistryCall{SessionID: p.id, Dir: dir, Command: name, Args: map[string]any{}, RequireJSON: true})
			results[i] = plugin.NewSlashResult(name, text, err)
		})
	}
	group.Wait()
	var result protocol.CommandResult
	var rerr *protocol.Error
	if err := p.call(func() {
		if p.view == nil || ctx.Err() != nil {
			rerr = viewNotOpen(p.id)
			return
		}
		p.refresh()
		if owner != p.plugins {
			rerr = unavailable("UI plugins changed while the command was running")
			return
		}
		result, rerr = p.plugins.RenderSlash(id, p.pluginView(), results)
		if rerr != nil {
			p.view.stale = true
		}
	}); err != nil {
		return nil, err
	}
	if rerr != nil {
		return nil, rerr
	}
	return commandResult(result)
}

func commandResult(result protocol.CommandResult) (json.RawMessage, *protocol.Error) {
	answer, err := json.Marshal(result)
	if result.Panel != nil && len(answer) > slotLimit {
		return nil, unavailable("panel exceeds the 16 KiB limit")
	}
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "the command's answer could not be encoded: %v", err)
	}
	return answer, nil
}

// unavailable is the refusal for an intent the state does not allow now.
func unavailable(reason string) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "%s", reason)
}
