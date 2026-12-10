// Package pootest holds poo's exported test helpers.
//
// The helpers are the pieces a consumer's own tests need: a scripted
// chat transport, an in-memory record sink, a stub decider and a scripted
// compactor. They are exported rather than kept in a test file, because a
// consumer that links poo cannot reach an unexported test helper, and a
// consumer that drives a session needs exactly these.
//
// The package imports core, the decide package and the standard library,
// and nothing else.
package pootest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/sdougbrown/poo/core"
)

// ErrScriptExhausted is the error the scripted transport returns when the
// script holds no more responses.
//
// It is a typed error, so a caller can tell an exhausted script from a
// broken one.
var ErrScriptExhausted = errors.New("pootest: the script holds no more responses")

// Call is one tool call the scripted model makes.
type Call struct {
	// Name is the tool the model called.
	Name string `json:"name"`
	// Arguments are the raw JSON arguments.
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// ID is the call's identifier. It is generated when it is empty.
	ID string `json:"id,omitempty"`
}

// Turn is one scripted provider response.
type Turn struct {
	// Text is the assistant's text, if any.
	Text string `json:"text,omitempty"`
	// Thinking is the assistant's reasoning, if any.
	Thinking string `json:"thinking,omitempty"`
	// Calls are the tool calls the model made, in order.
	Calls []Call `json:"calls,omitempty"`
	// Finish is why the provider stopped: "stop", "tool_calls" or
	// "length".
	Finish string `json:"finish,omitempty"`
	// InputTokens and OutputTokens are the token counts the endpoint
	// reported.
	InputTokens  int `json:"input_tokens,omitempty"`
	OutputTokens int `json:"output_tokens,omitempty"`
	// CacheReadTokens is the number of prompt tokens the endpoint
	// served from its cache, when it reported one.
	CacheReadTokens *int `json:"cache_read_tokens,omitempty"`
	// Blocks are the opaque provider blocks the response produced, in
	// the order the transport reports them. The first block is the
	// thinking block's companion, the way a storeless Responses
	// request reports its reasoning.
	Blocks []core.ProviderBlock `json:"blocks,omitempty"`
	// Err is the failure the request returns, when it fails.
	Err error `json:"-"`
	// Fail is the failure the stream reports after its events, so a
	// turn can break part way through. Err fails the request before it
	// opens a stream.
	Fail error `json:"-"`
}

// Script is a recorded provider conversation.
type Script struct {
	// Turns are the provider responses, in order.
	Turns []Turn `json:"turns"`
}

// Transport is a scripted chat transport.
//
// It hands out the scripted responses in order. When the script runs out
// it says so: a transport that repeated the last response would turn a
// one-turn script into an endless loop.
type Transport struct {
	mu sync.Mutex
	// turns are the scripted responses.
	turns []Turn
	// index is the next response to hand out.
	index int
	// requests holds the requests the transport received.
	requests []core.ChatRequest
	// changed is closed by the request that lands, so a wait on the
	// requests ends on the request instead of a poll.
	changed chan struct{}
	// rendered holds the snapshot of each request.
	rendered []core.Rendered
	// forks holds the forks the transport received.
	forks []Fork
	// closed counts the streams a reader has been closed for.
	closed int
	// forkTurns are the responses a fork serves, in order.
	forkTurns []Turn
	// forkIndex is the next forked response to hand out.
	forkIndex int
	// window is the window the native compaction returns.
	window core.ProviderWindow
	// windowErr is the failure the native compaction returns, when it
	// is set.
	windowErr error
	// windowUsage is the accounting the native compaction reports, when
	// it is set.
	windowUsage *core.UsageReport
	// windowBilled reports that the native compaction's failure still
	// reached the endpoint, so the core charges it.
	windowBilled bool
	// compacts counts the native compactions the transport served.
	compacts int
	// native holds the views the native compactions were given.
	native []core.NativeCompaction
	// err is the failure the transport returns when it is set.
	err error
}

// Fork is one fork request the transport received.
type Fork struct {
	// Prev is the snapshot the fork was based on.
	Prev core.Rendered
	// Appended are the messages the fork appended.
	Appended []core.Message
	// MaxTokens is the output limit the fork asked for.
	MaxTokens int
	// JSON reports that the fork asked the endpoint for a JSON reply.
	JSON bool
}

