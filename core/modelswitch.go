package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
)

// ModelSwitch is the outcome of a model switch.
//
// The switch itself succeeds even when it carries a warning: a warning
// says what the caller should know about the run that follows.
type ModelSwitch struct {
	// From is the name of the model the session talked to.
	From string `json:"from"`
	// To is the name of the model the session talks to now.
	To string `json:"to"`
	// Warnings are the things the caller should know about the switch.
	Warnings []string `json:"warnings,omitempty"`
}

// SetModel switches the session to another chat model.
//
// The switch happens between the runs: a session with a run going
// refuses it, and the wire answers "busy".
//
// The checks are the plan's, in order:
//
//  1. The new model serves the chat operation. A model that does not is
//     a session_incompatible failure.
//  2. The history holds no required provider block from another API. A
//     block that is not required is left out of the requests, and the
//     omission is recorded.
//  3. The view fits the new model's prompt limit. A view that does not
//     fit is a warning, not a refusal: the history is never truncated,
//     and the next run's gate tries compaction before it settles
//     context_exhausted.
//
// The system prompt is rendered in the switch, because the environment
// section names the model and the model info selects the variant. A prompt
// that cannot render in the new environment refuses the switch.
//
// The transport is the session's chat transport when the call names none,
// and the one given when it does. A model on another endpoint needs its
// own transport.
func (s *Session) SetModel(info ModelInfo, transport ...ChatTransport) (ModelSwitch, error) {
	if len(transport) > 1 {
		return ModelSwitch{}, errors.New("poo: a model switch takes at most one transport")
	}
	var tr ChatTransport
	if len(transport) == 1 {
		tr = transport[0]
	}
	// A switch is a configure with only the chat step, so both entry points
	// share one ordering: the record is written before the revision that
	// shows the new model, and the event follows the revision.
	res, err := s.Configure(Configuration{Chat: &ModelConfiguration{Info: info, Transport: tr}})
	if res.ModelSwitch == nil {
		return ModelSwitch{}, err
	}
	return *res.ModelSwitch, err
}

func switchWindow(name string, declared, previous int) (int, []string) {
	if declared > 0 {
		return declared, nil
	}
	return previous, []string{fmt.Sprintf(
		"the model %q declares no context limit, so the session keeps the %d-token window",
		name, previous)}
}

