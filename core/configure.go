package core

import (
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
)

// Configuration describes a batch of session configuration changes that
// Session.Configure applies in order and publishes as one live-state revision.
type Configuration struct {
	// PromptEdits are system-prompt edits applied in order when non-empty.
	PromptEdits []func(*prompt.Builder)
	// Chat switches the session's chat model when non-nil.
	Chat *ModelConfiguration
	// Decider switches the session's decision model when non-nil.
	Decider *DeciderConfiguration
	// Reasoning sets the session's reasoning level when non-nil.
	Reasoning *string
}

// ModelConfiguration is the chat model and optional transport for a switch.
type ModelConfiguration struct {
	// Info is the chat model to install.
	Info ModelInfo
	// Transport replaces the session's chat transport when non-nil.
	Transport ChatTransport
}

// DeciderConfiguration is the decision model and decider to install.
// A nil Decider clears the session's decision model.
type DeciderConfiguration struct {
	// Info is the decision model's metadata.
	Info ModelInfo
	// Decider is the decision model implementation, or nil to clear it.
	Decider decide.Decider
}

// ConfigureResult reports what a Session.Configure call produced.
type ConfigureResult struct {
	// ModelSwitch is populated when the chat model switched.
	ModelSwitch *ModelSwitch
	// Reasoning is the reasoning level the session runs at after the call.
	Reasoning string
}

// Configure applies prompt edits, a chat model switch, a decision model switch,
// and a reasoning level change, publishing one live-state revision for
// everything that applied (or none if nothing changed).
//
// Steps run in legacy prefix order (prompt edits, chat model, decider,
// reasoning). A chat switch registers its models_changed write under s.mu
// with the switch. Configure then releases s.mu to submit that write before
// taking s.mu again. If the write fails, Configure publishes the applied
// prefix as its one revision: prompt edits and chat switch. It returns the
// write error without applying decider or reasoning. If it succeeds,
// Configure applies decider and reasoning and publishes everything in that
// single revision. EventModelsChanged is emitted after that revision, so a
// client that reads live state on the event sees the new model. While the
// record write runs, live state still shows the previous model. A failing
// step stops the remaining steps while keeping every earlier step applied.
// Competing Configure and SetModel calls are serialized. Unrelated operations
// such as Prompt or Close publish their own revisions while the record write
// runs outside s.mu.
func (s *Session) Configure(cfg Configuration) (ConfigureResult, error) {
	s.configureMu <- struct{}{}
	defer func() { <-s.configureMu }()

	s.mu.Lock()
	var (
		result       ConfigureResult
		modelChanged *modelSwitchCommit
		stepErr      error
	)
	if len(cfg.PromptEdits) > 0 {
		if err := s.setPromptLocked(cfg.PromptEdits...); err != nil {
			stepErr = err
		}
	}
	if stepErr == nil && cfg.Chat != nil {
		mc, err := s.setModelLocked(cfg.Chat.Info, cfg.Chat.Transport)
		if err != nil {
			stepErr = err
		} else {
			modelChanged = &mc
			outcome := mc.outcome
			result.ModelSwitch = &outcome
		}
	}
	if modelChanged != nil {
		// Release s.mu for the store write so unrelated operations do not wait
		// on I/O, and wait for the write result before applying decider or
		// reasoning so a write failure matches the legacy setter chain.
		s.mu.Unlock()
		s.modelSwitchHook("before-record-write")
		writeErr := s.writeModelsChangedRecord(*modelChanged)

		s.mu.Lock()
		if writeErr != nil {
			result.Reasoning = s.opts.ReasoningEffort
			tx := s.liveTxLocked()
			s.stageModelLocked(tx)
			tx.commitLocked()
			s.mu.Unlock()
			if closer, ok := modelChanged.replaced.(SessionTransportCloser); ok {
				_ = closer.CloseSession(s.opts.SessionID)
			}
			return result, writeErr
		}
	}
	if stepErr == nil && cfg.Decider != nil {
		if err := s.setDeciderLocked(cfg.Decider.Info, cfg.Decider.Decider); err != nil {
			stepErr = err
		}
	}
	if stepErr == nil && cfg.Reasoning != nil {
		if err := s.setReasoningLocked(*cfg.Reasoning); err != nil {
			stepErr = err
		}
	}
	result.Reasoning = s.opts.ReasoningEffort
	// The revision is staged in the last lock hold, so it is committed before
	// that hold ends and carries everything the call applied.
	tx := s.liveTxLocked()
	s.stageModelLocked(tx)
	tx.commitLocked()
	s.mu.Unlock()

	if modelChanged != nil {
		if closer, ok := modelChanged.replaced.(SessionTransportCloser); ok {
			_ = closer.CloseSession(s.opts.SessionID)
		}
		s.emitModelsChanged(*modelChanged)
	}
	if stepErr != nil {
		return result, stepErr
	}
	return result, nil
}
