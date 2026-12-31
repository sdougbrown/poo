package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The restore: a session rebuilt from the records of an earlier one.
//
// The records hold everything a session needs: the messages the model
// saw, the messages the hooks appended, the steering, the compactions
// and each run's rendered prompt. A restore reads them back, and it
// never asks the model or a hook anything: the records already hold
// what the hooks said and what the prompt was.

// The wire's codes for a session that does not fit this binary.
const (
	// CodeUnknownProfile names a profile this build does not offer.
	CodeUnknownProfile = "unknown_profile"
	// CodeUnknownModel names a model the current settings do not
	// offer.
	CodeUnknownModel = "unknown_model"
	// CodeSessionIncompatible names a session whose tools do not fit
	// this build.
	CodeSessionIncompatible = "session_incompatible"
	// CodeUnsupportedMode names a persistence mode this build does not
	// support.
	CodeUnsupportedMode = "unsupported_mode"
	// CodeUnansweredCall names a session whose history holds a tool call
	// the model would see without an answer.
	CodeUnansweredCall = "unanswered_call"
)

// The errors a restore returns.
var (
	// ErrUnknownProfile means the session was made with a profile this
	// build does not offer.
	ErrUnknownProfile = errors.New("poo: the session's profile is unknown")
	// ErrUnknownModel means the session was made with a model the
	// current settings do not offer.
	ErrUnknownModel = errors.New("poo: the session's model is unknown")
	// ErrSessionIncompatible means the session's tools do not fit this
	// build.
	ErrSessionIncompatible = errors.New("poo: the session does not fit this build")
	// ErrNoSessionHeader means the records hold no session header, so
	// there is no session to restore.
	ErrNoSessionHeader = errors.New("poo: the records hold no session header")
	// ErrCodecVersion means the records are in another format version.
	ErrCodecVersion = errors.New("poo: the records are in another format version")
	// ErrUnsupportedMode means the session's persistence mode is not
	// supported by this build.
	ErrUnsupportedMode = errors.New("poo: the session's persistence mode is not supported")
	// ErrUnansweredCall means the records hold a tool call the model saw
	// with no result, so the next request would be one the provider
	// rejects.
	ErrUnansweredCall = errors.New("poo: the session holds a tool call with no result")
)

// IncompatibleError is the error a failed compatibility check returns.
//
// The code is the wire's code, so a client can tell an unknown profile
// from an unknown model from a session that does not fit, and the
// differences say what does not fit.
type IncompatibleError struct {
	// Code is the wire's code.
	Code string `json:"code"`
	// Message says what is wrong.
	Message string `json:"message"`
	// Differences are the differences the check found.
	Differences []string `json:"differences,omitempty"`
}

// Error returns the message and the differences.
func (e *IncompatibleError) Error() string {
	if len(e.Differences) == 0 {
		return e.Message
	}
	return e.Message + ": " + strings.Join(e.Differences, "; ")
}

// Is reports whether the error is the sentinel of its code.
//
// A caller that wants to tell the codes apart uses errors.Is with the
// sentinels, and a client that wants the code reads the field.
func (e *IncompatibleError) Is(target error) bool {
	switch target {
	case ErrUnknownProfile:
		return e.Code == CodeUnknownProfile
	case ErrUnknownModel:
		return e.Code == CodeUnknownModel
	case ErrSessionIncompatible:
		return e.Code == CodeSessionIncompatible
	}
	return false
}

// CodecError is the error a record format this build cannot read
// returns.
type CodecError struct {
	// Format is the version the records are in.
	Format string `json:"format"`
	// Expected is the version this build reads.
	Expected string `json:"expected"`
}

// Error returns the message.
func (e *CodecError) Error() string {
	return fmt.Sprintf("poo: the records are in the format %q, and this build reads %q", e.Format, e.Expected)
}

// Is reports that the error is a codec mismatch.
func (e *CodecError) Is(target error) bool { return target == ErrCodecVersion }

// UnsupportedModeError is the error a session in a mode this build does
// not support returns.
type UnsupportedModeError struct {
	// Mode is the unsupported mode.
	Mode string `json:"mode"`
}

// Error returns the message.
func (e *UnsupportedModeError) Error() string {
	return fmt.Sprintf("poo: the session's persistence mode %q is not supported", e.Mode)
}

// Is reports that the error is the unsupported-mode sentinel.
func (e *UnsupportedModeError) Is(target error) bool { return target == ErrUnsupportedMode }

// UnansweredCallError is the error a session with a tool call the model
// would see unanswered returns.
type UnansweredCallError struct {
	// CallID is the provider's id of the unanswered call.
	CallID string `json:"call_id"`
}

// Error returns the message.
func (e *UnansweredCallError) Error() string {
	return fmt.Sprintf("poo: the session holds the tool call %q with no result", e.CallID)
}

// Is reports that the error is the unanswered-call sentinel.
func (e *UnansweredCallError) Is(target error) bool { return target == ErrUnansweredCall }