// setModelLocked validates and installs a chat model switch while the caller
// holds s.mu. It registers the models_changed write in the same critical
// section as the admitted switch. An unload then samples the outstanding
// write instead of overtaking the switch. It does not publish live state or
// write the record: Configure submits the write outside the lock, then
// publishes and emits.
func (s *Session) setModelLocked(info ModelInfo, transport ChatTransport) (modelSwitchCommit, error) {
	// A change is admitted when a prompt would be: between runs.
	if err := s.admissionErrLocked(); err != nil {
		return modelSwitchCommit{}, err
	}
	// The model must serve the operation the chat role needs.
	if !info.HasOp(OpChat) {
		return modelSwitchCommit{}, &ProviderError{
			Kind: ProviderKindSessionIncompatible,
			Message: fmt.Sprintf("the model %q does not serve the %q operation",
				modelLabel(info), OpChat),
		}
	}
	name := modelLabel(info)
	if name == "" {
		return modelSwitchCommit{}, fmt.Errorf("poo: the model has no name")
	}
	// The wire API stays the one the session speaks unless the new model
	// names another one.
	api := info.API
	if api == "" {
		api = s.opts.Model.API
	}
	// The history must hold no required block from another API: the
	// request cannot be made without it.
	omitted, err := foreignBlocks(s.history, api)
	if err != nil {
		return modelSwitchCommit{}, err
	}
	// The view must fit the new model's prompt limit and leave room to
	// answer in its window. It is never truncated, so a view that does
	// not fit is a warning. The gate tries compaction before its budget
	// check, so a session with a compactor carries a qualified warning.
	limit, warnings := switchWindow(name, info.ContextLimit, s.opts.Model.ContextLimit)
	promptLimit := PromptLimitOf(limit, info.InputLimit)
	if exhausted, reason := s.contextExhaustedLocked(info, limit); exhausted {
		settle := "the next run settles context_exhausted"
		if s.opts.Compactor != nil {
			settle = "the next run settles context_exhausted unless a compaction restores room"
		}
		warnings = append(warnings, fmt.Sprintf(
			"the current view does not fit the %d-token prompt limit of %q: %s; %s",
			promptLimit, name, reason, settle))
	}

	// The family guidance is a profile's opt-in, and the section rides
	// the variant: the family's own warning says when it cannot follow
	// the model the session is switching to. A prompt without the
	// section — a raw one, or a profile that never opted in — stays
	// unmentioned. The note joins the warnings before the outcome is
	// built, so the result, the record, and the event carry the same
	// list.
	if warning, ok := prompt.FamilyWarning(s.promptBuilder, info.PromptVariant); ok {
		warnings = append(warnings, warning)
	}

	from := modelLabel(s.opts.Model)
	outcome := ModelSwitch{From: from, To: name, Warnings: warnings}

	// The model info selects the prompt's variant, and the environment
	// section names the model, so the prompt renders again in the new
	// environment. A prompt that cannot render there refuses the switch,
	// and the session keeps the model and the prompt it had.
	modelID := modelIdentifier(info)

	env := s.promptBuilder.Env()
	env.Model = modelID
	env.API = string(api)
	env.Variant = info.PromptVariant
	promptText, promptSections, err := renderPrompt(s.promptBuilder.WithEnv(env), s.opts.SystemPrompt)
	if err != nil {
		return modelSwitchCommit{}, err
	}

	// The model keeps the identifier the endpoint calls it by, and the
	// name is the fallback. The wire API stays the one the session
	// speaks, so the model info and the session agree.
	info.ModelID = modelID
	info.API = api
	info.ContextLimit = limit
	// Claim the models_changed write under this lock with the admitted
	// switch. An unload then samples the outstanding write instead of
	// overtaking the switch before its record is registered.
	gate, ok := s.beginWriteLocked("session.models_changed")
	if !ok {
		return modelSwitchCommit{}, ErrSessionClosed
	}
	// The switch itself: the transport, the model's identity, the
	// window and the output limit.
	var replaced ChatTransport
	if transport != nil && !sameTransport(transport, s.opts.Transport) {
		replaced = s.opts.Transport
		s.opts.Transport = transport
	}
	// A native compaction's guard compares the input the last compaction left
	// against the window that measured it. A change to the window or to the
	// endpoint's input cap therefore starts the guard over.
	if info.ContextLimit != s.opts.Model.ContextLimit || info.InputLimit != s.opts.Model.InputLimit {
		s.compactedInput = 0
		s.compactedReportPending = false
	}
	s.opts.Model = info
	s.clearLastRenderedLocked(s.run)
	// The level the session runs at is the new model's to take: a level
	// it refuses would be a configuration error on every request.
	s.resetReasoningLocked()
	s.promptVariant = info.PromptVariant
	s.promptBuilder = s.promptBuilder.WithEnv(env)
	s.promptText = promptText
	s.promptSections = promptSections
	return modelSwitchCommit{outcome: outcome, omitted: omitted, replaced: replaced, gate: gate}, nil
}

func sameTransport(a, b ChatTransport) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

// ModelSwitchHooks are the seams a model switch is tested at.
type ModelSwitchHooks struct {
	// BeforeModelsChangedWrite runs after an admitted chat model switch
	// releases the session's lock and before its session.models_changed
	// record is submitted.
	BeforeModelsChangedWrite func()
}

// SetModelSwitchHooks installs the model switch hooks and returns a
// function that removes them.
func (s *Session) SetModelSwitchHooks(hooks *ModelSwitchHooks) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.modelSwitchHooks
	s.modelSwitchHooks = hooks
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.modelSwitchHooks = prev
	}
}

// modelSwitchHook runs the named model switch hook, if the session has one.
//
// The caller must not hold the session's lock.
func (s *Session) modelSwitchHook(name string) {
	s.mu.Lock()
	hooks := s.modelSwitchHooks
	s.mu.Unlock()
	if hooks == nil {
		return
	}
	if name == "before-record-write" && hooks.BeforeModelsChangedWrite != nil {
		hooks.BeforeModelsChangedWrite()
	}
}

// modelSwitchCommit carries the registered record write and the post-lock
// event payload for a committed chat model switch.
type modelSwitchCommit struct {
	outcome  ModelSwitch
	omitted  []OmittedBlock
	replaced ChatTransport
	gate     *writeGate
}

// writeModelsChangedRecord persists the session.models_changed record for a
// committed chat model switch through the write registered with the switch.
// The caller does not hold s.mu.
func (s *Session) writeModelsChangedRecord(mc modelSwitchCommit) error {
	rec := &ModelsChangedRecord{
		RecordMeta: NewRecordMeta("session.models_changed"),
		From:       mc.outcome.From,
		To:         mc.outcome.To,
		Warnings:   mc.outcome.Warnings,
		Omitted:    mc.omitted,
	}
	return s.writeClaimed(context.Background(), rec, mc.gate)
}

// emitModelsChanged emits EventModelsChanged for a switch whose record was
// written.
func (s *Session) emitModelsChanged(mc modelSwitchCommit) {
	s.events.emit(EventModelsChanged, map[string]any{
		"from":     mc.outcome.From,
		"to":       mc.outcome.To,
		"warnings": mc.outcome.Warnings,
	})
}

