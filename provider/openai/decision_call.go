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

	"github.com/sdougbrown/poo/core/decide"
)

// The call machinery the decision transports share.
//
// System One and OpenAI's Decisions API differ in their URL, their body
// encoding and their answer decoding, and in nothing else that a caller
// can observe: one latency budget for the whole call, the split requests
// included; every failure a deferral; one request count for the call.
// The policy lives here once, so a fix to it reaches both transports.

// defaultDecisionBudget is the latency budget of one decision call.
//
// The budget covers the whole call, the split requests included: a call
// that is split into three requests has one budget and not three. Both
// transports' zero-value fallbacks take it, so the policy's default is
// defined here once, beside the machinery that applies it.
const defaultDecisionBudget = 1500 * time.Millisecond

// decisionClient is what one decision transport supplies to the shared
// machinery.
type decisionClient interface {
	// endpoint is the request's URL.
	endpoint() string
	// buildBody encodes one batch of questions.
	buildBody(state any, instructions string, qs []decide.Question) ([]byte, error)
	// decodeAnswers reads one batch's response body.
	decodeAnswers(raw []byte, qs []decide.Question) ([]decide.Answer, error)
}

// decisionCaller holds the HTTP side of one transport and the count of
// the requests its last call made.
type decisionCaller struct {
	// http is the client.
	http *http.Client
	// apiKey is the bearer token, empty when the endpoint needs none.
	apiKey string
	// userAgent is what the client calls itself, empty for none.
	userAgent string
	// mu guards requests.
	mu sync.Mutex
	// requests counts the wire requests the last call made.
	requests int
}

// newDecisionCaller returns the caller of one transport.
func newDecisionCaller(httpClient *http.Client, apiKey, userAgent string) decisionCaller {
	if httpClient == nil {
		httpClient = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}}
	}
	return decisionCaller{http: httpClient, apiKey: apiKey, userAgent: userAgent}
}

// Requests returns how many wire requests the last call made.
//
// A call with more than sixty-four questions is split into several
// requests, so the count is not the number of calls.
func (c *decisionCaller) Requests() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests
}

// setRequests records how many wire requests a call made.
func (c *decisionCaller) setRequests(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = n
}

// countRequest records one wire request.
func (c *decisionCaller) countRequest() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
}

// decide asks the questions about the state over the transport, within
// the budget.
//
// The questions are checked before anything is sent: a question that is
// wrong is the caller's bug, and no request goes out for it. A timeout,
// a failure, a missing answer and a distribution that does not add up
// are all deferrals.
func (c *decisionCaller) decide(ctx context.Context, transport decisionClient, state any, instructions string, qs []decide.Question, budget time.Duration) ([]decide.Answer, error) {
	c.setRequests(0)
	if err := decide.ValidateQuestions(qs); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	answers, err := c.ask(ctx, transport, state, instructions, qs)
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

// ask sends the questions and returns the answers.
//
// The questions are split into batches, and the batches go out with at
// most four requests in flight. The answers are merged in the order the
// questions were asked.
func (c *decisionCaller) ask(ctx context.Context, transport decisionClient, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
	batches := decide.SplitQuestions(qs, decide.MaxQuestionsPerRequest)
	if len(batches) == 0 {
		return nil, nil
	}
	answers := make([][]decide.Answer, len(batches))
	errs := make([]error, len(batches))
	var wg sync.WaitGroup
	// The requests in flight are capped, so a call with many questions
	// does not open a socket per question.
	slots := make(chan struct{}, decide.MaxRequestsInFlight)
	for i, batch := range batches {
		wg.Add(1)
		go func(i int, batch []decide.Question) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			got, err := c.askBatch(ctx, transport, state, instructions, batch)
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
func (c *decisionCaller) askBatch(ctx context.Context, transport decisionClient, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
	body, err := transport.buildBody(state, instructions, qs)
	if err != nil {
		return nil, deferred(err)
	}
	raw, err := c.post(ctx, transport.endpoint(), body)
	if err != nil {
		return nil, err
	}
	return transport.decodeAnswers(raw, qs)
}

// post sends the body and returns the response body.
//
// The request is counted before it goes out, so a request that never
// reached the endpoint is still counted.
func (c *decisionCaller) post(ctx context.Context, url string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, deferred(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	c.countRequest()
	resp, err := c.http.Do(req)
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

// decodeJSON unmarshals a response body, reporting a failure as a
// deferral.
func decodeJSON(raw []byte, into any) error {
	if err := json.Unmarshal(raw, into); err != nil {
		return deferred(fmt.Errorf("the answer does not decode: %w", err))
	}
	return nil
}
