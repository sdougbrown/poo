package viewhost

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	umpire "github.com/umpire-tools/umpire-go"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config/schema"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The forms a host serves. A form is evaluated twice: the client judges the
// draft with the snapshot's schema, conditions and derived tables while the
// person edits, and the host judges what is submitted again before it routes
// anything.
const (
	// formSession switches the session's chat model and reasoning level.
	formSession = "session"
	// formSettings shows the effective settings. It is read-only.
	formSettings = "settings"
)

// formTitles are what the palette shows for each form.
var formTitles = map[string]string{
	formSession:  "Switch the model or reasoning",
	formSettings: "Show the settings",
}

// The session form's fields: the two session/configure takes from it.
const (
	fieldChatModel = "models.chat"
	fieldReasoning = "reasoning"
)

// sessionSchema is the session form's umpire schema: the reasoning field is
// enabled for a model that controls its reasoning, and fair for a level the
// model declares. Both conditions follow the draft model, so the snapshot
// carries them as derived tables.
//
//go:embed forms/session.umpire.json
var sessionSchema []byte

// sessionJudge evaluates sessionSchema. The schema is the host's own data, so
// one that does not build is a broken binary, as the base intent table is.
var sessionJudge = func() *umpire.Umpire {
	parsed, err := umpire.ParseSchema(sessionSchema)
	if err != nil {
		panic(fmt.Sprintf("viewhost: the session form is not an umpire schema: %v", err))
	}
	judge, err := umpire.NewFromSchema(parsed)
	if err != nil {
		panic(fmt.Sprintf("viewhost: the session form does not build: %v", err))
	}
	return judge
}()

