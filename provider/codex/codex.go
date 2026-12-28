// Package codex implements the ChatGPT Codex Responses transport.
//
// The Codex endpoint speaks the OpenAI Responses API with a base URL, an
// authentication scheme and a handful of body fields of its own. Requests go
// to <endpoint>/codex/responses, and the bearer token is the ChatGPT
// credential. The account rides beside the token in a header. The body asks
// for the reasoning summaries the endpoint returns.
//
// The transport is stateless like every other. The request carries the whole
// history, `store` is always false, and the reasoning the endpoint returned
// travels back as an opaque provider block.
//
// The reader a request returns implements two reporting seams besides the
// stream itself. ReportUsage reports the endpoint's own counts.
// ReportProviderBlocks holds the reasoning items the endpoint returned, with
// the payload that lets it take them back. The core records those with the
// response's message, and the next request gives them back. That is what
// carries the reasoning across turns of a storeless endpoint. An item the
// endpoint cut short before it carried that payload is not a block. Its
// summary already travelled as the thinking text, and replaying it would name
// an item the endpoint cannot match.
//
// The transport also implements poo.NativeCompactor. A compaction request is a
// normal request whose last input item is the compaction trigger. Its
// compaction items are the window the core installs, verbatim.
//
// What the Responses API says is not here: the request's shape, the history's
// items and the answer's events are the provider/internal/responses package's.
// What is here is what this endpoint needs: the credential, the URL, the
// headers and the policy the body follows.
package codex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/responses"
	"github.com/sdougbrown/poo/provider/internal/support"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// DefaultEndpoint is the endpoint the Codex requests go to when the
// configuration names none.
const DefaultEndpoint = "https://chatgpt.com/backend-api"

// DefaultOriginator is the originator header the Codex endpoint expects
// when the configuration names none.
const DefaultOriginator = "poo"

// Credential is what a Codex request authenticates with.
type Credential struct {
	// Token is the bearer token.
	Token string
	// AccountID is the ChatGPT account the token belongs to. It is the
	// chatgpt-account-id header, and a credential without one fails the
	// request before it goes out.
	//
	// The resolver names it, because the resolver is what read the token:
	// a credential store that keeps the account beside the token has
	// nothing to re-derive here.
	AccountID string
}

// Options configures the transport.
type Options struct {
	// Endpoint is the endpoint's base, e.g.
	// "https://chatgpt.com/backend-api". Empty means DefaultEndpoint.
	Endpoint string
	// Model is the model identifier. A request that names its own wins.
	Model string
	// Credentials resolves the credential a request goes out with.
	//
	// Each attempt calls it until RefreshRejected supplies a credential
	// for the rest of the request. The transport never reads a credential
	// file or an environment variable itself. The
	// consumer that links this package resolves the token and the account,
	// and a test resolves a fixed one.
	//
	// A failure the resolver reports is classified by what it is. A
	// *poo.ProviderError keeps the kind it names, and a retryable kind is
	// retried: the resolver is asked again for the next attempt. That is
	// how a consumer says its token store failed transiently. A resolution
	// the run's own context ended is the run's failure. The transport's
	// Timeout can end the resolution while the run is alive. That
	// resolution did not finish in time, so it is transient too. Any other
	// failure is an authentication failure: the request could not name its
	// account.
	//
	// A nil resolver fails every request with a configuration error.
	Credentials func(ctx context.Context) (Credential, error)
	// RefreshRejected optionally replaces a credential rejected with HTTP
	// 401 token_expired. At most one attempt per request calls it, under
	// that attempt's timeout. It must return a new token for the same account.
	RefreshRejected func(ctx context.Context, rejected Credential) (Credential, error)
	// ModelInfo is the model's info. It names the reasoning control, the
	// tools mode and the attachments the model reads.
	//
	// Its sampling defaults are not sent: the endpoint refuses the
	// temperature and the top-p a Responses request may carry, so the
	// body carries neither.
	ModelInfo core.ModelInfo
	// ToolsMode is how the run asks for tool calls: "native", "auto" or
	// "none". A model info that names a mode wins over this one.
	//
	// The endpoint makes native calls only, so "text" is a
	// configuration error.
	ToolsMode string
	// Reasoning is the reasoning setting: "default", a named level,
	// "off", or a number of thinking tokens. The default sends no
	// reasoning field, and the endpoint's own effort applies. A request
	// that carries its own level wins.
	Reasoning string
	// ReasoningSummary is the summary the endpoint returns with the
	// reasoning: "auto", "concise" or "detailed". Empty means "auto"
	// when the request reasons, and nothing when it does not.
	ReasoningSummary string
	// TextVerbosity is the answer's verbosity: "low", "medium" or
	// "high". Empty means "low".
	TextVerbosity string
	// SessionID is the session a request that names none belongs to.
	//
	// A request's own SessionID wins, because one transport may serve
	// several sessions and each keys the endpoint's prompt cache by its
	// own id. It rides in the session and client-request headers and in
	// the body's prompt-cache key. Empty sends none of them.
	SessionID string
	// Originator is the originator header. Empty means
	// DefaultOriginator.
	Originator string
	// UserAgent is what the client calls itself on the request. A gateway
	// that watches its traffic asks each client to name itself, and a
	// client that says nothing is named by the HTTP library alone. Empty
	// sends none.
	UserAgent string
	// Headers are extra headers, applied last, so a caller can override
	// one the transport set.
	Headers map[string]string
	// HTTPClient is the client to use. Nil means a default client.
	//
	// The transport uses a copy of it, and refuses redirects on that
	// copy whatever the client's own policy. The request carries the
	// conversation and the account, so it goes only to the endpoint the
	// transport was configured with. A change the caller makes to the
	// client after New does not reach the requests.
	HTTPClient *http.Client
	// Timeout bounds a whole request, streaming included. Zero means no
	// extra bound beyond the run's context.
	Timeout time.Duration
	// OnAttempt is called for every attempt that failed, so a consumer can
	// write the attempt to the log.
	//
	// The request's own reporter is the core's channel: it hears the
	// attempts of one request. This one is the consumer's, and it hears the
	// attempts of the transport's own work — a fork's attempts included,
	// where no request carries a reporter.
	OnAttempt func(core.Attempt)
}

