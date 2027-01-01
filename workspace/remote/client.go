package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/protocol"
)

const (
	// cancelRequestTimeout bounds the independent /v1/cancel request.
	cancelRequestTimeout = 5 * time.Second
	// cancelFlushGrace bounds how long the original response is drained
	// after cancellation before its transport is aborted. It covers the
	// process-group teardown's two KillGrace windows plus margin and stays
	// compatible with the session close record budget.
	cancelFlushGrace = 5 * time.Second
	// expectContinueTimeout is how long the HTTP transport waits for a
	// 100 Continue before it tries to read the gated call body; the body
	// itself still refuses to send until the server approves.
	expectContinueTimeout = time.Second
	// continueHandshakeTimeout bounds the pre-body approval deadline from
	// when the gated call body is created, covering connection setup, the
	// transport's Expect wait and its fallback. Expiry refuses approval but
	// does not interrupt a blocked dial, which keeps the dialer's own
	// timeout. Approval retires the deadline, so it never bounds healthy
	// execution.
	continueHandshakeTimeout = 5 * time.Second
)

var (
	errContinueTimeout = errors.New("workspace protocol: timed out waiting for 100 Continue")
	errCallBodyStopped = errors.New("workspace protocol: call body stopped before 100 Continue")
	errCallBodyClosed  = errors.New("workspace protocol: call body closed before 100 Continue")
)

// Client is an authenticated connection to one remote workspace host.
type Client struct {
	name          string
	address       string
	addr          protocol.Address
	credential    string
	credentialEnv string
	info          core.WorkspaceInfo
	httpClient    *http.Client
	cancelGrace   time.Duration
	cancelTimeout time.Duration

	mu     sync.Mutex
	closed bool
	active map[*activeCall]struct{}
}

// activeCall is one in-flight call's transport and cancellation watcher.
type activeCall struct {
	abort     context.CancelFunc
	stopWatch context.CancelFunc
}

const bashToolName = "bash"

// gatedCallBody withholds a tool call body until the server sends 100
// Continue before one pre-body deadline and while the caller and transport
// are still live. A transport that stops waiting for 100 and falls back to
// reading the body still blocks here instead of sending bytes early.
// Approval after the deadline fails closed; approval retires the deadline,
// which never bounds execution.
type gatedCallBody struct {
	body       *bytes.Reader
	caller     context.Context
	transport  context.Context
	stopCh     chan struct{}
	closeCh    chan struct{}
	approvedCh chan struct{}
	timeoutCh  chan struct{}
	deadline   time.Time

	stopOnce  sync.Once
	closeOnce sync.Once
	mu        sync.Mutex
	released  bool
	closed    bool
	stopped   bool
	approved  bool
	timedOut  bool
	timer     *time.Timer
}

func newGatedCallBody(body []byte, caller, transport context.Context, timeout time.Duration) *gatedCallBody {
	b := &gatedCallBody{
		body:       bytes.NewReader(body),
		caller:     caller,
		transport:  transport,
		stopCh:     make(chan struct{}),
		closeCh:    make(chan struct{}),
		approvedCh: make(chan struct{}),
		timeoutCh:  make(chan struct{}),
		deadline:   time.Now().Add(timeout),
	}
	b.timer = time.AfterFunc(timeout, b.expire)
	return b
}

func (b *gatedCallBody) stop() {
	b.stopOnce.Do(func() {
		close(b.stopCh)
		b.mu.Lock()
		b.stopped = true
		b.stopTimerLocked()
		b.mu.Unlock()
	})
}

func (b *gatedCallBody) Close() error {
	b.closeOnce.Do(func() { close(b.closeCh) })
	b.mu.Lock()
	b.closed = true
	b.stopTimerLocked()
	b.mu.Unlock()
	return nil
}

// approve records the server's 100 Continue if it arrived before the
// pre-body deadline, retiring the deadline. A late approval fails closed.
func (b *gatedCallBody) approve() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.approved || b.timedOut || b.released || b.closed || b.stopped {
		return
	}
	if !time.Now().Before(b.deadline) {
		b.timedOut = true
		close(b.timeoutCh)
		return
	}
	b.approved = true
	b.stopTimerLocked()
	close(b.approvedCh)
}

func (b *gatedCallBody) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.approved || b.timedOut || b.released || b.closed || b.stopped {
		return
	}
	b.timedOut = true
	close(b.timeoutCh)
}

func (b *gatedCallBody) Read(p []byte) (int, error) {
	if err := b.wait(); err != nil {
		return 0, err
	}
	return b.body.Read(p)
}