// settingsFields are the settings form's fields, one per leaf the settings
// schema declares, by name, so a section's leaves sit together. A leaf's kind
// follows the schema's emptiness rule for it.
//
// The schema is read as plain JSON: the host never judges the settings form —
// it does not route — so it needs the leaves, not an evaluator for the rules.
var settingsFields = func() []protocol.FormField {
	var declared struct {
		Fields map[string]struct {
			IsEmpty string `json:"isEmpty"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(schema.Settings, &declared); err != nil {
		panic(fmt.Sprintf("viewhost: the settings schema does not decode: %v", err))
	}
	kinds := map[string]string{
		string(umpire.EmptyString):  "text",
		string(umpire.EmptyNumber):  "number",
		string(umpire.EmptyBoolean): "bool",
		string(umpire.EmptyArray):   "list",
		// A map leaf shows as text and is masked by the rule below: the
		// form has no object kind, and a map's value never leaves the
		// host.
		string(umpire.EmptyObject): "text",
	}
	names := slices.Sorted(maps.Keys(declared.Fields))
	fields := make([]protocol.FormField, 0, len(names))
	for _, name := range names {
		kind, ok := kinds[declared.Fields[name].IsEmpty]
		if !ok {
			panic(fmt.Sprintf("viewhost: the settings leaf %s has no form kind", name))
		}
		fields = append(fields, protocol.FormField{
			Name:   name,
			Label:  name,
			Kind:   kind,
			Masked: kind == "text" && !slices.Contains(unmaskedText, name),
		})
	}
	return fields
}()

// unmaskedText are the text leaves the settings form shows: each holds a name
// from a closed set — a mode, a role's model, a profile — never prose or a
// path. Every other text leaf is masked, and its value never leaves the host.
var unmaskedText = []string{
	"ui",
	"profile",
	"repl_profile",
	"interactive_profile",
	"tui_profile",
	"roles.chat",
	"roles.decider",
	"roles.compaction",
	"roles.embed",
	"permission.unmatched",
	"permission.fallback",
	"permission.doom_loop.action",
	"context.strategy",
	"tools.bash.executor",
	"tools.codemode.engine",
	"jobs.on_idle",
	"reasoning.chat",
	"session.mode",
	"session.durable.store",
}

// forms are the forms the host serves: the session form always, the settings
// form when the binary links a reader for the settings.
func (o Options) forms() []string {
	if o.DisplaySettings == nil {
		return []string{formSession}
	}
	return []string{formSession, formSettings}
}

// Form answers view/form.
func (h *Host) Form(params protocol.FormParams) (protocol.FormSnapshot, *protocol.Error) {
	p := h.projection(params.SessionID)
	if p == nil {
		return protocol.FormSnapshot{}, sessionClosed(params.SessionID)
	}
	return h.form(p, params.Form)
}

// form builds a form's snapshot for the session's open view.
func (h *Host) form(p *projection, name string) (protocol.FormSnapshot, *protocol.Error) {
	if !slices.Contains(h.opts.forms(), name) {
		return protocol.FormSnapshot{}, unknownForm(name)
	}
	state, rerr := p.current()
	if rerr != nil {
		return protocol.FormSnapshot{}, rerr
	}
	if name == formSession {
		return sessionForm(state), nil
	}
	return h.settingsForm()
}

// FormSubmit answers view/form_submit.
func (h *Host) FormSubmit(params protocol.FormSubmitParams) (json.RawMessage, *protocol.Error) {
	p := h.projection(params.SessionID)
	if p == nil {
		return nil, sessionClosed(params.SessionID)
	}
	switch {
	case !slices.Contains(h.opts.forms(), params.Form):
		return nil, unknownForm(params.Form)
	case params.Form == formSettings:
		return nil, formInvalid("the settings form is read-only: the settings change in their file")
	}
	return h.submitSession(p, params.Values)
}

// sessionForm is the session form over the state: the chat models the
// catalog offers, the levels each declares, and what the session runs now.
func sessionForm(state client.State) protocol.FormSnapshot {
	models := chatModels(state)
	levels := make(map[string]any, len(models))
	settable := make(map[string]any, len(models))
	for _, model := range models {
		conditions := draftConditions(state, model)
		levels[model] = conditions["reasoning_levels"]
		settable[model] = conditions["reasoning_settable"]
	}
	values := map[string]any{}
	if state.Model.Chat != "" {
		values[fieldChatModel] = state.Model.Chat
	}
	if state.Model.Reasoning != "" {
		values[fieldReasoning] = state.Model.Reasoning
	}
	return protocol.FormSnapshot{
		Form:   formSession,
		Schema: sessionSchema,
		Values: values,
		Fields: []protocol.FormField{
			{Name: fieldChatModel, Label: "Chat model", Kind: "select", Options: models},
			{Name: fieldReasoning, Label: "Reasoning", Kind: "select", Options: reasoningOptions(models, levels)},
		},
		Conditions: map[string]any{},
		Derived: map[string]protocol.DerivedCondition{
			"reasoning_levels":   {From: fieldChatModel, Table: levels},
			"reasoning_settable": {From: fieldChatModel, Table: settable},
		},
	}
}

// reasoningOptions are the levels the session form's reasoning field lists:
// every level a chat model it offers declares, the named levels in poo's
// order and the rest after them. Which of them is fair follows the drafted
// model, through the derived table, so a client offers the drafted model's
// levels without asking the host.
func reasoningOptions(models []string, levels map[string]any) []string {
	var options []string
	for _, model := range models {
		declared, _ := levels[model].([]string)
		for _, level := range declared {
			if !slices.Contains(options, level) {
				options = append(options, level)
			}
		}
	}
	rank := func(level string) int {
		if i := slices.Index(protocol.ReasoningLevelNames, level); i >= 0 {
			return i
		}
		return len(protocol.ReasoningLevelNames)
	}
	slices.SortStableFunc(options, func(a, b string) int { return rank(a) - rank(b) })
	return options
}

// chatModels are the models the session form offers: the catalog's chat
// models by name, and the one the session runs when the catalog does not
// list it — a catalog that failed to list still leaves the model in place.
func chatModels(state client.State) []string {
	var models []string
	for name, entry := range state.Catalog {
		if slices.Contains(entry.Ops, client.OpChat) {
			models = append(models, name)
		}
	}
	if state.Model.Chat != "" && !slices.Contains(models, state.Model.Chat) {
		models = append(models, state.Model.Chat)
	}
	slices.Sort(models)
	return models
}

// draftConditions are the conditions the state would answer with model as
// its chat model: the reasoning conditions the client contract derives, read
// for a model the person has not switched to yet.
func draftConditions(state client.State, model string) map[string]any {
	draft := state
	draft.Model.Chat = model
	return client.Conditions(draft)
}

// submitSession judges a session form's values and routes them to
// session/configure with exactly the fields the form names.
//
// The values are the client's draft, so the host judges them itself: a field
// the form does not have is refused, and so is a model the form did not offer
// or a level the umpire finds unfair for the model drafted with it.
func (h *Host) submitSession(p *projection, values map[string]any) (json.RawMessage, *protocol.Error) {
	state, rerr := p.current()
	if rerr != nil {
		return nil, rerr
	}
	draft := map[string]any{}
	for name, value := range values {
		if name != fieldChatModel && name != fieldReasoning {
			return nil, formInvalid("the session form has no field %q", name)
		}
		text, ok := value.(string)
		if !ok {
			return nil, formInvalid("%s takes a string", name)
		}
		if text != "" {
			draft[name] = text
		}
	}
	if len(draft) == 0 {
		return nil, formInvalid("the submit names no model and no level: there is nothing to configure")
	}
	model, _ := draft[fieldChatModel].(string)
	if model == "" {
		model = state.Model.Chat
	}
	configure, ok := client.ChatConfigure(p.id, state, model)
	if !ok {
		return nil, formInvalid("%q is no chat model of the catalog's", model)
	}
	conditions := draftConditions(state, model)
	declared := conditions["reasoning_levels"].([]string)
	// A level's name compares without case, the way a catalog's names
	// arrive: a level that matches a declared one only in case takes the
	// declared name, so the judge and the routed configure see one level.
	if level, ok := draft[fieldReasoning].(string); ok {
		for _, name := range declared {
			if strings.EqualFold(name, level) {
				draft[fieldReasoning] = name
				break
			}
		}
	}
	levels := []any{}
	for _, level := range declared {
		levels = append(levels, level)
	}
	judged, err := sessionJudge.Check(map[string]any{fieldChatModel: model, fieldReasoning: draft[fieldReasoning]},
		map[string]any{"reasoning_settable": conditions["reasoning_settable"], "reasoning_levels": levels}, nil)
	if err != nil {
		return nil, formInvalid("the host could not judge the form: %v", err)
	}
	for _, name := range []string{fieldChatModel, fieldReasoning} {
		if _, sent := draft[name]; !sent {
			continue
		}
		if status := judged[name]; !status.Enabled || !status.Fair {
			return nil, formInvalid("%s: %s", name, status.Reason)
		}
	}
	params := configure
	params.Reasoning, _ = draft[fieldReasoning].(string)
	return h.conn.Dispatch(protocol.MethodSessionConfigure, params)
}

// settingsForm is the settings form: the effective settings settings/get
// answers, read through the binary's display reader, with the free text
// masked and the runtime's condition supplied.
func (h *Host) settingsForm() (protocol.FormSnapshot, *protocol.Error) {
	document, rerr := h.conn.Dispatch(protocol.MethodSettingsGet, protocol.SettingsParams{})
	if rerr != nil {
		return protocol.FormSnapshot{}, rerr
	}
	read, conditions, err := h.opts.DisplaySettings(document)
	if err != nil {
		return protocol.FormSnapshot{}, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
			"the settings could not be read for the form: %v", err)
	}
	values := make(map[string]any, len(read))
	for _, field := range settingsFields {
		if value, ok := read[field.Name]; ok && !field.Masked {
			values[field.Name] = value
		}
	}
	if conditions == nil {
		conditions = map[string]any{}
	}
	conditions["has_wire_client"] = h.conn.PermissionAnswers()
	// The settings form carries no umpire schema: its schema's rules speak a
	// contains op the client's evaluator does not, and a read-only form has
	// nothing to submit or evaluate — the display projection below is the
	// whole contract.
	return protocol.FormSnapshot{
		Form:       formSettings,
		Values:     values,
		Fields:     slices.Clone(settingsFields),
		Conditions: conditions,
		Derived:    map[string]protocol.DerivedCondition{},
	}, nil
}

// formInvalid is the refusal for values that break a form's rules.
func formInvalid(format string, args ...any) *protocol.Error {
	return protocol.Errorf(protocol.CodeInvalidParams, protocol.DataFormInvalid, format, args...)
}