// The transport is the session's own chat transport, and it can compact
// the provider's own state.
var _ core.NativeCompactor = (*Transport)(nil)

// NewTransport returns a transport that serves a script.
func NewTransport(turns ...Turn) *Transport {
	return &Transport{turns: turns}
}

// NewTransportFromScript returns a transport that serves a script.
func NewTransportFromScript(s Script) *Transport {
	return &Transport{turns: s.Turns}
}

// SetError makes every request fail with an error.
func (t *Transport) SetError(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.err = err
}

// SetForkTurns sets the responses a fork serves.
func (t *Transport) SetForkTurns(turns ...Turn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forkTurns = turns
}

// SetWindow sets the window the native compaction returns.
//
// The transport is the session's own transport, so a window it returns
// is a window the core accepts.
func (t *Transport) SetWindow(w core.ProviderWindow) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.window = w
}

// SetWindowError makes the native compaction fail.
func (t *Transport) SetWindowError(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.windowErr = err
}

// SetWindowBilled makes a failed native compaction report that the endpoint
// answered its request.
//
// A failure that never reached the endpoint leaves it unset, which is what the
// transport does by default: the core charges such a request nothing.
func (t *Transport) SetWindowBilled(billed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.windowBilled = billed
}

// SetWindowUsage sets the accounting the native compaction reports.
//
// A transport that reports none leaves it unset, so the core charges
// the estimate a side request gets.
func (t *Transport) SetWindowUsage(usage *core.UsageReport) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.windowUsage = usage
}

// NativeCompactions returns what the transport's native compactions were
// given, in order.
func (t *Transport) NativeCompactions() []core.NativeCompaction {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]core.NativeCompaction(nil), t.native...)
}

// Compactions returns how many native compactions the transport served.
func (t *Transport) Compactions() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.compacts
}

// Compact returns the window the transport was scripted with.
//
// A provider window is the provider's own compacted state, so it can only
// come from the session's own transport. The transport records what it was
// given, so a test can assert the view the run has. The result carries the
// usage the test scripted, and none when it scripted none. A scripted failure
// reports the usage too, and whether the request was billed, so the core's
// accounting of a failed compaction is reachable here.
func (t *Transport) Compact(ctx context.Context, in core.NativeCompaction) (core.NativeCompactionResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.compacts++
	t.native = append(t.native, in)
	if t.windowErr != nil {
		return core.NativeCompactionResult{Billed: t.windowBilled, Usage: t.windowUsage}, t.windowErr
	}
	if len(t.window.Items) == 0 {
		return core.NativeCompactionResult{}, errors.New("pootest: the transport has no window")
	}
	return core.NativeCompactionResult{Window: t.window, Usage: t.windowUsage, Billed: true}, nil
}

// Requests returns the requests the transport received, in order.
//
// The requests are copies: a test that changes what it got back does not
// change what the transport recorded.
func (t *Transport) Requests() []core.ChatRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]core.ChatRequest, 0, len(t.requests))
	for _, r := range t.requests {
		out = append(out, copyRequest(r))
	}
	return out
}

// WaitRequests blocks until the transport holds at least n requests,
// or the context ends.
func (t *Transport) WaitRequests(ctx context.Context, n int) error {
	for {
		t.mu.Lock()
		if t.changed == nil {
			t.changed = make(chan struct{})
		}
		changed := t.changed
		have := len(t.requests)
		t.mu.Unlock()
		if have >= n {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Rendered returns the snapshots of the requests, in order.
func (t *Transport) Rendered() []core.Rendered {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]core.Rendered, 0, len(t.rendered))
	for _, r := range t.rendered {
		out = append(out, copyRendered(r))
	}
	return out
}

// copyRequest copies a request and the messages under it.
//
// The copy is deep (the messages go through poo.CloneMessages), so a
// test that changes what it got back does not change what the transport
// recorded.
func copyRequest(req core.ChatRequest) core.ChatRequest {
	out := req
	out.Messages = core.CloneMessages(req.Messages)
	if req.Tools != nil {
		out.Tools = make([]core.ToolSpec, len(req.Tools))
		for i, s := range req.Tools {
			out.Tools[i] = s
			if s.Schema != nil {
				out.Tools[i].Schema = append([]byte(nil), s.Schema...)
			}
		}
	}
	return out
}

// copyRendered copies a snapshot and its body.
func copyRendered(r core.Rendered) core.Rendered {
	out := r
	if r.Body != nil {
		out.Body = append([]byte(nil), r.Body...)
	}
	return out
}

// Forks returns the fork requests the transport received, in order.
func (t *Transport) Forks() []Fork {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Fork, 0, len(t.forks))
	for _, f := range t.forks {
		out = append(out, Fork{
			Prev:      copyRendered(f.Prev),
			Appended:  core.CloneMessages(f.Appended),
			MaxTokens: f.MaxTokens,
			JSON:      f.JSON,
		})
	}
	return out
}