func (b *gatedCallBody) wait() error {
	b.mu.Lock()
	if b.released {
		b.mu.Unlock()
		return nil
	}
	if err := b.refusedLocked(); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.approved {
		b.released = true
		b.stopTimerLocked()
		b.mu.Unlock()
		return nil
	}
	if b.timedOut {
		b.mu.Unlock()
		return errContinueTimeout
	}
	approvedCh, timeoutCh := b.approvedCh, b.timeoutCh
	b.mu.Unlock()

	select {
	case <-approvedCh:
	case <-b.stopCh:
		return errCallBodyStopped
	case <-b.closeCh:
		return errCallBodyClosed
	case <-b.caller.Done():
		return b.caller.Err()
	case <-b.transport.Done():
		return b.transport.Err()
	case <-timeoutCh:
		return errContinueTimeout
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released {
		return nil
	}
	if err := b.refusedLocked(); err != nil {
		return err
	}
	if b.timedOut || !b.approved {
		return errContinueTimeout
	}
	b.released = true
	b.stopTimerLocked()
	return nil
}

func (b *gatedCallBody) refusedLocked() error {
	if b.closed {
		return errCallBodyClosed
	}
	select {
	case <-b.stopCh:
		return errCallBodyStopped
	default:
	}
	if err := b.caller.Err(); err != nil {
		return err
	}
	if err := b.transport.Err(); err != nil {
		return err
	}
	return nil
}

func (b *gatedCallBody) stopTimerLocked() {
	if b.timer != nil {
		b.timer.Stop()
	}
}

// Info returns the handshake's effective root and linked tools.
func (c *Client) Info() core.WorkspaceInfo {
	tools := make([]string, len(c.info.Tools))
	copy(tools, c.info.Tools)
	return core.WorkspaceInfo{Root: c.info.Root, Tools: tools}
}

// Call sends one tool call to the host and returns its result.
func (c *Client) Call(ctx context.Context, req core.WorkspaceRequest) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, c.cancelledError(cancellationCause(ctx))
	}
	callID, err := newCallID()
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	env, err := c.callEnv(req)
	if err != nil {
		return core.ToolResult{}, err
	}
	inputs := make([]string, len(req.Inputs))
	copy(inputs, req.Inputs)
	payload := protocol.CallRequest{
		Version:      protocol.Version,
		CallID:       callID,
		Workspace:    req.Workspace,
		Tool:         req.Tool,
		Arguments:    req.Arguments,
		Path:         req.BindingPath,
		ExpectedRoot: req.Root,
		Policy:       policyFrom(req.Policy),
		Env:          env,
		Settings:     settingsFrom(req.Settings),
		Call: protocol.Call{
			SessionID: req.SessionID,
			RunID:     req.RunID,
			Handle:    req.Handle,
			JobID:     req.JobID,
			Service:   req.Service,
			Inputs:    inputs,
		},
	}
	body, err := protocol.Encode(payload, protocol.MaxRequestBytes)
	if err != nil {
		if errors.Is(err, protocol.ErrTooLarge) {
			return core.ToolResult{}, fmt.Errorf("remote workspace %q: request exceeds the size limit", c.name)
		}
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, c.cancelledError(cancellationCause(ctx))
	}
	transportCtx, transportCancel := context.WithCancel(context.Background())
	watchCtx, watchCancel := context.WithCancel(context.Background())
	active := &activeCall{abort: transportCancel, stopWatch: watchCancel}
	if err := c.registerCall(active); err != nil {
		transportCancel()
		watchCancel()
		return core.ToolResult{}, c.closedError()
	}
	defer c.unregisterCall(active)

	callDone := make(chan struct{})
	callbackDone := make(chan struct{})
	dispatched := false
	var responseStarted atomic.Bool
	var stopWatcher func() bool
	defer func() {
		close(callDone)
		if stopWatcher != nil {
			// Join an already started cancel attempt before retiring its
			// watcher context, so an early Do return does not abort the call's
			// one authenticated cancel POST. If stopping the watcher won while
			// the caller context was already cancelled for a dispatched call,
			// make that same bounded attempt here so asynchronous cancellation
			// propagation cannot suppress it.
			if !stopWatcher() {
				<-callbackDone
			} else if dispatched && ctx.Err() != nil && !c.isClosed() {
				c.cancelRemoteCall(watchCtx, callID, transportCancel, callDone, &responseStarted)
			}
		}
		watchCancel()
	}()

	gated := newGatedCallBody(body, ctx, transportCtx, continueHandshakeTimeout)
	trace := &httptrace.ClientTrace{Got100Continue: gated.approve}
	defer gated.stop()
	httpReq, err := http.NewRequestWithContext(transportCtx, http.MethodPost, endpointURL(c.addr, protocol.RouteCall), nil)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	httpReq = httpReq.WithContext(httptrace.WithClientTrace(transportCtx, trace))
	httpReq.Body = gated
	httpReq.ContentLength = int64(len(body))
	// A side-effecting call is sent once: no replay body and no redirect.
	httpReq.GetBody = nil
	httpReq.Header.Set("Expect", "100-continue")
	httpReq.Header.Set(protocol.HeaderAuthorization, protocol.AuthorizationHeader(c.credential))
	httpReq.Header.Set("Content-Type", protocol.ContentTypeJSON)
	httpReq.Header.Set("Accept", protocol.ContentTypeJSON)
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, c.cancelledError(cancellationCause(ctx))
	}
	// The final check above decides dispatch: only a committed call arms the
	// cancellation watcher, so a rejected call sends no cancel request.
	dispatched = true
	stopWatcher = context.AfterFunc(ctx, func() {
		defer close(callbackDone)
		c.cancelRemoteCall(watchCtx, callID, transportCancel, callDone, &responseStarted)
	})
	resp, err := c.httpClient.Do(httpReq)
	gated.stop()
	if err != nil {
		return core.ToolResult{}, c.transportError(ctx, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		responseStarted.Store(true)
	}
	defer resp.Body.Close()
	data, readErr := readLimited(resp, protocol.MaxResponseBytes)
	if readErr != nil {
		if ctx.Err() != nil {
			return core.ToolResult{}, c.cancelledError(cancellationCause(ctx))
		}
		if c.isClosed() {
			return core.ToolResult{}, c.closedError()
		}
		if errors.Is(readErr, protocol.ErrTooLarge) {
			return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrTooLarge)
		}
		return core.ToolResult{}, mapTransportError(c.name, readErr)
	}
	if ctx.Err() != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if result, ok := c.decodeResult(data); ok {
				return result, c.cancelledError(cancellationCause(ctx))
			}
		}
		return core.ToolResult{}, c.cancelledError(cancellationCause(ctx))
	}
	if c.isClosed() {
		return core.ToolResult{}, c.closedError()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return core.ToolResult{}, responseError(c.name, req.Workspace, req.Tool, resp, data)
	}
	var answer protocol.CallResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	containsCredential, err := resultContainsCredential(answer.Result, c.credential)
	if err != nil || containsCredential {
		return core.ToolResult{}, fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	return resultFrom(answer.Result), nil
}

