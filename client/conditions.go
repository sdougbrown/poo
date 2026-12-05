package client

import "github.com/sdougbrown/poo/wire/protocol"

// The live-state values the conditions read. The state publishes them as
// strings, so a client names the ones its rules turn on rather than growing a
// shared constant for every row the server might publish. The reasoning
// modes are the exception: the catalog vocabulary is the wire contract's own
// (protocol names it beside the models/list result the client decodes), so
// the conditions read protocol's constants and no private copies exist.
const (
	// admissionOpen is the admission of a session that accepts a prompt.
	admissionOpen = "open"
	// runPhaseActive is the phase of a run that is under way.
	runPhaseActive = "active"
	// jobStatusRunning is the status of a job that has not ended. A job's row
	// stays after the job ends, so the status is what says the job still runs.
	jobStatusRunning = "running"
	// jobStatusRestarting is the status of a feed waiting for its next
	// attempt: the job is alive between attempts.
	jobStatusRestarting = "restarting"
	// jobStatusSuspended is the status of a feed its filter stopped: alive,
	// but running no attempt until something starts it again.
	jobStatusSuspended = "suspended"
)

// ConditionAskOutstanding is the condition a client supplies itself: the
// connection holds a permission ask it has not answered.
//
// Conditions cannot derive it, because the ask that makes an answer possible is
// the wire request the client holds rather than a row in the snapshot: the
// protected intents gate on the request that echoes back to the server, not on
// a state that could be stale. An evaluator adds this key to the derived map
// before it checks the intent table.
const ConditionAskOutstanding = "ask_outstanding"

// Conditions derives the base intent table's conditions from a state.
//
// The result is what the state itself can answer; see ConditionAskOutstanding
// for the one condition an evaluator adds. The derivation is pure: a state is
// read, never changed, so the host and every client judge the same state the
// same way.
//
// A fitted snapshot carries no collections, so the conditions a collection
// answers — call_backgroundable, jobs_running — read false. That is the
// intended answer for a state the server could not send whole: the snapshot
// still says what the session is doing, and a client that cannot see the calls
// and jobs rows does not offer to move one.
func Conditions(state State) map[string]any {
	runActive := RunActive(state)
	entry, listed := state.Catalog[state.Model.Chat]
	mode, levelList := reasoningOf(state, entry, listed)
	return map[string]any{
		// A prompt is taken exactly when the session's admission is open,
		// which is the decision the server's own Prompt makes.
		"prompt_available": state.Admission == admissionOpen,
		// A steer is a message into a run under way, and a cancel is aimed at
		// one: the two names answer the same phase today, and each intent reads
		// the name that says what it needs.
		"steer_available": runActive,
		"run_active":      runActive,
		// A call can move to the background when its row says so, and the row
		// carries the tool's own eligibility.
		"call_backgroundable": hasBackgroundableCall(state.Calls),
		// A job's row outlives the job, so a row that has ended does not keep
		// the cancel available.
		"jobs_running": hasRunningJob(state.Jobs),
		// The level is set on a model that controls its reasoning; a model
		// with no control has none to set.
		"reasoning_settable": mode != "" && mode != protocol.ReasoningModeNone,
		// Cycling climbs the levels the model declares, and a switch climbs
		// its own two states.
		"reasoning_cyclable": len(levelList) > 0 || mode == protocol.ReasoningModeToggle,
		// The levels are the catalog's when the catalog lists the chat model,
		// and the snapshot's when it does not: a fitted snapshot drops the
		// model's level list, so a summary that preserved it answers, while a
		// minimal one — which drops the model row entirely — has nothing to
		// fall back to.
		"reasoning_levels": levels(levelList),
	}
}

// RunActive reports whether a run is under way: the run a steer and a cancel
// aim at, and the work an interface shows as in progress.
func RunActive(state State) bool {
	return state.Run != nil && state.Run.Phase == runPhaseActive
}

// reasoningOf names how the chat model's reasoning is controlled, from the
// catalog when it lists the model and from the snapshot's own model row when
// it does not.
//
// The catalog is the fuller authority — it holds every model a switch could
// move to — but the server preserves the current model's mode in a fitted
// summary, and the conditions must not flap off for a model the client was
// steering moments earlier only because the listing has not landed yet. A
// snapshot that carries no model row (the minimal form) has nothing to fall
// back to, so the conditions read unset.
func reasoningOf(state State, entry CatalogEntry, listed bool) (mode string, levelList []string) {
	if listed {
		return entry.ReasoningMode, entry.ReasoningLevels
	}
	return state.Model.ReasoningMode, state.Model.ReasoningLevels
}

// hasBackgroundableCall reports a call row that could go live.
func hasBackgroundableCall(calls map[string]protocol.LiveCall) bool {
	for _, call := range calls {
		if call.Eligible {
			return true
		}
	}
	return false
}

// hasRunningJob reports a job or feed row that is still alive.
func hasRunningJob(jobs map[string]protocol.LiveJob) bool {
	for _, job := range jobs {
		if JobAlive(job) {
			return true
		}
	}
	return false
}

// JobAlive reports a job or feed row whose work is still alive, the rows a
// cancel still reaches: running is a job under way, restarting is a feed
// between attempts, and suspended is a feed its filter stopped. A held row is
// a result the model has not read — the work is done, so there is nothing left
// to cancel.
func JobAlive(job protocol.LiveJob) bool {
	switch job.Status {
	case jobStatusRunning, jobStatusRestarting, jobStatusSuspended:
		return true
	}
	return false
}

// levels returns a model's declared levels as a condition value, empty rather
// than nil so the condition encodes as an empty list.
func levels(declared []string) []string {
	if declared == nil {
		return []string{}
	}
	return declared
}