// Transport is the ChatGPT Codex Responses transport.
type Transport struct {
	cfg    Options
	http   *http.Client
	policy support.Policy
}

// New returns a transport.
func New(cfg Options) *Transport {
	// The client is the consumer's, so it is copied rather than changed
	// under the consumer's feet. A redirect is refused for every request
	// this transport makes.
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}}
	} else {
		copied := *client
		client = &copied
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return &redirectError{Location: req.URL.String()}
	}
	policy := support.DefaultPolicy().With(cfg.ModelInfo.Retry)
	return &Transport{cfg: cfg, http: client, policy: policy}
}

// Stream starts a request and returns the response stream along with the
// snapshot of the request that was sent.
//
// The snapshot carries the attachments the body was shaped for and the
// session it was sent in. The model info that shaped the request is not part
// of the body, so the snapshot is what says how a fork shapes what it
// appends and which cache key it names.
func (t *Transport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	body, err := t.buildBody(req)
	if err != nil {
		return nil, core.Rendered{}, err
	}
	session := t.sessionID(req.SessionID)
	rendered := core.Rendered{
		API:       core.APIResponses,
		Body:      body,
		Messages:  len(req.Messages),
		Inputs:    responses.ModalitiesOf(t.modelInfo(req)).Inputs(),
		SessionID: session,
		Meta:      transport.RequestMeta(body, "input"),
	}

	var recovery credentialRecovery
	open := func(ctx context.Context) (support.Reader, error) {
		return t.open(ctx, body, session, &recovery)
	}
	report := support.Reporter(t.cfg.OnAttempt, req.OnAttempt)
	reader, attempt, err := support.OpenWithRetry(ctx, t.policy, open, report)
	if err != nil {
		return nil, rendered, err
	}
	return support.NewRetrying(ctx, t.policy, open, report, reader, attempt), rendered, nil
}

// Fork sends a body that is byte-identical to the snapshot, apart from
// the input items appended after the last one and the tool choice, which
// the fork sets to none.
//
// The appended messages are shaped by the attachments the snapshot carries.
// The model info a request was shaped for is not part of the body. The
// snapshot's inputs are therefore what say which attachments the model
// reads, and its session is the cache key the fork names. The output limit
// is the caller's. The endpoint takes none, so the fork does not rewrite
// one.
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
	body, err = responses.WithoutTools(body)
	if err != nil {
		return nil, err
	}
	var recovery credentialRecovery
	open := func(ctx context.Context) (support.Reader, error) {
		return t.open(ctx, body, prev.SessionID, &recovery)
	}
	report := support.Reporter(t.cfg.OnAttempt, nil)
	reader, attempt, err := support.OpenWithRetry(ctx, t.policy, open, report)
	if err != nil {
		return nil, err
	}
	return support.NewRetrying(ctx, t.policy, open, report, reader, attempt), nil
}

// redirectError is the refusal a redirect turns into.
//
// The request carries the conversation and the account, so it goes only
// to the endpoint the transport was configured with. A client's own
// redirect policy does not change that: the transport refuses every
// redirect on the client it uses.
type redirectError struct {
	// Location is where the endpoint pointed the request.
	Location string
}