// decodeResult parses a successful response kept while cancellation raced
// the response, so partial output is returned with the cancellation cause.
func (c *Client) decodeResult(data []byte) (core.ToolResult, bool) {
	var answer protocol.CallResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
		return core.ToolResult{}, false
	}
	containsCredential, err := resultContainsCredential(answer.Result, c.credential)
	if err != nil || containsCredential {
		return core.ToolResult{}, false
	}
	return resultFrom(answer.Result), true
}

func (c *Client) transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return c.cancelledError(cancellationCause(ctx))
	}
	if c.isClosed() {
		return c.closedError()
	}
	if errors.Is(err, errContinueTimeout) {
		return fmt.Errorf("remote workspace %q: %w", c.name, ErrProtocol)
	}
	return mapTransportError(c.name, err)
}

// cancellationCause maps a cancelled context to the model-safe sentinel the
// client reports: a deadline keeps its identity, and any other cancellation
// or caller-supplied cause is reported as an ordinary cancellation.
func cancellationCause(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return context.Canceled
}

func (c *Client) cancelledError(err error) error {
	return fmt.Errorf("remote workspace %q: %w", c.name, err)
}

func (c *Client) closedError() error {
	return fmt.Errorf("remote workspace %q: %w", c.name, ErrClientClosed)
}

func (c *Client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *Client) registerCall(call *activeCall) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClientClosed
	}
	if c.active == nil {
		c.active = make(map[*activeCall]struct{})
	}
	c.active[call] = struct{}{}
	return nil
}

func (c *Client) unregisterCall(call *activeCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.active, call)
}