// Restored is what a restore produced.
type Restored struct {
	// Metadata describes the recorded session. After a model switch,
	// Restore resolves the chat role from the current catalog.
	Metadata SessionMetadata `json:"metadata"`
	// Warnings are the differences the check found and allowed: a
	// changed settings hash or a changed build, and a switched model
	// whose window the session could not keep from the model's own
	// declaration.
	Warnings []string `json:"warnings,omitempty"`
	// Runs are the runs the records hold, in order.
	Runs []string `json:"runs,omitempty"`
	// Interrupted are the runs that were interrupted.
	Interrupted []string `json:"interrupted,omitempty"`
	// Jobs are the results that were queued again: a job's result, or
	// a feed's input.
	Jobs []JobResult `json:"jobs,omitempty"`
	// Messages is how many messages the restored history holds.
	Messages int `json:"messages"`
	// Turns is how many turns the restored history holds.
	Turns int `json:"turns"`
	// Compactions is how many recorded compactions were applied.
	Compactions int `json:"compactions"`
	// PendingRun is the run a durable session has left to continue, and
	// nil when there is none. The run is not carried out by the restore:
	// ResumeRun does that.
	PendingRun *PendingRunInfo `json:"pending_run,omitempty"`
}

// Restore rebuilds a session from the records of an earlier one.
//
// The history comes from the records: the messages, the hook-appended
// messages, the steering, the compactions and each run's recorded
// system prompt. No hook runs. Restore keeps the last recorded prompt
// unless the session resumes with a different model. In that case,
// it renders the sections for the selected model.
//
// The job results that were never delivered, and a feed's accepted
// inputs, are queued again, so they follow the session's idle policy
// like any other result.
//
// A continuation the restore was given is stored on the session, not
// carried out: the session holds the run, idle, until ResumeRun resumes
// it, and the calls the plan replays are the only unanswered calls a
// restore accepts. With WithAutoResume the restore resumes it itself.
//
// The session's feeds start once those results are queued, so a feed's
// first input joins them instead of racing the hold. If the store's lease is
// lost before activation begins, Restore rolls back construction and returns
// ErrLeaseLost wrapped in ErrSessionInit.
//
// The session takes new runs when the restore returns.
func Restore(opts Options, records []Record, fns ...Option) (*Session, Restored, error) {
	created := sessionHeader(records)
	if created == nil {
		return nil, Restored{}, ErrNoSessionHeader
	}
	if created.Format != "" && created.Format != FormatVersion {
		return nil, Restored{}, &CodecError{Format: created.Format, Expected: FormatVersion}
	}
	restored := Restored{Metadata: created.Metadata()}

	// The recorded text already includes its sections. Applying the
	// current sections on top would duplicate them.
	recorded, modelChanged := recordedPrompt(records)
	base, sections := opts.SystemPrompt, opts.Prompt
	useRecorded := recorded != nil && (!modelChanged || opts.Models == nil)
	if useRecorded {
		opts.SystemPrompt = recorded.Text
		opts.Prompt = nil
	}
	// The options are applied before the session is built, so a
	// restored session carries the same hooks and observers a new one
	// does. The session-start hooks are still dropped below: the
	// records hold the messages they appended.
	opts.Prompt = slices.Clone(opts.Prompt)
	opts.withPrompt = slices.Clone(opts.withPrompt)
	for _, fn := range fns {
		if fn == nil {
			continue
		}
		fn(&opts)
		// An option can add or remove the catalog. Select the matching
		// prompt before the next option edits it.
		if modelChanged && (opts.Models == nil) != useRecorded {
			useRecorded = opts.Models == nil
			if useRecorded {
				if opts.SystemPrompt == base {
					opts.SystemPrompt = recorded.Text
				}
				opts.Prompt = nil
			} else if opts.SystemPrompt == recorded.Text {
				opts.SystemPrompt = base
				opts.Prompt = slices.Concat(sections, opts.Prompt)
			}
		}
	}
	if useRecorded {
		opts.loadPrompt = nil
	}
	if opts.SessionID == "" {
		opts.SessionID = restored.Metadata.SessionID
	}
	if opts.WorkingDir == "" {
		opts.WorkingDir = restored.Metadata.WorkingDir
	}
	// The profile is the recorded one: the effective profile comes from
	// the metadata, not from the current default.
	if restored.Metadata.Profile != "" {
		opts.Profile = restored.Metadata.Profile
	}
	// The run's shape is the recorded one: the tools mode and the
	// reasoning effort are part of what the session sent, so the
	// restored session sends them again. The mode is the recorded one
	// too: the session publishes the mode it was opened in, not the mode
	// this process would open today.
	opts.ToolsMode = string(created.ToolsMode)
	opts.ReasoningEffort = created.ReasoningEffort
	opts.openingMode = restored.Metadata.Mode
	// The chat role is the recorded one: the effective role comes from
	// the metadata, not from the current defaults.
	// Switches record catalog names, not snapshots. Only the last target
	// needs to be available, and a return to the opening model keeps its
	// recorded settings.
	role := restored.Metadata.Roles.Chat
	window := created.ContextLimit
	if role != nil && role.ContextLimit > 0 {
		window = role.ContextLimit
	}
	var target string
	var switchWarnings []string
	for _, rec := range records {
		if change, ok := rec.(*ModelsChangedRecord); ok && change.To != "" {
			target = change.To
			if model, ok := opts.Models[target]; ok {
				// A replacement under the opening name cannot supply the
				// recorded model's window or reasoning levels.
				if role != nil && target == modelLabel(*role) && role.ModelID != model.ModelID {
					continue
				}
				if model.ContextLimit > 0 {
					window = model.ContextLimit
				}
				opts.ReasoningEffort = resetReasoningLevel(opts.ReasoningEffort, model)
			}
		}
	}
	switched := target != "" && opts.Models != nil && (role == nil || target != modelLabel(*role))
	if switched {
		model, ok := opts.Models[target]
		if !ok {
			return nil, Restored{}, unknownModel(target)
		}
		if !model.HasOp(OpChat) {
			return nil, Restored{}, &IncompatibleError{Code: CodeSessionIncompatible, Message: fmt.Sprintf("poo: the model %q does not serve chat", target)}
		}
		model.ContextLimit, switchWarnings = switchWindow(target, model.ContextLimit, window)
		if opts.RestoreTransport == nil {
			return nil, Restored{}, &IncompatibleError{
				Code:    CodeSessionIncompatible,
				Message: fmt.Sprintf("poo: restoring the switch to %q requires RestoreTransport", target),
			}
		}
		transport, err := opts.RestoreTransport(model)
		if err != nil {
			return nil, Restored{}, err
		}
		opts.Transport = transport
		restored.Metadata.Roles.Chat = &model
		opts.Model = model
		opts.PromptVariant = model.PromptVariant
	} else if role != nil {
		model := *role
		// A limit the recorded role leaves unknown comes from the current
		// settings' entry of the same name, when that entry still names
		// the recorded model_id, and then from the header. An entry that
		// now names another model supplies nothing.
		current := opts.Models[modelLabel(model)]
		if current.ModelID != model.ModelID {
			current = ModelInfo{}
		}
		if model.ContextLimit <= 0 {
			model.ContextLimit = current.ContextLimit
		}
		if model.ContextLimit <= 0 {
			model.ContextLimit = created.ContextLimit
		}
		if model.MaxOutput <= 0 {
			model.MaxOutput = current.MaxOutput
		}
		if model.MaxOutput <= 0 && created.Model.ModelID == model.ModelID {
			model.MaxOutput = created.Model.MaxOutput
		}
		// The input cap is the one the settings give the model the record
		// names, and only for the model id the record itself names: a
		// record that predates the cap gets it back, and a role the
		// settings now point at another model keeps the limits it ran
		// with.
		if model.InputLimit <= 0 {
			if entry, ok := opts.Models[modelLabel(model)]; ok && entry.ModelID == model.ModelID {
				model.InputLimit = entry.InputLimit
			}
		}
		opts.Model = model
	}
	// The output cap the session learned from an endpoint belongs to the
	// model once more: a model that declares no max_output sends the
	// learned cap instead of taking the same rejection. A declared limit
	// is the user's word and stays.
	if opts.Model.MaxOutput == 0 {
		if limit := learnedOutputLimit(records, opts.Model.ModelID); limit > 0 {
			opts.Model.MaxOutput = limit
		}
	}
	// The request's shape is the recorded one too: the role's model may
	// carry it, and the header's own fields fill it when it does not.
	if !switched && created.ToolsMode != "" {
		opts.Model.Tools.Mode = created.ToolsMode
	}
	// A live switch keeps the target model's own reasoning control.
	if !switched && ForcesEffortControl(opts.ReasoningEffort) {
		opts.Model.Reasoning = opts.Model.ForcedEffortControl()
	}
	// The session-start hooks do not run: the records hold the messages
	// they appended, and running them again would say it twice.
	opts.SessionStart = nil

	// Construction discovers resources and rebuilds state without
	// publishing live state or starting any producer or driver.
	s, err := constructSession(opts)
	if err != nil {
		return nil, Restored{}, err
	}
	// The check needs the session's own tools: the core registers its
	// job tools when the session is built.
	warnings, err := s.checkCompatibility(restored.Metadata)
	if err != nil {
		s.rollbackConstruction()
		return nil, Restored{}, err
	}
	restored.Warnings = warnings
	restored.Warnings = append(restored.Warnings, switchWarnings...)
	lastCompaction, err := s.rebuild(records, &restored)
	if err != nil {
		s.rollbackConstruction()
		return nil, Restored{}, err
	}
	if switched {
		if _, err := foreignBlocks(s.history, s.opts.Model.API); err != nil {
			s.rollbackConstruction()
			return nil, Restored{}, &IncompatibleError{Code: CodeSessionIncompatible, Message: err.Error()}
		}
	}
	// The continuation is the session's to carry out, not the restore's:
	// the run it resumes starts when the caller asks for it.
	if plan := opts.continuation; plan != nil {
		s.setPendingRun(plan)
		restored.PendingRun = s.PendingRun()
	}
	if callID := s.unansweredCall(); callID != "" {
		s.rollbackConstruction()
		return nil, Restored{}, &UnansweredCallError{CallID: callID}
	}
	if err := s.finishConstruction(baselineInfo{
		interrupted:    restored.Interrupted,
		lastCompaction: lastCompaction,
	}); err != nil {
		s.rollbackConstruction()
		return nil, Restored{}, err
	}

	// Activation begins only after the baseline is published as revision 1.
	s.watchLease()
	// The results that were never delivered are queued again, one at a
	// time in completion order, so the idle policy acts on each as today.
	for _, job := range pendingJobResults(records) {
		s.queueJobResult(job)
		restored.Jobs = append(restored.Jobs, publicJobResult(job))
	}
	s.startFeeds()
	if opts.autoResume && restored.PendingRun != nil {
		// A caller that wants the run carried on without asking for it
		// gets the run's id; a resume that settles at once (a store
		// failure, say) is not the restore's to report as a failure.
		_, _ = s.ResumeRun(context.Background())
	}
	return s, restored, nil
}

