package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/decide"
)

// DefaultDecisionsTimeout is the latency budget of one Decisions call.
//
// The budget covers the whole call, the split requests included: a call
// that is split into three requests has one budget and not three.
const DefaultDecisionsTimeout = 1500 * time.Millisecond

// DecisionsConfig configures the decisions decider.
type DecisionsConfig struct {
	// Endpoint is the endpoint's base, e.g. "https://api.openai.com/v1".
	Endpoint string
	// Model is the identifier the endpoint calls the model.
	Model string
	// APIKey is the bearer token, empty when the endpoint needs none.
	APIKey string
	// HTTPClient is the client to use. Nil means a default client.
	HTTPClient *http.Client
	// Timeout bounds one Decide call, the split requests included.
	// Zero means DefaultDecisionsTimeout.
	Timeout time.Duration
	// UserAgent is what the client calls itself on the request. Empty
	// sends none.
	UserAgent string
}

// DecisionsDecider asks a decision model over OpenAI's Decisions API.
//
// The endpoint is POST /v1/decisions: the input is shared evidence, and
// the questions are predicate, choice or score questions answered in
// question order. The questions go out in batches of at most
// sixty-four, with at most four requests in flight.
//
// Every failure of a call is a deferral. A decision that could not be
// made is never an approval: the caller decides what happens next.
type DecisionsDecider struct {
	cfg DecisionsConfig
	// caller is the HTTP side and the request count.
	caller decisionCaller
}

// NewDecisionsDecider returns a decider.
func NewDecisionsDecider(cfg DecisionsConfig) *DecisionsDecider {
	return &DecisionsDecider{cfg: cfg, caller: newDecisionCaller(cfg.HTTPClient, cfg.APIKey, cfg.UserAgent)}
}

// NewDecisionsDeciderFor returns a decider for a model.
//
// The model's endpoint and identifier are used when the configuration
// names none, and the model must serve the decisions operation: a model
// that does not cannot answer a question, and assigning it to the
// decider's role is refused.
func NewDecisionsDeciderFor(model poo.ModelInfo, cfg DecisionsConfig) (*DecisionsDecider, error) {
	if !model.HasOp(poo.OpDecisions) {
		return nil, fmt.Errorf("openai: the model %q does not serve the %q operation",
			modelName(model), poo.OpDecisions)
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = model.Endpoint
	}
	if cfg.Model == "" {
		cfg.Model = model.ModelID
	}
	return NewDecisionsDecider(cfg), nil
}

// Decide asks the questions about the state.
//
// The questions are checked before anything is sent: a question that is
// wrong is the caller's bug, and no request goes out for it.
//
// The call has one latency budget, the split requests included. A
// timeout, a failure, a missing answer and a distribution that does not
// add up are all deferrals.
func (d *DecisionsDecider) Decide(ctx context.Context, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
	if err := d.validateForTransport(qs); err != nil {
		return nil, err
	}
	budget := d.cfg.Timeout
	if budget <= 0 {
		budget = DefaultDecisionsTimeout
	}
	return d.caller.decide(ctx, d, state, instructions, qs, budget)
}

// validateForTransport checks the questions' shapes for this transport.
//
// The endpoint requires a choice question to offer at least two
// choices. A one-option choice is the caller's bug, so the call fails
// with ErrInvalidQuestion and no request is sent; the shared question
// validation keeps one-option support for System One.
func (d *DecisionsDecider) validateForTransport(qs []decide.Question) error {
	for _, q := range qs {
		switch k := q.Kind.(type) {
		case decide.Choice:
			if len(k.Choices) < 2 {
				return fmt.Errorf("%w: the question %q has %d choices, the endpoint needs at least 2",
					decide.ErrInvalidQuestion, q.ID, len(k.Choices))
			}
		case *decide.Choice:
			if k != nil && len(k.Choices) < 2 {
				return fmt.Errorf("%w: the question %q has %d choices, the endpoint needs at least 2",
					decide.ErrInvalidQuestion, q.ID, len(k.Choices))
			}
		}
	}
	return nil
}

// Requests returns how many wire requests the last call made.
func (d *DecisionsDecider) Requests() int { return d.caller.Requests() }

// endpoint is the request's URL.
func (d *DecisionsDecider) endpoint() string { return DecisionsURL(d.cfg.Endpoint) }

// decodeAnswers reads one batch's response body.
func (d *DecisionsDecider) decodeAnswers(raw []byte, qs []decide.Question) ([]decide.Answer, error) {
	var resp decisionsResponse
	if err := decodeJSON(raw, &resp); err != nil {
		return nil, err
	}
	return answersFromDecisions(&resp, qs)
}

