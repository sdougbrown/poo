// Package responses implements the OpenAI Responses API transport.
//
// The transport speaks SSE over a plain HTTP POST, in the shape the stateless
// Responses API accepts. It serves any endpoint that answers
// <base>/responses with a bearer key: the OpenAI API, a local Ollama server,
// and an OpenAI-compatible gateway.
//
// What the Responses API says is not here: the request's shape, the history's
// items and the answer's events are the provider/internal/responses package's.
// What is here is what this transport needs: the endpoint, the credential, the
// headers, the retry policy, and the request policy the body follows.
package responses

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/responses"
	"github.com/sdougbrown/poo/provider/internal/support"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// Attempt is one attempt of a request that failed.
//
// It is the openai transport's own type, aliased here so a consumer reads one
// type for the same thing.
type Attempt = core.Attempt

// Options configures the transport.
type Options struct {
	// Endpoint is the endpoint's base, e.g. "https://ollama.com/v1".
	Endpoint string
	// Model is the model identifier.
	Model string
	// APIKey is the bearer token, empty when the endpoint needs none.
	APIKey string
	// ToolsMode is how the run asks for tool calls: "native", "auto" or
	// "none". A model info that names a mode wins over this one.
	//
	// The Responses API makes native calls only, so "text" is a
	// configuration error.
	ToolsMode string
	// ModelInfo is the model's info. It names the reasoning control, the
	// temperature control and the modalities.
	ModelInfo core.ModelInfo
	// Reasoning is the reasoning setting: "default", a named level,
	// "off", or a number of thinking tokens. The default sends no
	// reasoning field, and the endpoint's own effort applies. A model
	// info that names a reasoning control wins over this one.
	Reasoning string
	// ReasoningSummary is the summary the endpoint returns with the
	// reasoning: "auto", "concise" or "detailed". Empty means "auto"
	// when the request reasons, and nothing when it does not.
	ReasoningSummary string
	// Sampling holds the sampling overrides. They win over the model
	// info's own defaults, field by field.
	Sampling core.Sampling
	// Logger receives the transport's notes. A nil logger drops them.
	Logger *slog.Logger
	// OnAttempt is called for every attempt that failed, so a consumer
	// can write the attempt to its log.
	OnAttempt func(Attempt)
	// HTTPClient is the client to use. Nil means a default client.
	HTTPClient *http.Client
	// Timeout bounds a whole request, streaming included. Zero means no
	// extra bound beyond the run's context.
	Timeout time.Duration
	// SessionHeader is the name of a header that carries the request's
	// session id, for an endpoint whose gateway routes one conversation's
	// requests together. Empty sends none.
	SessionHeader string
	// UserAgent is what the client calls itself on the request. A gateway
	// that watches its traffic asks each client to name itself, and a
	// client that says nothing is named by the HTTP library alone. Empty
	// sends none.
	UserAgent string
}

// Transport is the OpenAI Responses chat transport.
type Transport struct {
	cfg    Options
	http   *http.Client
	policy support.Policy
	logger *slog.Logger
}

// New returns a transport.
func New(cfg Options) *Transport {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}}
	}
	policy := support.DefaultPolicy().With(cfg.ModelInfo.Retry)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Transport{cfg: cfg, http: client, policy: policy, logger: logger}
}

// Stream starts a Responses request and returns the response stream.
//
// The snapshot is the serialized request body, exactly as it went out. A
// fork is built from it, so the fork sends the same prefix.
func (t *Transport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	body, err := t.buildBody(req)
	if err != nil {
		return nil, core.Rendered{}, err
	}
	rendered := core.Rendered{
		API:       core.APIResponses,
		Body:      body,
		Messages:  len(req.Messages),
		Inputs:    responses.ModalitiesOf(t.modelInfo(req)).Inputs(),
		SessionID: req.SessionID,
		MaxTokens: maxTokens(req, t.modelInfo(req)),
		Meta:      transport.RequestMeta(body, "input"),
	}

	open := func(ctx context.Context) (support.Reader, error) {
		return t.open(ctx, body, req.SessionID)
	}
	report := support.Reporter(t.cfg.OnAttempt, req.OnAttempt)
	reader, attempt, err := support.OpenWithRetry(ctx, t.policy, open, report)
	if err != nil {
		return nil, rendered, err
	}
	return support.NewRetrying(ctx, t.policy, open, report, reader, attempt), rendered, nil
}

// Fork sends a body that is byte-identical to the snapshot. Four fields
// change. They are the input items appended after the last one and the output
// limit. The tool choice is set to none, and the response format is the one
// the options ask for.
//
// The appended messages are shaped by the attachments the snapshot carries.
// The model info a request was shaped for is not part of the body. The
// snapshot's inputs therefore say which attachments the model reads. Its
// session is the one the fork names.
func (t *Transport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	if prev.API != core.APIResponses {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: fmt.Sprintf("the request snapshot belongs to the %q API, not the Responses API", prev.API),
		}
	}
	if len(prev.Body) == 0 {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: "the request snapshot holds no body to fork",
		}
	}
	body, err := responses.AppendInput(prev.Body, appended, responses.ModalitiesFrom(prev.Inputs))
	if err != nil {
		return nil, err
	}
	body, err = responses.WithMaxOutputTokens(body, maxTokens)
	if err != nil {
		return nil, err
	}
	body, err = responses.WithoutTools(body)
	if err != nil {
		return nil, err
	}
	if opts.JSON {
		body, err = responses.WithJSONFormat(body)
		if err != nil {
			return nil, err
		}
	}
	open := func(ctx context.Context) (support.Reader, error) {
		return t.open(ctx, body, prev.SessionID)
	}
	report := support.Reporter(t.cfg.OnAttempt, nil)
	reader, attempt, err := support.OpenWithRetry(ctx, t.policy, open, report)
	if err != nil {
		return nil, err
	}
	return support.NewRetrying(ctx, t.policy, open, report, reader, attempt), nil
}

// open sends a serialized body and returns the response stream.
//
// Stream and Fork both go through it, so the timeout, the headers and the
// error classification mean the same thing for both.
func (t *Transport) open(ctx context.Context, body []byte, session string) (*responses.Reader, error) {
	// One parse serves both bounds, and open runs once per attempt.
	bound := responses.SilenceBound(body)
	return support.OpenStream(ctx, support.OpenOptions[*responses.Reader]{
		Client:  t.http,
		Timeout: t.cfg.Timeout,
		// A persistent turn can stay silent for the whole deadline, so
		// its bound is the deadline rather than the default.
		ProgressTimeout: bound,
		IdleTimeout:     bound,
		Request: func(ctx context.Context) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ResponsesURL(t.cfg.Endpoint), bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
			if t.cfg.APIKey != "" {
				req.Header.Set("Authorization", "Bearer "+t.cfg.APIKey)
			}
			if t.cfg.SessionHeader != "" && session != "" {
				req.Header.Set(t.cfg.SessionHeader, session)
			}
			if t.cfg.UserAgent != "" {
				req.Header.Set("User-Agent", t.cfg.UserAgent)
			}
			return req, nil
		},
		Build: responses.NewReader,
	})
}

// ResponsesURL returns the Responses URL of an endpoint.
//
// A base URL that already ends in /responses is used as it is.
func ResponsesURL(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(base, "/responses") {
		return base
	}
	return base + "/responses"
}