// sessionHeader returns the session's header record, or nil when the
// records hold none.
func sessionHeader(records []Record) *SessionCreatedRecord {
	for _, rec := range records {
		if created, ok := rec.(*SessionCreatedRecord); ok {
			return created
		}
	}
	return nil
}

// recordedPrompt returns the last system prompt and whether the model changed afterward.
//
// Only switches since the last prompt matter. A round trip restores
// the same model, so its recorded prompt still applies.
func recordedPrompt(records []Record) (*SystemPromptRecord, bool) {
	var from, to string
	for _, rec := range slices.Backward(records) {
		switch r := rec.(type) {
		case *SystemPromptRecord:
			return r, from != to
		case *ModelsChangedRecord:
			if r.To != "" {
				from = r.From
				if to == "" {
					to = r.To
				}
			}
		}
	}
	return nil, false
}

func unknownModel(name string) error {
	return &IncompatibleError{
		Code:    CodeUnknownModel,
		Message: fmt.Sprintf("poo: the session's model %q is not in this build's settings", name),
	}
}

// learnedOutputLimit returns the last output cap the records hold for a
// model, or 0 when they hold none.
//
// The cap is the endpoint's answer to a rejection of a request the model
// sent, so it belongs to the model that was rejected, not to the session.
func learnedOutputLimit(records []Record, modelID string) int {
	if modelID == "" {
		return 0
	}
	limit := 0
	for _, rec := range records {
		learned, ok := rec.(*OutputLimitLearnedRecord)
		if !ok || learned.ModelID != modelID || learned.Limit <= 0 {
			continue
		}
		limit = learned.Limit
	}
	return limit
}