// Stream serves the next scripted response.
func (t *Transport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.requests = append(t.requests, copyRequest(req))
	if t.changed == nil {
		t.changed = make(chan struct{})
	}
	close(t.changed)
	t.changed = make(chan struct{})
	rendered := core.Rendered{
		API:       core.APIChatCompletions,
		Body:      renderBody(req),
		Messages:  len(req.Messages),
		MaxTokens: req.MaxTokens,
	}
	t.rendered = append(t.rendered, copyRendered(rendered))

	if t.err != nil {
		return nil, rendered, t.err
	}
	if len(t.turns) == 0 {
		return nil, rendered, errors.New("pootest: the script holds no response")
	}
	if t.index >= len(t.turns) {
		return nil, rendered, ErrScriptExhausted
	}
	turn := t.turns[t.index]
	t.index++

	if turn.Err != nil {
		return nil, rendered, turn.Err
	}
	return newReader(t, turn, t.index-1), rendered, nil
}

// Fork serves the next forked response.
//
// The fork's snapshot is recorded, so a test can assert that the forked
// request carried the prefix it was supposed to.
func (t *Transport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.forks = append(t.forks, Fork{
		Prev:      copyRendered(prev),
		Appended:  core.CloneMessages(appended),
		MaxTokens: maxTokens,
		JSON:      opts.JSON,
	})
	if t.err != nil {
		return nil, t.err
	}
	if len(t.forkTurns) == 0 {
		return nil, ErrScriptExhausted
	}
	if t.forkIndex >= len(t.forkTurns) {
		return nil, ErrScriptExhausted
	}
	turn := t.forkTurns[t.forkIndex]
	t.forkIndex++
	// A turn that fails fails the fork the way the main script's does:
	// the request errors before a stream opens.
	if turn.Err != nil {
		return nil, turn.Err
	}
	return newReader(t, turn, t.forkIndex-1), nil
}