func (e *redirectError) Error() string {
	return fmt.Sprintf("the endpoint redirected the request to %s; a request carries the conversation and the account, "+
		"so it goes only to the configured endpoint", e.Location)
}

// open resolves the credential, sends a serialized body and returns the
// response stream.
//
// Stream and Fork both go through it, so the credential, the timeout,
// the headers and the error classification mean the same thing for both.
//
// The credential is resolved under the request's own bound, so a token
// store that never answers cannot hold an attempt. The bound ending while
// the run is alive is a resolution that did not finish in time, not the
// run stopping. That is why the parent is kept apart from it.
func (t *Transport) open(ctx context.Context, body []byte, session string, recovery *credentialRecovery) (*responses.Reader, error) {
	// One parse serves both bounds, and open runs once per attempt.
	bound := responses.SilenceBound(body)
	var sent Credential
	reader, err := support.OpenStream(ctx, support.OpenOptions[*responses.Reader]{
		Client:  t.http,
		Timeout: t.cfg.Timeout,
		// A persistent turn can stay silent for the whole deadline, so
		// its bound is the deadline rather than the default.
		ProgressTimeout: bound,
		IdleTimeout:     bound,
		Classify: func(parent, request context.Context, resp *http.Response, err error) error {
			// A redirect is refused with a message that says why: the
			// request carries the conversation and the account, so it goes
			// only to the endpoint the transport was configured with.
			var redirect *redirectError
			if !errors.As(err, &redirect) {
				return support.ClassifyTransportError(parent, request, err)
			}
			failure := &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: redirect.Error(),
			}
			if resp != nil {
				failure.Status = resp.StatusCode
			}
			return failure
		},
		Request: func(requestCtx context.Context) (*http.Request, error) {
			// The credential is resolved under the request's own bound, so
			// a token store that never answers cannot hold an attempt. The
			// caller's context stays apart from that bound, so a resolution
			// the bound ended is told from the run stopping.
			credential, err := recovery.resolve(t, ctx, requestCtx)
			if err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, ResponsesURL(t.cfg.Endpoint), bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			t.setHeaders(req, credential, session)
			sent = credential
			return req, nil
		},
		Build: responses.NewReader,
	})
	var failure *core.ProviderError
	if sent.Token == "" || !errors.As(err, &failure) {
		return reader, err
	}
	if recovery.replacement.Token != "" && (failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden) {
		failure.Kind = core.ProviderKindAuthFailed
		failure.Message = "Codex rejected the replacement credential" + signInAdvice
		if failure.Code != "token_expired" {
			failure.Code = ""
		}
		return nil, failure
	}
	if failure.Status != http.StatusUnauthorized || failure.Code != "token_expired" {
		failure.Message = strings.ReplaceAll(failure.Message, sent.Token, "[redacted]")
		if strings.Contains(failure.Code, sent.Token) {
			failure.Code = ""
		}
		return nil, failure
	}
	expired := expiredCredential("Codex reported an expired access token")
	if t.cfg.RefreshRejected == nil {
		return nil, expired
	}
	recovery.rejected = sent
	return nil, &support.RetryWithCredential{ProviderError: expired}
}

// credentialRecovery belongs to one logical request, including any attempts
// reopened by the stream reader before its first delta.
type credentialRecovery struct {
	rejected    Credential
	replacement Credential
}

func (r *credentialRecovery) resolve(t *Transport, parent, ctx context.Context) (Credential, error) {
	// Ordinary resolution could rotate a short-lived replacement again
	// on a transient retry, or pick up another account's credentials.
	if r.replacement.Token != "" {
		return r.replacement, nil
	}
	if r.rejected.Token == "" {
		return t.credential(parent, ctx)
	}
	credential, err := t.cfg.RefreshRejected(ctx, r.rejected)
	if parent.Err() != nil {
		return Credential{}, parent.Err()
	}
	if err != nil || ctx.Err() != nil {
		return Credential{}, expiredCredential("could not refresh the expired Codex credential")
	}
	if credential.AccountID != r.rejected.AccountID || credential.Token == "" || credential.Token == r.rejected.Token {
		return Credential{}, expiredCredential("no replacement Codex credential for the same account")
	}
	r.replacement = credential
	r.rejected = Credential{}
	return credential, nil
}

// Neither the rejection body nor a resolver error is safe to include in an
// attempt report: either can echo credentials.
const signInAdvice = "; for a read-only or shared credential, refresh it with the tool that owns it; otherwise run poo login codex"

func expiredCredential(reason string) *core.ProviderError {
	return &core.ProviderError{
		Kind: core.ProviderKindAuthFailed, Status: http.StatusUnauthorized, Code: "token_expired",
		Message: reason + signInAdvice,
	}
}