// checkCompatibility checks the session's metadata against this build
// and the current settings.
//
// The profile must exist, every role must name a model the settings
// offer, and every recorded tool must still be compatible, either
// directly or through an explicit migration. A different settings hash
// or build, or a missing feed declared by the profile, is a warning.
func (s *Session) checkCompatibility(meta SessionMetadata) ([]string, error) {
	opts := s.opts
	if meta.Profile != "" && !hasProfile(opts.Profiles, meta.Profile) {
		return nil, &IncompatibleError{
			Code: CodeUnknownProfile,
			Message: fmt.Sprintf("poo: the session was made with the profile %q, and this build does not offer it",
				meta.Profile),
		}
	}
	if opts.Models != nil {
		for _, role := range meta.Roles.Models() {
			name := modelLabel(*role)
			if _, ok := opts.Models[name]; !ok {
				return nil, unknownModel(name)
			}
		}
	}
	if diffs := toolDifferences(meta.Tools, opts.Tools, s.toolMigrations); len(diffs) > 0 {
		return nil, &IncompatibleError{
			Code:        CodeSessionIncompatible,
			Message:     "poo: the session does not fit this build",
			Differences: diffs,
		}
	}
	var warnings []string
	if missing := missingFeedWarnings(opts, meta.Profile); len(missing) > 0 {
		warnings = append(warnings, missing...)
	}
	if meta.SettingsHash != "" && opts.SettingsHash != "" && meta.SettingsHash != opts.SettingsHash {
		warnings = append(warnings, "the settings changed since the session was created")
	}
	if meta.Build.Name != "" && opts.Build.Name != "" && meta.Build != opts.Build {
		warnings = append(warnings, fmt.Sprintf("the session was made by %s %s, and this build is %s %s",
			meta.Build.Name, meta.Build.Version, opts.Build.Name, opts.Build.Version))
	}
	return warnings, nil
}

// missingFeedWarnings returns the warnings for a declared feed this
// build's feeds do not run. The declarations belong to the profile
// this build offers under the recorded name; the records hold only
// the name.
//
// A restored session runs without them: the operator's feeds.paths
// still control which feeds load, so the loss is a warning, not a
// failure.
func missingFeedWarnings(opts Options, name string) []string {
	if name == "" {
		return nil
	}
	for _, p := range opts.Profiles {
		if p.Name != name {
			continue
		}
		var missing []string
		for _, feed := range p.Feeds {
			if !hasFeed(opts.Feeds, feed) {
				missing = append(missing, MissingFeedWarning(name, feed))
			}
		}
		return missing
	}
	return nil
}

// hasFeed reports whether the feeds hold one by the name. The options
// hold the resolved feed specs, not the feed package's set, so the
// membership check answers over them.
func hasFeed(feeds []FeedSpec, name string) bool {
	for _, spec := range feeds {
		if spec.Name == name && spec.targetsModel() {
			return true
		}
	}
	return false
}

// hasProfile reports whether the profiles hold a name.
func hasProfile(profiles []Profile, name string) bool {
	for _, p := range profiles {
		if p.Name == name {
			return true
		}
	}
	return false
}