// DecisionsURL returns the decisions endpoint of a base URL.
func DecisionsURL(baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(base, "/decisions") {
		return base
	}
	return base + "/decisions"
}

// decisionsRequest is the wire shape of a decisions request.
type decisionsRequest struct {
	// Model is the identifier the endpoint calls the model.
	Model string `json:"model"`
	// Input is the shared evidence: a text string or user messages.
	Input json.RawMessage `json:"input"`
	// Questions are the questions, in the order they were asked.
	Questions []decisionsQuestion `json:"questions"`
}

// decisionsQuestion is the wire shape of one question.
//
// A question is a tagged union: Type names the kind, and the fields
// that kind owns are the only ones set.
type decisionsQuestion struct {
	// Type is the question's type: "predicate", "choice" or "score".
	Type string `json:"type"`
	// Name identifies the question. The answer echoes it.
	Name string `json:"name,omitempty"`
	// Instructions say what to decide.
	Instructions string `json:"instructions"`
	// Choices are the choice values, for a choice question.
	Choices []decisionsChoice `json:"choices,omitempty"`
	// Levels are the score question's levels, lowest first.
	Levels []decide.ScoreLevel `json:"levels,omitempty"`
}

// decisionsChoice is one choice value.
type decisionsChoice struct {
	// Value is the choice's value: a string or a boolean.
	Value any `json:"value"`
	// Description says what the choice means.
	Description string `json:"description,omitempty"`
}

// decisionsResponse is the wire shape of a decisions answer.
type decisionsResponse struct {
	// Model is the model the endpoint used.
	Model string `json:"model"`
	// Answers are the answers, in question order.
	Answers []decisionsAnswer `json:"answers"`
	// Usage is the token accounting.
	Usage *decisionsUsage `json:"usage"`
}

// decisionsAnswer is the wire shape of one answer.
//
// The answer is a tagged union too: Type names the kind, and a refusal
// is the one kind that answers no question.
type decisionsAnswer struct {
	// Type is the answer's type: "predicate", "choice", "score" or
	// "refusal".
	Type string `json:"type"`
	// Name is the question's name, echoed. It is null for an unnamed
	// question.
	Name *string `json:"name"`
	// Probability is the predicate's probability that the condition
	// holds.
	Probability *float64 `json:"probability"`
	// Choice is the choice's chosen value: a string or a boolean.
	Choice json.RawMessage `json:"choice"`
	// Probabilities are the distribution over the question's values.
	Probabilities []decisionsProbability `json:"probabilities"`
	// Confidence is how sure the model is, for a choice or a score.
	Confidence *float64 `json:"confidence"`
	// Score is the probability-weighted mean of the level indices.
	Score *float64 `json:"score"`
}

// decisionsProbability is one entry of an answer's distribution.
type decisionsProbability struct {
	// Value is the choice's value, for a choice answer: a string or a
	// boolean.
	Value json.RawMessage `json:"value"`
	// Label names the level, for a score answer.
	Label string `json:"label"`
	// Probability is the entry's probability. A nil pointer is a
	// missing probability, not a zero.
	Probability *float64 `json:"probability"`
}

// decisionsUsage is the wire shape of the token accounting.
type decisionsUsage struct {
	// InputTokens is the number of prompt tokens.
	InputTokens int `json:"input_tokens"`
	// OutputTokens is the number of completion tokens.
	OutputTokens int `json:"output_tokens"`
}

// buildBody turns the state and the questions into the wire payload.
//
// The call's instructions are the input's framing: the decisions API
// has no request-level instructions field, so they ride the input
// beside the state.
func (d *DecisionsDecider) buildBody(state any, instructions string, qs []decide.Question) ([]byte, error) {
	input, err := decisionsInput(state, instructions)
	if err != nil {
		return nil, err
	}
	questions := make([]decisionsQuestion, 0, len(qs))
	for _, q := range qs {
		question, err := decisionsQuestionOf(q)
		if err != nil {
			return nil, err
		}
		questions = append(questions, question)
	}
	return json.Marshal(decisionsRequest{
		Model:     d.cfg.Model,
		Input:     input,
		Questions: questions,
	})
}