// cancelRemoteCall sends one authenticated bounded cancel under an
// independent context and keeps the original transport alive for a bounded
// flush grace. An unacknowledged cancel aborts a still-pending request at
// once so a cancelled call can never start afterward; once a successful
// response is in progress its body is drained for the bounded grace even if
// the cancel answers 404.
func (c *Client) cancelRemoteCall(watchCtx context.Context, callID string, abort context.CancelFunc, callDone <-chan struct{}, responseStarted *atomic.Bool) {
	grace := c.cancelGrace
	if grace <= 0 {
		grace = cancelFlushGrace
	}
	timeout := c.cancelTimeout
	if timeout <= 0 {
		timeout = cancelRequestTimeout
	}
	cancelCtx, cancelCancel := context.WithTimeout(watchCtx, timeout)
	defer cancelCancel()
	expired := make(chan struct{})
	timer := time.AfterFunc(grace, func() {
		abort()
		c.httpClient.CloseIdleConnections()
		cancelCancel()
		close(expired)
	})
	stopTimer := func() {
		if !timer.Stop() {
			<-expired
		}
	}
	ack, lateBody := c.sendCancel(cancelCtx, callID)
	if !ack && !responseStarted.Load() {
		abort()
		cancelCancel()
		if lateBody != nil {
			_ = lateBody.Close()
		}
		stopTimer()
		return
	}
	select {
	case <-callDone:
	case <-expired:
	case <-watchCtx.Done():
	}
	stopTimer()
	cancelCancel()
	if lateBody != nil {
		_ = lateBody.Close()
	}
}

// sendCancel sends one cancel request. A non-200 answer returns false and its
// body untouched, so a delayed body cannot hold up aborting the pending call.
func (c *Client) sendCancel(ctx context.Context, callID string) (bool, io.Closer) {
	body, err := protocol.Encode(protocol.CancelRequest{CallID: callID}, protocol.MaxRequestBytes)
	if err != nil {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL(c.addr, protocol.RouteCancel), bytes.NewReader(body))
	if err != nil {
		return false, nil
	}
	req.GetBody = nil
	req.Header.Set(protocol.HeaderAuthorization, protocol.AuthorizationHeader(c.credential))
	req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	req.Header.Set("Accept", protocol.ContentTypeJSON)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, resp.Body
	}
	_, readErr := io.Copy(io.Discard, io.LimitReader(resp.Body, protocol.MaxResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return false, nil
	}
	return true, nil
}

// Close aborts active call transports, refuses later calls, and closes
// idle connections.
func (c *Client) Close() error {
	c.mu.Lock()
	alreadyClosed := c.closed
	c.closed = true
	calls := make([]*activeCall, 0, len(c.active))
	if !alreadyClosed {
		for call := range c.active {
			calls = append(calls, call)
		}
	}
	c.mu.Unlock()
	for _, call := range calls {
		call.stopWatch()
		call.abort()
	}
	c.httpClient.CloseIdleConnections()
	return nil
}

func newCallID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (c *Client) callEnv(req core.WorkspaceRequest) ([]string, error) {
	if req.Tool != bashToolName {
		return []string{}, nil
	}
	env := make([]string, len(req.Env))
	copy(env, req.Env)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == c.credentialEnv || (c.credential != "" && strings.Contains(entry, c.credential)) {
			return nil, fmt.Errorf("remote workspace %q: bash environment must not carry the workspace credential", c.name)
		}
	}
	return env, nil
}

func policyFrom(env core.PrepareEnv) protocol.Policy {
	return protocol.Policy{
		ProtectedPaths:             append([]string{}, env.ProtectedPaths...),
		ReadRoots:                  append([]string{}, env.ReadRoots...),
		RestrictRead:               env.RestrictRead,
		RestrictGrep:               env.RestrictGrep,
		RestrictEdit:               env.RestrictEdit,
		RestrictWrite:              env.RestrictWrite,
		RestrictPatch:              env.RestrictPatch,
		Background:                 env.Background,
		JobsDisabled:               env.JobsDisabled,
		DisableBackgroundShorthand: env.DisableBackgroundShorthand,
		SleepWaitThresholdMS:       env.SleepWaitThreshold.Milliseconds(),
		RunningJobs:                append([]string{}, env.RunningJobs...),
	}
}

func settingsFrom(s core.ToolSettings) protocol.Settings {
	return protocol.Settings{
		BashTimeoutS:        s.BashTimeoutS,
		BashTimeoutNS:       s.BashTimeoutNS,
		ObservationCapChars: s.ObservationCapChars,
		ReadOutputCapChars:  s.ReadOutputCapChars,
	}
}

func resultFrom(r protocol.Result) core.ToolResult {
	out := core.ToolResult{
		Text:       r.Text,
		Structured: r.Structured,
		IsError:    r.IsError,
	}
	if len(r.Attachments) > 0 {
		out.Attachments = make([]core.Attachment, len(r.Attachments))
		for i, a := range r.Attachments {
			out.Attachments[i] = core.Attachment{
				Modality:  core.Modality(a.Modality),
				MediaType: a.MediaType,
				Data:      a.Data,
			}
		}
	}
	return out
}
