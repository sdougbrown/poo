package anthropic

import (
	"context"
	"encoding/json"
	"io"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// maxToolArguments bounds the arguments one tool call accumulates.
//
// A stream that never ends its block, or ends it after a boundless run of
// fragments, is a stream a hostile endpoint can hold open and fill; the
// bound is what the request refuses rather than a limit a model hits.
const maxToolArguments = 4 << 20

// streamEvent is the wire shape of one SSE data payload.
type streamEvent struct {
	Type string `json:"type"`

	// Message is the message a stream opens with.
	Message *struct {
		Usage *Usage `json:"usage"`
	} `json:"message"`
	// Usage is the accounting the closing events report.
	Usage *Usage `json:"usage"`
	// Delta is the delta of a content block's piece, and of the message's
	// own close: the same field carries both, told apart by the event's
	// type.
	Delta *struct {
		// StopReason is why the message ended, in the delta that closes
		// it.
		StopReason string `json:"stop_reason"`
		// Type is the kind of a block delta.
		Type string `json:"type"`
		// Text is a text delta.
		Text string `json:"text"`
		// Thinking is a thinking delta.
		Thinking string `json:"thinking"`
		// Signature is the signature of a thinking block, complete in the
		// delta that carries it.
		Signature string `json:"signature"`
		// PartialJSON is a piece of a tool use's arguments.
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`

	// Index is the block the event belongs to.
	Index int `json:"index"`
	// ContentBlock is the block a stream opens.
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`

	// Error is a failure the stream reports mid-flight.
	Error *support.ErrorBody `json:"error"`
}

// Usage is the accounting a stream reports.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// Reader reads a Messages SSE answer.
type Reader struct {
	// closer releases the response and the request's bound.
	closer support.Closer
	frames *support.Frames
	// ctx is the request's context. A stream that ends because the context
	// ended reports the context's error, not a network failure.
	ctx context.Context
	// parent is the context the transport's own timeout was applied to.
	parent context.Context
	// pending holds events the reader has decoded but not yet returned.
	pending []poo.StreamItem
	// done reports that the stream is finished.
	done bool
	// err holds the failure that ended the stream.
	err error
	// ttft is the time to the first streamed token.
	ttft support.TTFT
	// usage holds the usage report, so a stream that fails before its last
	// event arrives can still report what it knows.
	usage *poo.UsageReport
	// usageSent reports that the usage report has been produced.
	usageSent bool
	// calls holds the tool calls the blocks have made so far, by the index
	// of the block that carries them, so the arguments a call accumulates
	// stay with the call they belong to.
	calls map[int]*poo.ToolCallDelta
	// signature holds the first thinking signature the response carried.
	//
	// The core attaches one signature to the one thinking block it keeps,
	// so the first is the one the next request carries back. A later
	// signature has no block of its own to ride, and reporting it as
	// required data would end the session on the next turn.
	signature string
	// started reports that the first read armed the watchdog.
	started bool
	// progress is the no-content watchdog: a timer that resets on every
	// event but a ping, and aborts the stream when none arrives within the
	// bound, even while keep-alive bytes keep the wire warm. A disabled
	// watchdog is nil, and every call on it is a no-op.
	progress *support.Watchdog
}

// NewReader returns a reader over the answer a request opened.
func NewReader(stream support.Stream) *Reader {
	reader := &Reader{
		closer: support.Closer{Body: stream.Body, Cancel: stream.Cancel},
		frames: support.NewFrames(support.SSEScanner(stream.Reader)),
		ctx:    stream.Context,
		parent: stream.Parent,
		ttft:   stream.TTFT,
		calls:  map[int]*poo.ToolCallDelta{},
	}
	reader.progress = support.NewWatchdog(reader.closer.Close, support.ResolveProgressTimeout(stream.ProgressTimeout))
	return reader
}

// Next returns the next event.
func (r *Reader) Next() (poo.StreamItem, error) {
	if len(r.pending) > 0 {
		ev := r.pending[0]
		r.pending = r.pending[1:]
		return ev, nil
	}
	if r.done {
		if r.err != nil {
			return poo.StreamItem{}, r.err
		}
		return poo.StreamItem{}, io.EOF
	}
	if !r.started {
		// The first read arms the watchdog, so a stream that never produces
		// meaningful content fails within the bound. Later calls do not
		// reset it: only meaningful events do, so an acknowledgement the
		// consumer drains cannot re-arm it.
		r.started = true
		r.progress.Reset()
	}

	for {
		payload, err := r.frames.Next()
		if err != nil {
			// The parent's cancellation, the endpoint's named end, and the
			// watchdog's failure settle in the order the shared rule fixes;
			// a nil result is the stream's ordinary end.
			if failure := support.ReadFailure(r.parent, r.ctx, r.ttft.Arrived(), r.done, err, r.progress.Failure()); failure != nil {
				return r.fail(failure)
			}
			r.done = true
			r.progress.Disarm()
			return r.close()
		}
		if err := r.dispatch(payload); err != nil {
			return r.fail(err)
		}
		if ev, ok := support.Take(&r.pending); ok {
			return ev, nil
		}
		// The message's own end stops the read, even when it carried no
		// event of its own: a wire the gateway holds open after the message
		// ended has nothing left to say, and going back to it would hang.
		if r.done {
			r.progress.Disarm()
			return r.close()
		}
	}
}

// dispatch turns one event payload into the events it carries.
//
// An event whose payload does not parse is skipped, because an event the
// reader cannot read is not worth failing the run over.
func (r *Reader) dispatch(payload []byte) error {
	var event streamEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return nil
	}
	if meaningfulAnthropicEvent(event) {
		r.progress.Reset()
	}
	switch event.Type {
	case "error":
		if event.Error == nil {
			return nil
		}
		r.done = true
		err := r.providerError(event.Error)
		r.err = err
		return err
	case "message_start":
		if event.Message != nil && event.Message.Usage != nil {
			r.recordUsage(event.Message.Usage)
		}
	case "content_block_start":
		if event.ContentBlock == nil {
			return nil
		}
		switch event.ContentBlock.Type {
		case "tool_use":
			r.ttft.Mark()
			call := &poo.ToolCallDelta{
				Index: event.Index,
				ID:    event.ContentBlock.ID,
				Name:  event.ContentBlock.Name,
				// The endpoint sent the call in its own block.
				Origin: poo.CallOriginWire,
			}
			r.calls[event.Index] = call
			// The event carries a copy, not the call itself: the call is
			// the one the fragments accumulate into, and an event that
			// shares it would change as the block goes on.
			out := *call
			r.pending = append(r.pending, poo.StreamItem{Kind: "tool_call", ToolCall: &out})
		}
	case "content_block_delta":
		if event.Delta == nil {
			return nil
		}
		switch event.Delta.Type {
		case "text_delta":
			if event.Delta.Text != "" {
				r.ttft.Mark()
				r.pending = append(r.pending, poo.StreamItem{
					Kind:  "delta",
					Delta: &poo.Delta{Kind: "text", Text: event.Delta.Text},
				})
			}
		case "thinking_delta":
			if event.Delta.Thinking != "" {
				r.ttft.Mark()
				r.pending = append(r.pending, poo.StreamItem{
					Kind:  "delta",
					Delta: &poo.Delta{Kind: "thinking", Text: event.Delta.Thinking},
				})
			}
		case "signature_delta":
			if event.Delta.Signature != "" && r.signature == "" {
				r.signature = event.Delta.Signature
			}
		case "input_json_delta":
			call, ok := r.calls[event.Index]
			if !ok || event.Delta.PartialJSON == "" {
				return nil
			}
			r.ttft.Mark()
			call.Arguments = append(call.Arguments, event.Delta.PartialJSON...)
			if len(call.Arguments) > maxToolArguments {
				return &poo.ProviderError{
					Kind:    poo.ProviderKindServer,
					Message: "the tool arguments a block accumulated exceed the bound a request accepts",
				}
			}
			// Only the part the core has not seen is emitted, because the
			// core assembles a call by appending its fragments.
			out := *call
			out.Arguments = []byte(event.Delta.PartialJSON)
			out.Complete = support.IsCompleteJSON(string(call.Arguments))
			r.pending = append(r.pending, poo.StreamItem{Kind: "tool_call", ToolCall: &out})
		}
	case "content_block_stop":
		if call, ok := r.calls[event.Index]; ok && !call.Complete {
			// The block ended. What it accumulated is whole now, and the
			// core has already seen every fragment of it.
			call.Complete = true
			out := *call
			out.Arguments = nil
			out.Complete = true
			r.pending = append(r.pending, poo.StreamItem{Kind: "tool_call", ToolCall: &out})
		}
	case "message_delta":
		if event.Usage != nil {
			r.recordUsage(event.Usage)
		}
		if event.Delta != nil && event.Delta.StopReason != "" {
			r.pending = append(r.pending, poo.StreamItem{
				Kind:         "finish",
				FinishReason: finish(event.Delta.StopReason),
			})
		}
	case "message_stop":
		r.done = true
	case "ping":
	}
	return nil
}

// meaningfulAnthropicEvent reports whether an event means the model is
// producing: a block that opens with a tool call's data, a delta that
// carries text, thinking, a signature, or a tool call's arguments, or the
// stop reason that ends the message. The lifecycle acknowledgements around
// them — pings, message_start, block opens without data, block stops,
// usage-only deltas — do not count, because an endpoint that replays them
// while the model produces nothing would keep a warm but silent wire, and
// that is the wire the watchdog exists to catch. Usage is accounting, not
// production: the input count arrives in the opening ack, so counting it
// would make the ack itself progress.
func meaningfulAnthropicEvent(event streamEvent) bool {
	switch event.Type {
	case "content_block_start":
		return event.ContentBlock != nil && event.ContentBlock.Type == "tool_use"
	case "content_block_delta":
		if event.Delta == nil {
			return false
		}
		switch event.Delta.Type {
		case "text_delta":
			return event.Delta.Text != ""
		case "thinking_delta":
			return event.Delta.Thinking != ""
		case "signature_delta":
			return event.Delta.Signature != ""
		case "input_json_delta":
			return event.Delta.PartialJSON != ""
		}
		return false
	case "message_delta":
		return event.Delta != nil && event.Delta.StopReason != ""
	}
	return false
}

// finish maps the API's stop reason to the reason the core names.
func finish(reason string) poo.FinishReason {
	switch reason {
	case "max_tokens":
		return poo.FinishLength
	case "tool_use":
		return poo.FinishToolCalls
	default:
		return poo.FinishStop
	}
}

// recordUsage folds a usage report into the one the reader holds.
//
// The report opens with the input the request cost and closes with the
// output the answer cost, so each report fills in what it carries. The
// input the API reports leaves out the tokens its prompt cache served,
// and the run charges the whole prompt, so the cached counts fold in.
func (r *Reader) recordUsage(u *Usage) {
	if r.usage == nil {
		r.usage = &poo.UsageReport{}
	}
	if u.InputTokens > 0 {
		r.usage.InputTokens = u.InputTokens
	}
	if u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
		cached := u.CacheReadInputTokens + u.CacheCreationInputTokens
		r.usage.InputTokens += cached
		read := u.CacheReadInputTokens
		r.usage.CacheReadTokens = &read
	}
	if u.OutputTokens > 0 {
		r.usage.OutputTokens = u.OutputTokens
	}
}