// renderBody renders a request into a body, so the snapshot holds
// something a test can look at.
//
// The body is not the provider's own JSON: the scripted transport has no
// wire shape of its own. It is a stable rendering of the request, so two
// requests that differ differ in their bodies. Every block kind is
// rendered, so a body that holds a tool call or thinking is not the same
// body as one that holds only text.
func renderBody(req core.ChatRequest) []byte {
	type block struct {
		Kind       string              `json:"kind"`
		Text       string              `json:"text,omitempty"`
		ToolCallID string              `json:"tool_call_id,omitempty"`
		Name       string              `json:"name,omitempty"`
		Arguments  string              `json:"arguments,omitempty"`
		IsError    bool                `json:"is_error,omitempty"`
		Provider   *core.ProviderBlock `json:"provider,omitempty"`
	}
	type message struct {
		Role    string  `json:"role"`
		Content string  `json:"content"`
		Blocks  []block `json:"blocks,omitempty"`
	}
	out := struct {
		Model     string    `json:"model"`
		Messages  []message `json:"messages"`
		MaxTokens int       `json:"max_tokens"`
	}{
		Model:     req.Model,
		MaxTokens: req.MaxTokens,
	}
	for _, m := range req.Messages {
		msg := message{Role: string(m.Role), Content: m.Text()}
		for _, c := range m.Content {
			switch c.Kind {
			case core.ContentText:
				continue
			case core.ContentToolCall, core.ContentToolResult:
				msg.Blocks = append(msg.Blocks, block{
					Kind:       string(c.Kind),
					Text:       c.Text,
					ToolCallID: c.ToolCallID,
					Name:       c.Name,
					Arguments:  string(c.Arguments),
					IsError:    c.IsError,
					Provider:   c.Provider,
				})
			default:
				msg.Blocks = append(msg.Blocks, block{
					Kind:     string(c.Kind),
					Text:     c.Text,
					Provider: c.Provider,
				})
			}
		}
		out.Messages = append(out.Messages, msg)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}

// reader is the read side of one scripted response.
type reader struct {
	// t is the transport the reader belongs to, so a Close is visible
	// to tests. It is nil for a zero reader.
	t    *Transport
	turn Turn
	// index is the turn's number in the script.
	index int
	// stage is what the reader hands out next.
	stage int
	// callIndex numbers the calls within the turn.
	callIndex int
	// callCount is how many calls the turn held before the reader
	// started handing them out. The reader drains the calls as it goes,
	// so the count is what says whether the turn asked for any.
	callCount int
	// failed reports that the reader already gave its failure out.
	failed bool
}

// newReader returns a reader for a scripted turn.
func newReader(t *Transport, turn Turn, index int) *reader {
	return &reader{t: t, turn: turn, index: index, callCount: len(turn.Calls)}
}

// ClosedStreams reports how many of the transport's readers a caller
// has closed, so a test can wait for a stream to be done.
func (t *Transport) ClosedStreams() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// Next returns the next piece of the scripted response.
func (r *reader) Next() (core.StreamItem, error) {
	for {
		switch r.stage {
		case 0:
			r.stage++
			if r.turn.Thinking != "" {
				return core.StreamItem{Kind: "delta", Delta: &core.Delta{Kind: "thinking", Text: r.turn.Thinking}}, nil
			}
		case 1:
			r.stage++
			if r.turn.Text != "" {
				return core.StreamItem{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: r.turn.Text}}, nil
			}
		case 2:
			if len(r.turn.Calls) == 0 {
				r.stage++
				continue
			}
			call := r.turn.Calls[0]
			r.turn.Calls = r.turn.Calls[1:]
			r.callIndex++
			id := call.ID
			if id == "" {
				id = fmt.Sprintf("pootest_%d_%d", r.index, r.callIndex)
			}
			return core.StreamItem{
				Kind: "tool_call",
				ToolCall: &core.ToolCallDelta{
					Index:     r.callIndex - 1,
					ID:        id,
					Name:      call.Name,
					Arguments: call.Arguments,
					Complete:  true,
				},
			}, nil
		case 3:
			r.stage++
			finish := r.turn.Finish
			if finish == "" {
				// A turn that asked for tool calls finishes as a tool
				// call, the way a real provider reports it. The count
				// is the turn's own, because the reader has already
				// drained the calls it holds.
				if r.callCount > 0 {
					finish = "tool_calls"
				} else {
					finish = "stop"
				}
			}
			return core.StreamItem{Kind: "finish", FinishReason: core.FinishReason(finish)}, nil
		case 4:
			r.stage++
			if r.turn.InputTokens == 0 && r.turn.OutputTokens == 0 {
				// A turn with no token counts reports no usage, so a
				// replay writes no zero-token usage record.
				continue
			}
			return core.StreamItem{
				Kind: "usage",
				Usage: &core.UsageReport{
					InputTokens:     r.turn.InputTokens,
					OutputTokens:    r.turn.OutputTokens,
					CacheReadTokens: r.turn.CacheReadTokens,
				},
			}, nil
		default:
			if r.turn.Fail != nil && !r.failed {
				r.failed = true
				return core.StreamItem{}, r.turn.Fail
			}
			return core.StreamItem{}, io.EOF
		}
	}
}

// ReportProviderBlocks returns the blocks the turn scripted.
//
// A turn with none reports none, so a test that does not script blocks
// reads the same as a transport that produces none.
func (r *reader) ReportProviderBlocks() []core.ProviderBlock {
	if len(r.turn.Blocks) == 0 {
		return nil
	}
	return append([]core.ProviderBlock(nil), r.turn.Blocks...)
}

// Close releases the response.
func (r *reader) Close() error {
	if r.t != nil {
		r.t.mu.Lock()
		r.t.closed++
		r.t.mu.Unlock()
	}
	return nil
}