// SetDecider switches the session to another decision model.
//
// The decider is optional: a session without one has no decision model,
// and a nil decider takes the one it has away.
//
// The model must serve the operation the decider's role needs: the
// systemone one or the decisions one. A model that serves neither
// cannot answer a question, and assigning it to the role is refused.
//
// The switch happens between the runs, like the chat model's.
func (s *Session) SetDecider(info ModelInfo, decider decide.Decider) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setDeciderLocked(info, decider)
}

// setDeciderLocked validates and installs a decision model while the caller
// holds s.mu.
func (s *Session) setDeciderLocked(info ModelInfo, decider decide.Decider) error {
	if decider != nil {
		if err := checkDeciderModel(info); err != nil {
			return err
		}
	}
	// A change is admitted when a prompt would be: between runs.
	if err := s.admissionErrLocked(); err != nil {
		return err
	}
	s.deciderModel = info
	s.decider = s.wrapDecider(decider)
	return nil
}

// contextExhaustedLocked reports that the next request could not be
// made: the window leaves fewer than MinOutputTokens of room, or the prompt
// is over the endpoint's input cap.
//
// The gate settles the run as context_exhausted in both cases unless a
// compactor restores room first, so a switch warns when the budget blocks
// and qualifies the settle when a compactor is configured.
//
// The caller holds the session's lock.
func (s *Session) contextExhaustedLocked(info ModelInfo, limit int) (bool, string) {
	// The budget the next request reads is the one the model with its final
	// window gives. A switch that brings the window with it is judged on that
	// budget.
	info.ContextLimit = limit
	budget := budgetFor(info, s.est.estimate(s.modelMessagesLocked()))
	if blocked, _, reason := budget.RequestBlocked(); blocked {
		return true, reason
	}
	return false, ""
}

// foreignBlocks reports the provider blocks in the history that belong
// to another API.
//
// A required block is a failure: the request cannot be made without it,
// and the session is incompatible with the new model. A block that is
// not required is left out of the requests, and the caller records the
// omission.
func foreignBlocks(history []Message, api API) ([]OmittedBlock, error) {
	if api == "" {
		return nil, nil
	}
	counts := map[string]int{}
	var order []string
	for _, msg := range history {
		for _, block := range msg.Content {
			p := block.Provider
			if p == nil || p.API == api {
				continue
			}
			if p.Required {
				return nil, &ProviderError{
					Kind: ProviderKindSessionIncompatible,
					Message: fmt.Sprintf("the history holds a required %q block (%s) that the %q API cannot carry",
						p.Type, p.API, api),
				}
			}
			key := string(p.API) + "\x00" + p.Type
			if counts[key] == 0 {
				order = append(order, key)
			}
			counts[key]++
		}
	}
	out := make([]OmittedBlock, 0, len(order))
	for _, key := range order {
		api, typ, _ := strings.Cut(key, "\x00")
		out = append(out, OmittedBlock{API: API(api), Type: typ, Count: counts[key]})
	}
	return out, nil
}

// stripForeignBlocks drops the provider blocks that belong to another
// API.
//
// A block the current model cannot read is left out of the request: the
// history keeps it, and the switch that brought the new model recorded
// the omission. A block that rides beside a visible one loses only the
// payload, and the visible text stays — except when targeting Chat
// Completions, where a foreign thinking block goes away whole. That wire
// replays thinking only beside a Chat Completions companion, as
// reasoning_content or reasoning, so a stripped block is never sent.
func stripForeignBlocks(messages []Message, api API) []Message {
	if api == "" {
		return messages
	}
	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		changed := false
		blocks := make([]ContentBlock, 0, len(msg.Content))
		for _, block := range msg.Content {
			p := block.Provider
			if p == nil || p.API == api {
				blocks = append(blocks, block)
				continue
			}
			changed = true
			if block.Kind == ContentProvider {
				// The block is nothing but the payload, so it goes
				// away whole.
				continue
			}
			if api == APIChatCompletions && block.Kind == ContentThinking {
				// Chat Completions replays thinking only beside its own
				// companion, so a stripped block would never be sent.
				// The whole block goes.
				continue
			}
			// The visible block stays; only its companion goes.
			block.Provider = nil
			blocks = append(blocks, block)
		}
		if !changed {
			out = append(out, msg)
			continue
		}
		msg.Content = blocks
		out = append(out, msg)
	}
	return out
}

// modelIdentifier returns what the endpoint calls the model.
func modelIdentifier(m ModelInfo) string {
	if m.ModelID != "" {
		return m.ModelID
	}
	return m.Name
}