// toolDifferences returns the differences between the recorded tools and
// the tools this build links.
//
// A tool that is gone, that changed its class or that changed its
// background mode is a difference: the session was made under a tool
// set this build does not have.
//
// The core's feeds tool exists to serve model feeds, so
// its absence means the feed set changed, which missingFeedWarnings
// reports. Failing the restore here would make that warning unreachable.
func toolDifferences(recorded []ToolInfo, current map[string]Tool, migrations map[string]ToolMigration) []string {
	var diffs []string
	for _, info := range recorded {
		name := info.Name
		m, migrate := migrations[name]
		if migrate {
			name = m.To
		} else if name == ScriptsToolName || name == WorkspacesToolName ||
			((name == FeedsToolName || name == "subscribe_feed") && current[FeedsToolName] == nil) ||
			((name == JobsToolName || name == "cancel_job") && current[JobsToolName] == nil) {
			continue
		}
		tool, ok := current[name]
		if !ok || tool == nil {
			diffs = append(diffs, fmt.Sprintf("the tool %q is no longer linked", name))
			continue
		}
		spec := tool.Spec()
		if spec.Class != info.Class && !(migrate && m.FromClass == info.Class && m.ToClass == spec.Class) {
			diffs = append(diffs, fmt.Sprintf("the tool %q changed from %q to %q", info.Name, info.Class, spec.Class))
		}
		// A record written before the header carried a background mode
		// says nothing about it, so it is not a difference.
		if info.Background != "" && spec.Background != info.Background {
			diffs = append(diffs, fmt.Sprintf("the tool %q changed its background mode from %q to %q",
				info.Name, info.Background, spec.Background))
		}
		// A record written before the tool declared itself idempotent says
		// nothing about it, so gaining the flag is not a difference.
		if info.Idempotent && !spec.Idempotent {
			diffs = append(diffs, fmt.Sprintf("the tool %q is no longer idempotent", info.Name))
		}
	}
	return diffs
}

// PendingJobResults returns the results the records hold that were
// never delivered: a job's end, or a feed's accepted input.
//
// A result that was delivered is in the model's history already. A
// result that was not is queued again, in completion order, so it
// follows the session's idle policy.
func PendingJobResults(records []Record) []JobResult {
	out := make([]JobResult, 0, len(records))
	for _, job := range pendingJobResults(records) {
		out = append(out, publicJobResult(job))
	}
	return out
}

// pendingJobResults returns the results that were never delivered, in
// completion order.
//
// A result is either a job's end or a feed's accepted input: a feed's
// input has no terminal record of its own, because the input.queued
// record is its acceptance and the delivered or dropped record is its
// fate. A job's ended result is delivered by its delivered record or
// message and dropped by an input.dropped record. Only the records after
// the latest session.reopened are read: an explicit reopen abandons the
// work of the generation before it, so its undelivered results are
// history like the rest of that generation.
func pendingJobResults(records []Record) []jobResult {
	records = afterLatestReopen(records)
	delivered := map[string]bool{}
	dropped := map[string]bool{}
	fated := map[string]bool{}
	for _, rec := range records {
		switch r := rec.(type) {
		case *MessageRecord:
			if r.InputID != "" {
				delivered[r.InputID] = true
				fated[r.InputID] = true
			}
		case *InputDeliveredRecord:
			delivered[r.InputID] = true
			fated[r.InputID] = true
		case *InputDroppedRecord:
			dropped[r.InputID] = true
			fated[r.InputID] = true
		}
	}
	var out []jobResult
	for _, rec := range records {
		switch r := rec.(type) {
		case *JobEndedRecord:
			if r.Cause == CauseDetached || delivered[r.InputID] || dropped[r.InputID] {
				continue
			}
			out = append(out, jobResult{
				id:          r.InputID,
				job:         r.JobID,
				handle:      r.Handle,
				tool:        r.Tool,
				runID:       r.RunID,
				outcome:     r.Outcome,
				text:        r.Text,
				attachments: r.Attachments,
				scriptDeps:  cloneScriptRefs(r.ScriptDeps),
				fatal:       r.Fatal,
			})
		case *InputQueuedRecord:
			if r.Mode != InputModeFeed || fated[r.InputID] {
				continue
			}
			out = append(out, jobResult{
				id:          r.InputID,
				job:         string(r.Origin),
				tool:        FeedToolName,
				outcome:     OutcomeOK,
				text:        r.Text,
				data:        cloneRaw(r.Data),
				attachments: r.Attachments,
				origin:      r.Origin,
				onIdle:      r.OnIdle,
			})
		}
	}
	return out
}

// afterLatestReopen returns the records of the current recovery generation:
// the slice after the latest session.reopened record, or all records when
// the log never reopened.
func afterLatestReopen(records []Record) []Record {
	for i := len(records) - 1; i >= 0; i-- {
		if _, ok := records[i].(*SessionReopenedRecord); ok {
			return records[i+1:]
		}
	}
	return records
}

// publicJobResult turns an internal result into the public one.
func publicJobResult(job jobResult) JobResult {
	return JobResult{
		JobID:       job.job,
		Handle:      job.handle,
		Tool:        job.tool,
		Text:        job.text,
		Attachments: job.attachments,
		Outcome:     jobOutcomeToCallOutcome(job.outcome),
		Fatal:       job.fatal,
		InputID:     job.id,
		Origin:      job.origin,
	}
}