// close ends the stream and returns the events that close it.
//
// The usage report is produced, so every request has one, and the signatures
// the thinking blocks carried are the provider blocks the response produced.
func (r *Reader) close() (poo.StreamItem, error) {
	r.pending = r.appendUsage(r.pending)
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	if r.err != nil {
		return poo.StreamItem{}, r.err
	}
	return poo.StreamItem{}, io.EOF
}

// fail ends the stream with a failure.
//
// The usage report follows the failure, so a consumer sees the request's
// accounting even when the stream broke. The failure itself is returned by
// the next call.
func (r *Reader) fail(err error) (poo.StreamItem, error) {
	r.done = true
	r.progress.Disarm()
	r.err = err
	r.pending = r.appendUsage(r.pending)
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	return poo.StreamItem{}, err
}

// appendUsage adds the usage report to a list of events.
func (r *Reader) appendUsage(evs []poo.StreamItem) []poo.StreamItem {
	if r.usageSent {
		return evs
	}
	if r.usage == nil {
		r.usage = &poo.UsageReport{}
	}
	r.usage.TTFTMS = r.ttft.MS()
	r.usageSent = true
	return append(evs, poo.StreamItem{Kind: "usage", Usage: r.usage})
}

// ReportUsage returns the usage report the reader holds.
//
// A stream that failed before its last event arrived still produced tokens,
// so the reader reports what it knows.
func (r *Reader) ReportUsage() *poo.UsageReport {
	return r.usage
}

// ReportProviderBlocks returns the thinking signature the response carried.
//
// A signature belongs to the request that follows: the API checks a returned
// thinking block against the one it signed, so the block is required, and
// the harness carries it beside the thinking it signed. The first signature
// is the one reported, because the core keeps one thinking block and
// attaches one companion to it.
func (r *Reader) ReportProviderBlocks() []poo.ProviderBlock {
	if r.signature == "" {
		return nil
	}
	encoded, err := json.Marshal(r.signature)
	if err != nil {
		return nil
	}
	return []poo.ProviderBlock{{
		API:      poo.APIAnthropicMessages,
		Type:     "thinking_signature",
		Data:     encoded,
		Required: true,
	}}
}

// providerError turns an error event into a provider error.
//
// The event carries no status, so its class comes from the type and the
// message, and the server's own failure is the default.
func (r *Reader) providerError(body *support.ErrorBody) error {
	code := support.CodeString(body.Code)
	message := body.Message
	if message == "" {
		message = "the endpoint returned an error"
	}
	return support.NewProviderError(0, code, body.Type, message, poo.ProviderKindServer)
}

// Close releases the response and stops the watchdog.
func (r *Reader) Close() error {
	r.progress.Disarm()
	return r.closer.Close()
}
