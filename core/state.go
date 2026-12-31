package core

// State is where a session is in the agent loop.
//
// The set is closed. The core moves between these states and nothing
// else, and a consumer that wants a new step uses a hook rather than a
// state.
type State string

const (
	// StateIdle means the session has no run.
	StateIdle State = "idle"
	// StateRequesting means the run is asking the provider for a
	// response.
	StateRequesting State = "requesting"
	// StateStreaming means the provider's answer is arriving.
	StateStreaming State = "streaming"
	// StateExecuting means the run is running the tool calls the model
	// asked for.
	StateExecuting State = "executing"
	// StateCompacting means the run is asking the compactor to compact
	// the view before the next request.
	StateCompacting State = "compacting"
	// StateWaiting means the run is open while a job it started runs.
	//
	// The run leaves the state when a job result or a client message
	// arrives, and it settles from it on a cancel or a budget.
	StateWaiting State = "waiting"
	// StateSettling means the run is finalizing.
	StateSettling State = "settling"
	// StateSettled means the run has settled.
	StateSettled State = "settled"
)

// legalStates lists, for each state, the states the session may move to.
//
// The table is the FSM: a transition that is not in it is a bug in the
// core, and the transition function is the only place that moves. A
// settled session takes a new prompt, so settled leads back to
// requesting for the next run of a multi-run session. The tests check
// every transition a session takes against the table.
var legalStates = map[State][]State{
	StateIdle:       {StateRequesting},
	StateRequesting: {StateStreaming, StateExecuting, StateCompacting, StateRequesting, StateWaiting, StateSettling},
	StateStreaming:  {StateExecuting, StateRequesting, StateCompacting, StateWaiting, StateSettling},
	StateExecuting:  {StateExecuting, StateRequesting, StateCompacting, StateWaiting, StateSettling},
	StateCompacting: {StateRequesting, StateWaiting, StateSettling},
	StateWaiting:    {StateRequesting, StateCompacting, StateSettling},
	StateSettling:   {StateSettled},
	StateSettled:    {StateRequesting},
}

// IsLegal reports whether a session may move from one state to another.
//
// The table is the FSM's own: a transition that is not in it is a bug in
// the core.
func IsLegal(from, to State) bool {
	for _, s := range legalStates[from] {
		if s == to {
			return true
		}
	}
	return false
}

// transition moves the session to a new state.
//
// The transition function is the only place that changes the state, and
// it records the move so a reader can see the path the run took.
func (s *Session) transition(to State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.liveTxLocked()
	s.transitionLocked(tx, to)
	tx.commitLocked()
}

// transitionLocked moves the session to a new state.
//
// The caller holds the session's lock. When tx is non-nil and the run enters
// StateSettling, the settling phase is staged into tx for the caller to commit.
func (s *Session) transitionLocked(tx *liveTx, to State) {
	if s.state == to {
		return
	}
	// A run's goroutine can still be winding down after the finalization
	// began, and what it does then never moves the session out of
	// settling or settled: the finalization settles it, and only the next
	// run leaves settled.
	if (s.state == StateSettling || s.state == StateSettled) && !IsLegal(s.state, to) {
		return
	}
	// settled -> requesting is the next run's move, not the old run's.
	// The old run is winding down, so it has settled or is finalizing.
	if s.state == StateSettled && to == StateRequesting && (s.run == nil || s.run.committed || s.run.finalizing) {
		return
	}
	if s.state == StateWaiting && to != StateWaiting && s.run != nil {
		// The driver consumed any delivered wake when it leaves the waiting
		// state, so the wake claim and the transition are one step.
		s.run.waking = 0
	}
	s.state = to
	s.inspectStateLocked(to)
	s.transitions = append(s.transitions, to)
	if to == StateSettling && tx != nil {
		s.stageRunLocked(tx)
	}
	s.noteHibernateChangeLocked()
}