// turnKey names one turn of one run.
type turnKey struct {
	// run is the run's identifier.
	run string
	// turn is the turn's number in its run.
	turn int
}

// rebuild rebuilds the session's state from the records and returns the last
// installed compaction record, or nil when none was installed.
//
// The history comes from the records in order, and the compactions are
// applied as they were recorded: the strategy that made one never runs
// again.
func (s *Session) rebuild(records []Record, out *Restored) (*CompactionRecord, error) {
	s.seedCounters(records)
	runs, runTurns := scanRuns(records, out)
	// The session's turn numbers are the ones the records were written
	// with: the runs in order, and each run's turns in order.
	offset := 0
	sessionTurn := map[turnKey]int{}
	for _, id := range runs {
		for t := 1; t <= runTurns[id]; t++ {
			sessionTurn[turnKey{run: id, turn: t}] = offset + t
		}
		offset += runTurns[id]
	}
	s.mu.Lock()
	s.turnSeq = offset
	s.turns = make([]TurnSummary, 0, offset)
	s.spans = make([]turnSpan, 0, offset)
	// The numbering is kept: a resumed run reads the number of the turn it
	// stopped in, and continues the session's counter from there.
	s.sessionTurns = sessionTurn
	for _, id := range runs {
		for t := 1; t <= runTurns[id]; t++ {
			// The map is the numbering the records were written with, so
			// the summaries read it rather than recomputing it.
			turn := sessionTurn[turnKey{run: id, turn: t}]
			s.turns = append(s.turns, TurnSummary{Index: t, TurnIndex: turn})
			s.spans = append(s.spans, turnSpan{turn: turn, run: t})
		}
	}
	s.mu.Unlock()
	out.Turns = offset

	// The turn that is being filled: the session's number and the run's
	// number, and the messages the turn holds.
	placed := 0
	// nestedCalls are the handles of the nested calls the records hold.
	// A nested call's result is not one of the model's, so it is kept
	// out of the results the view answers with, the way the live
	// session keeps it out.
	nestedCalls := map[string]bool{}
	var lastCompaction *CompactionRecord
	for _, rec := range records {
		switch r := rec.(type) {
		case *MessageRecord:
			msg := Message{
				Role:         r.Role,
				Content:      r.Content,
				Data:         cloneRaw(r.Data),
				ID:           r.MessageID,
				Origin:       r.Origin,
				DeliveryNote: r.DeliveryNote,
				Partial:      r.Partial,
				Cause:        r.Cause,
			}
			s.appendMessages(msg)
			s.recordMessage(msg)
			if r.Turn > 0 {
				placed = s.placeTurn(placed, sessionTurn, r.RunID, r.Turn)
			}
			s.rememberMessageResult(r)
		case *PermissionAskedRecord:
			if plan := s.opts.continuation; plan != nil && r.RunID == plan.RunID {
				s.reserveAskID(r.AskID)
			}
		case *ToolCallRecord:
			if s.rememberCall(r, sessionTurn) {
				nestedCalls[r.Handle] = true
			}
		case *ToolResultRecord:
			if nestedCalls[r.Handle] {
				continue
			}
			s.rememberRecordedResult(r, sessionTurn)
		case *CompactionRecord:
			if err := s.applyRecordedCompaction(r.Compaction); err != nil {
				return nil, fmt.Errorf("poo: restoring the compaction of the run %s: %w", r.RunID, err)
			}
			if r.Compaction.End == nil {
				lastCompaction = r
			}
			out.Compactions++
			// The session's own count reads the records it restored:
			// a resumed session continues the pacing it had, instead
			// of another escalate_after rounds before the fallback.
			s.compactions++
		case *RunSettledRecord:
			if r.Reason == ReasonInterrupted {
				out.Interrupted = append(out.Interrupted, r.RunID)
			}
		case *SessionNamedRecord:
			// The latest record wins, and an empty name clears it.
			s.name = r.Name
		case *WorkspaceSavedRecord, *WorkspaceRemovedRecord:
			s.applyWorkspace(r)
		case *ScriptSavedRecord:
			s.applyScriptRecord(rec)
		case *ScriptRemovedRecord:
			s.applyScriptRecord(rec)
		case *CodemodeStoreRecord:
			s.applyCodemodeStoreRecord(r)
		}
	}
	// The turns that produced no message stand where the view stands
	// when the records end.
	s.placeRemainingTurns(placed)
	// A resumed session guards the native compaction the way the live one did.
	// The first report after the last compaction measured the view the
	// compaction left.
	s.compactedInput, s.compactedReportPending = compactedInputFrom(records)
	out.Messages = len(s.history)
	return lastCompaction, nil
}

