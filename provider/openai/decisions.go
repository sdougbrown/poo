package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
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
	cfg  DecisionsConfig
	http *http.Client
	// mu guards requests.
	mu sync.Mutex
	// requests counts the wire requests the last call made.
	requests int
}

// NewDecisionsDecider returns a decider.
func NewDecisionsDecider(cfg DecisionsConfig) *DecisionsDecider {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}}
	}
	return &DecisionsDecider{cfg: cfg, http: client}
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
	d.setRequests(0)
	if err := decide.ValidateQuestions(qs); err != nil {
		return nil, err
	}
	budget := d.cfg.Timeout
	if budget <= 0 {
		budget = DefaultDecisionsTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	answers, err := d.ask(ctx, state, instructions, qs)
	if err != nil {
		return nil, err
	}
	// The answers read the way the questions were asked.
	answers = decide.SortAnswers(qs, answers)
	if err := decide.ValidateAnswers(qs, answers); err != nil {
		return nil, err
	}
	return answers, nil
}

// Requests returns how many wire requests the last call made.
func (d *DecisionsDecider) Requests() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.requests
}

// setRequests records how many wire requests a call made.
func (d *DecisionsDecider) setRequests(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = n
}

// countRequest records one wire request.
func (d *DecisionsDecider) countRequest() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests++
}

// ask sends the questions and returns the answers.
//
// The questions are split into batches, and the batches go out with at
// most four requests in flight. The answers are merged in the order the
// questions were asked.
func (d *DecisionsDecider) ask(ctx context.Context, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
	batches := decide.SplitQuestions(qs, decide.MaxQuestionsPerRequest)
	if len(batches) == 0 {
		return nil, nil
	}
	answers := make([][]decide.Answer, len(batches))
	errs := make([]error, len(batches))
	var wg sync.WaitGroup
	slots := make(chan struct{}, decide.MaxRequestsInFlight)
	for i, batch := range batches {
		wg.Add(1)
		go func(i int, batch []decide.Question) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			got, err := d.askBatch(ctx, state, instructions, batch)
			answers[i], errs[i] = got, err
		}(i, batch)
	}
	wg.Wait()
	// The first failure is the one reported, and the batches are in
	// order, so the failure names the earliest batch that failed.
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	var out []decide.Answer
	for _, batch := range answers {
		out = append(out, batch...)
	}
	return out, nil
}

// askBatch sends one batch of questions and reads the answers.
func (d *DecisionsDecider) askBatch(ctx context.Context, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
	body, err := d.buildBody(state, instructions, qs)
	if err != nil {
		return nil, deferred(err)
	}
	raw, err := d.post(ctx, body)
	if err != nil {
		return nil, err
	}
	var resp decisionsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, deferred(fmt.Errorf("the answer does not decode: %w", err))
	}
	return answersFromDecisions(&resp, qs)
}

// post sends the body and returns the response body.
//
// The request is counted before it goes out, so a request that never
// reached the endpoint is still counted.
func (d *DecisionsDecider) post(ctx context.Context, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, DecisionsURL(d.cfg.Endpoint), bytes.NewReader(body))
	if err != nil {
		return nil, deferred(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if d.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", d.cfg.UserAgent)
	}
	if d.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+d.cfg.APIKey)
	}
	d.countRequest()
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, deferred(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, deferred(fmt.Errorf("the endpoint answered %s: %s",
			resp.Status, strings.TrimSpace(string(raw))))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<24))
	if err != nil {
		return nil, deferred(err)
	}
	return raw, nil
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
	// Probability is the entry's probability.
	Probability float64 `json:"probability"`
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
			answer.Probabilities = map[string]float64{}
			for _, entry := range wire.Probabilities {
				value, ok := choiceText(entry.Value)
				if !ok {
					return nil, fmt.Errorf("%w: the question %q has a probability for no value", decide.ErrDeferred, q.ID)
				}
				answer.Probabilities[value] = entry.Probability
			}
		case "score":
			answer.Probabilities = map[string]float64{}
			for _, entry := range wire.Probabilities {
				var level int
				if err := json.Unmarshal(entry.Value, &level); err != nil {
					return nil, fmt.Errorf("%w: the question %q has a probability for no level", decide.ErrDeferred, q.ID)
				}
				answer.Probabilities[fmt.Sprintf("%d", level)] = entry.Probability
			}
		default:
			return nil, fmt.Errorf("%w: the question %q has an unknown answer type %q",
				decide.ErrDeferred, q.ID, wire.Type)
		}
		out = append(out, answer)
	}
	return out, nil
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