// sessionID returns the session a request names, clamped to the length the
// endpoint takes.
//
// The request's own session wins: the transport may serve several sessions,
// and each of them keys the endpoint's prompt cache by its own id. A request
// that names none falls back to the transport's configuration.
func (t *Transport) sessionID(request string) string {
	if request != "" {
		return clampSessionID(request)
	}
	return clampSessionID(t.cfg.SessionID)
}

// setHeaders sets the headers a Codex request carries.
//
// The transport's own headers are set first and the caller's last, so a
// caller can override one. The credential headers are the transport's, and
// are set after the caller's.
func (t *Transport) setHeaders(req *http.Request, credential Credential, session string) {
	originator := t.cfg.Originator
	if originator == "" {
		originator = DefaultOriginator
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	req.Header.Set("originator", originator)
	if t.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", t.cfg.UserAgent)
	}
	if session != "" {
		req.Header.Set("session-id", session)
		req.Header.Set("x-client-request-id", session)
	}
	for name, value := range t.cfg.Headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Authorization", "Bearer "+credential.Token)
	req.Header.Set("chatgpt-account-id", credential.AccountID)
}

// credential resolves the credential a request goes out with.
//
// A resolver that returns no token names no account, so the request never
// goes out: the credential is what says which account it spends. The two
// contexts are the request's parent and the request's own bound, which a
// failure the resolver reports is read against.
func (t *Transport) credential(parent, ctx context.Context) (Credential, error) {
	if t.cfg.Credentials == nil {
		return Credential{}, support.ConfigErrorf("the Codex transport has no credential resolver")
	}
	credential, err := t.cfg.Credentials(ctx)
	if err != nil {
		return Credential{}, credentialError(parent, ctx, err)
	}
	if credential.Token == "" {
		return Credential{}, &core.ProviderError{
			Kind:    core.ProviderKindAuthFailed,
			Message: "the credential resolver returned no token",
		}
	}
	if credential.AccountID == "" {
		return Credential{}, &core.ProviderError{
			Kind:    core.ProviderKindAuthFailed,
			Message: "the credential resolver named no account, and a Codex request spends the one its token belongs to",
		}
	}
	return credential, nil
}

// credentialError classifies the failure a resolver reported.
//
// The resolver is the one that knows what its failure means, so a
// *poo.ProviderError it returns keeps its kind. The request is retried when
// that kind is retryable, whatever ended at the same time. A resolver that
// reports a terminal failure has traded what cannot be traded twice. What is
// left is read by what it is. A run that is stopping reports its own
// cancellation. The transport's own bound ending while the run is alive is a
// resolution that did not finish in time, which another attempt resolves. A
// resolver whose own wait ended failed transiently. Any other failure means
// the request could not name its account, which is an authentication
// failure.
func credentialError(parent, request context.Context, err error) error {
	var perr *core.ProviderError
	if errors.As(err, &perr) {
		return perr
	}
	if parent != nil && parent.Err() != nil {
		return parent.Err()
	}
	if request != nil && errors.Is(request.Err(), context.DeadlineExceeded) {
		return &core.ProviderError{Kind: core.ProviderKindNetwork, Message: request.Err().Error()}
	}
	if request != nil && request.Err() != nil {
		return request.Err()
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &core.ProviderError{Kind: core.ProviderKindNetwork, Message: err.Error()}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return &core.ProviderError{Kind: core.ProviderKindNetwork, Message: err.Error()}
	}
	return &core.ProviderError{Kind: core.ProviderKindAuthFailed, Message: err.Error()}
}

// ResponsesURL returns the Codex responses URL of an endpoint.
//
// A base URL that already ends in /codex/responses is used as it is, and
// one that ends in /codex gets /responses appended.
func ResponsesURL(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultEndpoint
	}
	switch {
	case strings.HasSuffix(base, "/codex/responses"):
		return base
	case strings.HasSuffix(base, "/codex"):
		return base + "/responses"
	default:
		return base + "/codex/responses"
	}
}

// maxSessionIDLength is the longest session identifier the endpoint takes.
const maxSessionIDLength = 64

// clampSessionID cuts a session identifier to the length the endpoint takes,
// counted in characters rather than bytes.
//
// The identifier names the endpoint's prompt cache, and the endpoint refuses a
// request whose identifier is longer than it accepts. Cutting it keeps the
// request sendable. poo's own session ids are far shorter than the limit, so
// the cut guards an id a consumer supplied.
func clampSessionID(id string) string {
	chars := []rune(id)
	if len(chars) <= maxSessionIDLength {
		return id
	}
	return string(chars[:maxSessionIDLength])
}