// compactedInputFrom returns the input the first usage report after the last
// compaction reported, and whether the compaction still waits for one.
//
// A request a compaction made is the compaction's own, not the view's input,
// so its report is left out. A live session leaves it out the same way. A
// compaction that ended the run never armed the guard, because a handoff
// changes no view. The guard therefore belongs to the compaction before it. A
// model switch cleared a value the window that measured it no longer applied
// to. Its record names only the models, so the switch is taken at its word and
// nothing is armed.
func compactedInputFrom(records []Record) (int, bool) {
	last := -1
	for i, rec := range records {
		compaction, ok := rec.(*CompactionRecord)
		if !ok || compaction.Compaction.End != nil {
			continue
		}
		last = i
	}
	if last < 0 {
		return 0, false
	}
	tail := records[last+1:]
	for _, rec := range tail {
		if _, ok := rec.(*ModelsChangedRecord); ok {
			return 0, false
		}
	}
	for _, rec := range tail {
		usage, ok := rec.(*UsageRecord)
		if !ok || usage.Origin == OriginCompaction || usage.InputTokens <= 0 {
			continue
		}
		return usage.InputTokens, false
	}
	return 0, true
}

// seedCounters continues the session's counters past the ones the
// records hold.
//
// A handle, a message id and a job result's input id each name one
// thing, and they never repeat within a session. A restored session
// carries on after the ones the records already used, so its own calls
// and results are never confused with the earlier ones.
//
// A feed's attempt number names one attempt of that feed, so it too
// carries on: the first attempt a restored session starts is the number
// after the last the records hold. A feed the records never name starts
// at its first attempt.
func (s *Session) seedCounters(records []Record) {
	handles := 0
	messages := 0
	inputs := 0
	jobs := 0
	attempts := map[string]int{}
	for _, rec := range records {
		switch r := rec.(type) {
		case *ToolCallRecord:
			handles = max(handles, handleSeq(r.Handle))
		case *ToolResultRecord:
			handles = max(handles, handleSeq(r.Handle))
		case *MessageRecord:
			messages = max(messages, messageSeq(r.MessageID))
		case *JobStartedRecord:
			jobs = max(jobs, seqOf(r.JobID, 'j'))
		case *JobEndedRecord:
			jobs = max(jobs, seqOf(r.JobID, 'j'))
			inputs = max(inputs, jobInputSeq(s.opts.SessionID, r.InputID))
		case *InputQueuedRecord:
			// A feed's input is queued under the job results' ids, so a
			// restored session continues past it. A client input's id is
			// a ULID, and has no number here.
			inputs = max(inputs, jobInputSeq(s.opts.SessionID, r.InputID))
		case *FeedStartedRecord:
			attempts[r.Feed] = max(attempts[r.Feed], r.Attempt)
		case *FeedEndedRecord:
			attempts[r.Feed] = max(attempts[r.Feed], r.Attempt)
		}
	}
	s.handleSeq = handles
	s.inputSeq = inputs
	s.jobSeq = jobs
	s.messageIDs.Set(messages)
	for name, attempt := range attempts {
		// A feed's records carry its name, and the state a restored
		// session keeps is the instance's: a feed the session starts
		// itself is the one that answers to FeedOrigin.
		if f, ok := s.feeds[string(FeedOrigin(name))]; ok && attempt > f.attempt {
			f.attempt = attempt
		}
	}
}

// scanRuns returns the runs the records hold, in the order they
// started, and the number of turns each of them made.
//
// The turn count comes from the settle record, so the session's turn
// numbers are the ones the records were written with.
func scanRuns(records []Record, out *Restored) ([]string, map[string]int) {
	scan := scanRunsOf(records)
	for _, id := range scan.order {
		if scan.started[id] {
			out.Runs = append(out.Runs, id)
		}
	}
	return scan.order, scan.turns
}

// scanRunsOf scans a record chain for the runs it holds, in the order
// they were first seen, with each run's turn count. It is the one scan
// the session's numbering reads from: the restore's view and the
// retained history number their turns from it, so the two agree about
// what "turn 3" means. A run is a run its boundary records — the
// started or the settled one — name; a turn's other records count
// toward it.
func scanRunsOf(records []Record) runScan {
	var scan runScan
	scan.turns = map[string]int{}
	scan.started = map[string]bool{}
	seen := map[string]bool{}
	note := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		scan.order = append(scan.order, id)
	}
	for _, rec := range records {
		switch r := rec.(type) {
		case *RunStartedRecord:
			note(r.RunID)
			scan.started[r.RunID] = true
		case *RunSettledRecord:
			note(r.RunID)
			if r.Turns > scan.turns[r.RunID] {
				scan.turns[r.RunID] = r.Turns
			}
		case *MessageRecord:
			if r.Turn > scan.turns[r.RunID] {
				scan.turns[r.RunID] = r.Turn
			}
		case *UsageRecord:
			if r.Turn > scan.turns[r.RunID] {
				scan.turns[r.RunID] = r.Turn
			}
		case *ToolCallRecord:
			if r.Turn > scan.turns[r.RunID] {
				scan.turns[r.RunID] = r.Turn
			}
		case *ToolResultRecord:
			if r.Turn > scan.turns[r.RunID] {
				scan.turns[r.RunID] = r.Turn
			}
		}
	}
	return scan
}