// decisionsInput renders the state and the framing as the input.
//
// A state that is text is sent as it is, and any other state is sent as
// JSON text: the API takes a string or an ordered list of messages, and
// one user message holding the evidence is the shape every question
// shares.
func decisionsInput(state any, instructions string) (json.RawMessage, error) {
	var evidence string
	switch v := state.(type) {
	case nil:
	case string:
		evidence = v
	case []byte:
		evidence = string(v)
	case json.RawMessage:
		evidence = string(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("the state does not encode: %w", err)
		}
		evidence = string(raw)
	}
	text := evidence
	if instructions != "" {
		if text != "" {
			text = instructions + "\n\n" + text
		} else {
			text = instructions
		}
	}
	raw, err := json.Marshal(text)
	if err != nil {
		return nil, fmt.Errorf("the input does not encode: %w", err)
	}
	return raw, nil
}

// decisionsQuestionOf turns a question into its wire shape.
func decisionsQuestionOf(q decide.Question) (decisionsQuestion, error) {
	wire := decisionsQuestion{Name: q.ID, Instructions: q.Instructions}
	kind, err := kindValue(q.ID, q.Kind)
	if err != nil {
		return decisionsQuestion{}, err
	}
	switch k := kind.(type) {
	case decide.Predicate:
		wire.Type = "predicate"
		wire.Instructions = predicateInstructions(k, wire.Instructions)
	case decide.Choice:
		wire.Type = "choice"
		wire.Choices = make([]decisionsChoice, 0, len(k.Choices))
		for _, choice := range k.Choices {
			wire.Choices = append(wire.Choices, decisionsChoice{Value: choice.Value, Description: choice.Description})
		}
	case decide.Score:
		wire.Type = "score"
		wire.Levels = k.Levels
	default:
		return decisionsQuestion{}, fmt.Errorf("the question %q has an unknown kind %T", q.ID, q.Kind)
	}
	return wire, nil
}

// predicateInstructions folds the predicate's descriptions into the
// question's instructions: the descriptions are what the answers mean,
// and the wire carries them in the instructions.
func predicateInstructions(k decide.Predicate, instructions string) string {
	var lines []string
	if k.True != "" {
		lines = append(lines, "A true answer means: "+k.True)
	}
	if k.False != "" {
		lines = append(lines, "A false answer means: "+k.False)
	}
	if len(lines) == 0 {
		return instructions
	}
	if instructions != "" {
		return instructions + "\n\n" + strings.Join(lines, "\n")
	}
	return strings.Join(lines, "\n")
}

// kindValue returns a kind's value, dereferencing a pointer kind.
//
// A typed-nil pointer kind satisfies the interface and is no kind: it
// would be read as a shape with no fields, so it is refused here.
func kindValue(id string, kind decide.Kind) (decide.Kind, error) {
	switch k := kind.(type) {
	case *decide.Predicate:
		if k == nil {
			return nil, fmt.Errorf("the question %q has a nil pointer kind", id)
		}
		return *k, nil
	case *decide.Choice:
		if k == nil {
			return nil, fmt.Errorf("the question %q has a nil pointer kind", id)
		}
		return *k, nil
	case *decide.Score:
		if k == nil {
			return nil, fmt.Errorf("the question %q has a nil pointer kind", id)
		}
		return *k, nil
	}
	return kind, nil
}

