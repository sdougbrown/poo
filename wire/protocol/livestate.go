package protocol

import "encoding/json"

// The forms a live state renders as.
//
// The forms are the ones Fit measures in turn, each smaller than the one
// before it, so a client that cannot take the whole state still learns what
// the session is doing.
const (
	// liveFormFull is the state with every collection.
	liveFormFull uint8 = iota
	// liveFormSummary is the identity, the model without its level list, the
	// context, the revision and a count of every collection.
	liveFormSummary
	// liveFormMinimal is the session id, the admission, the run and the
	// revision.
	liveFormMinimal
)

// Fit returns the state as it fits a byte budget.
//
// The full state is returned when its encoding fits. When it does not, the
// summary is measured in its place: the identity, the admission, the run, the
// model without its level list, the context, the revision and a count of every
// collection, with truncated: true. When the summary does not fit either, the
// minimal form is measured: the session id, the admission, the run, the
// revision and truncated: true. Identifiers are never cut, so a budget that
// fits none of the three forms is a refusal: the caller answers with what it
// has rather than handing a client a state it cannot read.
func (l LiveState) Fit(maxBytes int) (LiveState, bool) {
	if fits(l, maxBytes) {
		return l, true
	}
	summary := l.summaryForm()
	if fits(summary, maxBytes) {
		return summary, true
	}
	minimal := l.minimalForm()
	if fits(minimal, maxBytes) {
		return minimal, true
	}
	return minimal, false
}

// fits reports that the state's encoding is within the budget.
func fits(l LiveState, maxBytes int) bool {
	encoded, err := json.Marshal(l)
	return err == nil && len(encoded) <= maxBytes
}

// summaryForm returns the state's summary form.
func (l LiveState) summaryForm() LiveState {
	out := LiveState{
		Session:   l.Session,
		Admission: l.Admission,
		Run:       l.Run,
		LimitWait: l.LimitWait,
		Model:     l.Model,
		Context:   l.Context,
		Rev:       l.Rev,
		Counts:    counts(l),
		Truncated: true,
		form:      liveFormSummary,
	}
	out.Model.ReasoningLevels = nil
	return out
}

// minimalForm returns the state's minimal form.
func (l LiveState) minimalForm() LiveState {
	return LiveState{
		Session:   LiveSession{ID: l.Session.ID},
		Admission: l.Admission,
		Run:       l.Run,
		LimitWait: l.LimitWait,
		Rev:       l.Rev,
		Truncated: true,
		form:      liveFormMinimal,
	}
}

// counts returns how many rows each collection holds.
func counts(l LiveState) map[string]int {
	return map[string]int{
		"interrupted_runs": len(l.InterruptedRuns),
		"asks":             len(l.Asks),
		"calls":            len(l.Calls),
		"jobs":             len(l.Jobs),
		"results":          len(l.Results),
		"feeds":            len(l.Feeds),
		"asides":           len(l.Asides),
	}
}

// MarshalJSON encodes the state in the form it carries: the full state, or one
// of the forms Fit measured.
func (l LiveState) MarshalJSON() ([]byte, error) {
	switch l.form {
	case liveFormSummary:
		return json.Marshal(l.summaryDocument())
	case liveFormMinimal:
		return json.Marshal(l.minimalDocument())
	case liveFormFull:
		// The full state encodes every field, below.
	}
	type plain LiveState
	return json.Marshal(plain(l))
}

// summaryDocument returns the summary form's document.
func (l LiveState) summaryDocument() LiveStateSummary {
	return LiveStateSummary{
		Session:   l.Session,
		Admission: l.Admission,
		Run:       l.Run,
		LimitWait: l.LimitWait,
		Model: LiveStateSummaryModel{
			Chat:          l.Model.Chat,
			Reasoning:     l.Model.Reasoning,
			ReasoningMode: l.Model.ReasoningMode,
			ContextLimit:  l.Model.ContextLimit,
			InputLimit:    l.Model.InputLimit,
			MaxOutput:     l.Model.MaxOutput,
		},
		Context:   l.Context,
		Rev:       l.Rev,
		Counts:    l.Counts,
		Truncated: true,
	}
}

// minimalDocument returns the minimal form's document.
func (l LiveState) minimalDocument() LiveStateMinimal {
	return LiveStateMinimal{
		Session:   LiveStateMinimalSession{ID: l.Session.ID},
		Admission: l.Admission,
		Run:       l.Run,
		LimitWait: l.LimitWait,
		Rev:       l.Rev,
		Truncated: true,
	}
}

// LiveStateSummary is the shape the summary form encodes.
//
// It is a type of its own, so a collection cannot leak into a form that
// promises not to carry one.
type LiveStateSummary struct {
	Session   LiveSession           `json:"session"`
	Admission string                `json:"admission"`
	Run       *LiveRun              `json:"run,omitempty"`
	LimitWait *LiveLimitWait        `json:"limit_wait,omitempty"`
	Model     LiveStateSummaryModel `json:"model"`
	Context   LiveContext           `json:"context"`
	Rev       int64                 `json:"rev"`
	Counts    map[string]int        `json:"counts"`
	Truncated bool                  `json:"truncated"`
}

// LiveStateSummaryModel is the model the summary form carries: the name and the
// limits, without the level list, which is the largest part of the model and
// not needed to read the rest of the state.
type LiveStateSummaryModel struct {
	Chat          string `json:"chat"`
	Reasoning     string `json:"reasoning,omitempty"`
	ReasoningMode string `json:"reasoning_mode,omitempty"`
	ContextLimit  int    `json:"context_limit"`
	InputLimit    int    `json:"input_limit,omitempty"`
	MaxOutput     int    `json:"max_output,omitempty"`
}

// LiveStateMinimal is the shape the minimal form encodes.
//
// The form carries the session id rather than the whole identity because the
// id is how a client names the session, and it is never cut.
type LiveStateMinimal struct {
	Session   LiveStateMinimalSession `json:"session"`
	Admission string                  `json:"admission"`
	Run       *LiveRun                `json:"run,omitempty"`
	LimitWait *LiveLimitWait          `json:"limit_wait,omitempty"`
	Rev       int64                   `json:"rev"`
	Truncated bool                    `json:"truncated"`
}

// LiveStateMinimalSession is the identity the minimal form carries.
type LiveStateMinimalSession struct {
	ID string `json:"id"`
}