// placeTurn places the turn a message belongs to, and reports how many
// turns are placed.
//
// The turns are placed in the order the records hold them, and a turn
// that produced no message is placed where the next turn starts: it
// holds nothing, and its place is where the view stood.
func (s *Session) placeTurn(placed int, sessionTurn map[turnKey]int, run string, turn int) int {
	st, ok := sessionTurn[turnKey{run: run, turn: turn}]
	if !ok || st < 1 || st > len(s.spans) {
		return placed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The turns between the last placed one and this one produced no
	// message: they hold nothing, and they stand where this turn
	// starts.
	for t := placed + 1; t < st; t++ {
		s.spans[t-1].start = len(s.history) - 1
		s.spans[t-1].end = len(s.history) - 1
	}
	span := &s.spans[st-1]
	if st > placed {
		// The turn's first message: the span starts where it stands.
		span.start = len(s.history) - 1
		placed = st
	}
	span.end = len(s.history)
	return placed
}

// placeRemainingTurns places the turns that produced no message at the
// end of the view.
func (s *Session) placeRemainingTurns(placed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for t := placed + 1; t <= len(s.spans); t++ {
		s.spans[t-1].start = len(s.history)
		s.spans[t-1].end = len(s.history)
	}
}

// rememberCall remembers a call the records hold.
//
// A nested call is not one of the turn's model-made calls: it does not
// join the turn's summary, and the result the records hold for it is
// not one of the model's either. It reports whether the call was nested.
func (s *Session) rememberCall(r *ToolCallRecord, sessionTurn map[turnKey]int) bool {
	if r.Parent != "" {
		return true
	}
	st := sessionTurn[turnKey{run: r.RunID, turn: r.Turn}]
	if st < 1 || st > len(s.turns) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	summary := s.turns[st-1]
	for _, call := range summary.Calls {
		if call.Handle == r.Handle {
			return false
		}
	}
	calls := append(append([]ToolCallSummary(nil), summary.Calls...), ToolCallSummary{Handle: r.Handle, Tool: r.Tool, Summary: r.Summary})
	summary.Calls = calls
	s.turns[st-1] = summary
	return false
}

// rememberRecordedResult remembers a result the records hold.
//
// The result is the model-facing one: the record holds the text the
// model read, and a redacted result holds nothing but what the redaction
// left.
func (s *Session) rememberRecordedResult(r *ToolResultRecord, sessionTurn map[turnKey]int) {
	st := sessionTurn[turnKey{run: r.RunID, turn: r.Turn}]
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[r.Handle] = ToolResult{Text: r.Text, Structured: r.Structured}
	s.resultMeta[r.Handle] = resultMeta{tool: r.Tool, turn: st}
	if st < 1 || st > len(s.turns) {
		return
	}
	summary := s.turns[st-1]
	for i := range summary.Calls {
		if summary.Calls[i].Handle == r.Handle {
			summary.Calls[i].Outcome = r.Outcome
			s.turns[st-1] = summary
			return
		}
	}
}

// rememberMessageResult remembers what a message says about a result.
//
// A tool result's message carries the call's id and whether the result
// was an error: the session needs both to find the result in the view.
func (s *Session) rememberMessageResult(r *MessageRecord) {
	for _, block := range r.Content {
		if block.Kind != ContentToolResult {
			continue
		}
		handle := handleInText(block.Text)
		if handle == "" {
			continue
		}
		s.mu.Lock()
		if meta, ok := s.resultMeta[handle]; ok {
			meta.callID = block.ToolCallID
			s.resultMeta[handle] = meta
			result, ok := s.results[handle]
			if ok {
				result.IsError = block.IsError
				s.results[handle] = result
			}
		}
		s.mu.Unlock()
	}
}

// handleInText returns the handle a model-facing result text names.
//
// The text starts with the handle line, so the handle is the first word
// between the brackets.
func handleInText(text string) string {
	if !strings.HasPrefix(text, "[") {
		return ""
	}
	end := strings.Index(text, "]")
	if end < 0 {
		return ""
	}
	line := text[1:end]
	sep := strings.Index(line, " ·")
	if sep < 0 {
		return ""
	}
	return line[:sep]
}

// unansweredCall returns the first tool call in the rebuilt view that
// has no result, or the empty string when every call is paired.
//
// A request carries the view, so an unanswered call is a request the
// provider rejects. The restore refuses it rather than handing back a
// session whose first request fails.
//
// A continuation is the one exception: the calls it replays and the asks
// it re-asks are answered by the run it resumes, so they are paired by
// the resumed run rather than by the records. The calls the plan covers
// are left out of the check.
func (s *Session) unansweredCall() string {
	covered, _ := s.pendingCoveredCalls()
	s.mu.Lock()
	defer s.mu.Unlock()
	var calls []string
	results := map[string]bool{}
	for _, msg := range s.history {
		for _, block := range msg.Content {
			switch block.Kind {
			case ContentToolCall:
				calls = append(calls, block.ToolCallID)
			case ContentToolResult:
				results[block.ToolCallID] = true
			}
		}
	}
	for _, id := range calls {
		if results[id] || covered[id] {
			continue
		}
		return id
	}
	return ""
}

// applyRecordedCompaction applies a compaction the records hold.
//
// The compaction is applied as it was recorded: the strategy that made
// it never runs again.
func (s *Session) applyRecordedCompaction(c Compaction) error {
	if err := s.validateCompaction(c); err != nil {
		return err
	}
	view, err := s.buildCompactionView(c)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = view.history
	s.spans = view.spans
	for handle, result := range view.results {
		s.results[handle] = result
	}
	s.est.rebase(s.modelMessagesLocked())
	return nil
}