// answersFromDecisions turns the endpoint's answers into the package's
// answers.
//
// The answers come back in question order, and each echoes its
// question's name. A refusal answers no question, so the call is a
// deferral. A choice's value is typed, and the package keys it by its
// text.
func answersFromDecisions(resp *decisionsResponse, qs []decide.Question) ([]decide.Answer, error) {
	if len(resp.Answers) != len(qs) {
		return nil, fmt.Errorf("%w: the endpoint answered %d of %d questions",
			decide.ErrDeferred, len(resp.Answers), len(qs))
	}
	out := make([]decide.Answer, 0, len(qs))
	for i, q := range qs {
		wire := resp.Answers[i]
		if wire.Type == "refusal" {
			return nil, fmt.Errorf("%w: the endpoint refused the question %q",
				decide.ErrDeferred, q.ID)
		}
		if wire.Name == nil {
			return nil, fmt.Errorf("%w: the endpoint named no question where %q was asked",
				decide.ErrDeferred, q.ID)
		}
		if *wire.Name != q.ID {
			return nil, fmt.Errorf("%w: the question %q is answered as %q",
				decide.ErrDeferred, q.ID, *wire.Name)
		}
		kind, err := kindValue(q.ID, q.Kind)
		if err != nil {
			return nil, err
		}
		want := ""
		switch kind.(type) {
		case decide.Predicate:
			want = "predicate"
		case decide.Choice:
			want = "choice"
		case decide.Score:
			want = "score"
		default:
			return nil, fmt.Errorf("the question %q has an unknown kind %T", q.ID, q.Kind)
		}
		if wire.Type != want {
			return nil, fmt.Errorf("%w: the question %q expects a %q answer, the endpoint sent a %q",
				decide.ErrDeferred, q.ID, want, wire.Type)
		}
		answer := decide.Answer{ID: q.ID, Confidence: wire.Confidence, Score: wire.Score}
		switch wire.Type {
		case "predicate":
			if wire.Probability == nil {
				return nil, fmt.Errorf("%w: the question %q has no probability", decide.ErrDeferred, q.ID)
			}
			p := *wire.Probability
			answer.Probabilities = map[string]float64{"true": p, "false": 1 - p}
		case "choice":
			choice, ok := choiceText(wire.Choice)
			if !ok {
				return nil, fmt.Errorf("%w: the question %q names no choice", decide.ErrDeferred, q.ID)
			}
			answer.Choice = choice
			offered, err := choiceKeys(q)
			if err != nil {
				return nil, err
			}
			answer.Probabilities = map[string]float64{}
			for _, entry := range wire.Probabilities {
				if entry.Probability == nil {
					return nil, fmt.Errorf("%w: the question %q has a probability with no value", decide.ErrDeferred, q.ID)
				}
				value, ok := choiceText(entry.Value)
				if !ok {
					return nil, fmt.Errorf("%w: the question %q has a probability for no value", decide.ErrDeferred, q.ID)
				}
				if !offered[value] {
					return nil, fmt.Errorf("%w: the question %q has a probability for the unoffered value %q", decide.ErrDeferred, q.ID, value)
				}
				if _, ok := answer.Probabilities[value]; ok {
					return nil, fmt.Errorf("%w: the question %q has two probabilities for the value %q", decide.ErrDeferred, q.ID, value)
				}
				answer.Probabilities[value] = *entry.Probability
			}
		case "score":
			levels := scoreLevelCount(q)
			answer.Probabilities = map[string]float64{}
			for _, entry := range wire.Probabilities {
				if entry.Probability == nil {
					return nil, fmt.Errorf("%w: the question %q has a probability with no value", decide.ErrDeferred, q.ID)
				}
				var level int
				if err := json.Unmarshal(entry.Value, &level); err != nil {
					return nil, fmt.Errorf("%w: the question %q has a probability for no level", decide.ErrDeferred, q.ID)
				}
				if levels != 0 && (level < 0 || level >= levels) {
					return nil, fmt.Errorf("%w: the question %q has a probability for the level index %d, which has no level", decide.ErrDeferred, q.ID, level)
				}
				key := fmt.Sprintf("%d", level)
				if _, ok := answer.Probabilities[key]; ok {
					return nil, fmt.Errorf("%w: the question %q has two probabilities for the level index %d", decide.ErrDeferred, q.ID, level)
				}
				answer.Probabilities[key] = *entry.Probability
			}
		default:
			return nil, fmt.Errorf("%w: the question %q has an unknown answer type %q",
				decide.ErrDeferred, q.ID, wire.Type)
		}
		out = append(out, answer)
	}
	return out, nil
}

// choiceKeys returns the choice question's offered values, keyed by the
// text the answer's probabilities use.
func choiceKeys(q decide.Question) (map[string]bool, error) {
	switch kind := q.Kind.(type) {
	case decide.Choice:
		offered := make(map[string]bool, len(kind.Choices))
		for _, choice := range kind.Choices {
			offered[choice.Key()] = true
		}
		return offered, nil
	case *decide.Choice:
		if kind == nil {
			return nil, fmt.Errorf("%w: the question %q has no choices to check against", decide.ErrDeferred, q.ID)
		}
		return choiceKeys(decide.Question{ID: q.ID, Kind: *kind})
	default:
		return nil, fmt.Errorf("%w: the question %q has no choices to check against", decide.ErrDeferred, q.ID)
	}
}

// scoreLevelCount returns how many levels a score question offers, or
// zero when the question carries no levels.
func scoreLevelCount(q decide.Question) int {
	switch kind := q.Kind.(type) {
	case decide.Score:
		return len(kind.Levels)
	case *decide.Score:
		if kind == nil {
			return 0
		}
		return len(kind.Levels)
	}
	return 0
}

// choiceText returns the text of a choice value.
//
// The value is a string or a boolean, and the text is what the
// package's answer keys use. A value that is neither is no choice.
func choiceText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	switch v := value.(type) {
	case string:
		return v, true
	case bool:
		return fmt.Sprint(v), true
	default:
		return "", false
	}
}
