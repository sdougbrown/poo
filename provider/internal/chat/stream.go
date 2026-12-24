package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// streamChunk is the wire shape of one SSE data payload.
type streamChunk struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role string `json:"role"`
			// Content is the text delta.
			Content string `json:"content"`
			// ReasoningContent is the thinking delta, on the servers that
			// send it.
			ReasoningContent string `json:"reasoning_content"`
			// Reasoning is the thinking delta under its other name.
			Reasoning string `json:"reasoning"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		Message *struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
		// PromptTokensDetails carries the cache-read count, when the
		// endpoint reports it.
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		// PromptCacheHitTokens is the cache-read count the official
		// DeepSeek API reports at the usage's top level, in its own
		// words. An endpoint that speaks the details object above leaves
		// it absent.
		PromptCacheHitTokens *int `json:"prompt_cache_hit_tokens"`
	} `json:"usage"`
	Error *support.ErrorBody `json:"error"`
}

// ReaderOptions configures a reader.
type ReaderOptions struct {
	// Filters are the text filters the transport composed, in order. The
	// parser is the last of them, so it reads the text the others passed
	// on.
	Filters []TextFilter
	// DeferParsed reports that the calls the model writes as text wait for
	// a native call that would win over them.
	DeferParsed bool
	// DropReasoning reports that the server's reasoning is an opaque blob
	// rather than text: it cannot be read as the model's thinking, and the
	// wire has no field to carry it back, so the reader leaves it out.
	DropReasoning bool
	// InputCeiling is the largest prompt count a usage report may name.
	// A report above it is impossible and is left out, so a consumer
	// falls back to its own estimate instead of trusting a count the
	// request cannot hold. Zero means the reader holds the endpoint to
	// no ceiling: the report is taken as it comes.
	InputCeiling int
}

// Reader reads a Chat Completions SSE answer.
type Reader struct {
	// closer releases the response and the request's bound.
	closer support.Closer
	frames *support.Frames
	// filters are the text filters the transport composed, in order. The
	// parser is the last of them, so it reads the text the others passed
	// on.
	filters []TextFilter
	// ctx is the request's context. A stream that ends because the
	// context ended reports the context's error, not a network failure.
	ctx context.Context
	// parent is the context the transport's own timeout was applied to.
	// A stream that the run's context ended reports the parent's error;
	// a stream that the transport's timeout ended is a network failure.
	parent context.Context
	// pending holds events the reader has decoded but not yet returned.
	pending []core.StreamItem
	// done reports that the stream is finished.
	done bool
	// err holds the failure that ended the stream.
	err error
	// ttft is the time to the first streamed token.
	ttft support.TTFT
	// usageSent reports that the usage report has been produced.
	usageSent bool
	// usage holds the usage report, so a stream that fails before its
	// usage chunk arrives can still report what it knows.
	usage *core.UsageReport
	// sawToolCall reports that the response carried a tool call.
	sawToolCall bool
	// deferParsed reports that the calls the model writes as text wait
	// for a native call that would win over them.
	deferParsed bool
	// deferred holds the calls the model wrote as text, waiting to see
	// whether the response carries a native call.
	deferred []core.StreamItem
	// dropReasoning reports that the server's reasoning is not the model's
	// thinking and is left out of the answer.
	dropReasoning bool
	// sawReasoning and sawReasoningContent report which fields the
	// thinking arrived in.
	sawReasoning        bool
	sawReasoningContent bool
	// inputCeiling is the largest prompt count a usage report may name.
	// Zero means no ceiling.
	inputCeiling int
	// progress restarts the stream's progress bound.
	progress support.Progress
}

// NewReader returns a reader over the answer a request opened.
func NewReader(stream support.Stream, opts ReaderOptions) *Reader {
	return &Reader{
		closer:        support.Closer{Body: stream.Body, Cancel: stream.Cancel},
		frames:        support.NewFrames(support.SSEScanner(stream.Reader)),
		filters:       opts.Filters,
		deferParsed:   opts.DeferParsed,
		dropReasoning: opts.DropReasoning,
		inputCeiling:  opts.InputCeiling,
		ctx:           stream.Context,
		parent:        stream.Parent,
		ttft:          stream.TTFT,
		progress:      stream.Progress,
	}
}

// init makes the scanner when the reader was built without one.
func (r *Reader) init() {
	if r.frames == nil {
		r.frames = support.NewFrames(support.SSEScanner(r.closer.Body))
	}
}

// Next returns the next event.
func (r *Reader) Next() (core.StreamItem, error) {
	r.init()

	if len(r.pending) > 0 {
		ev := r.pending[0]
		r.pending = r.pending[1:]
		return ev, nil
	}
	if r.done {
		if r.err != nil {
			return core.StreamItem{}, r.err
		}
		return core.StreamItem{}, io.EOF
	}

	for {
		payload, err := r.frames.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.done = true
				// The stream ended. Whatever the parser still holds is
				// flushed, so a text-mode tool call that arrived without a
				// trailing newline is not lost.
				return r.close()
			}
			return r.fail(support.ContextError(r.parent, r.ctx, r.ttft.Arrived(), err))
		}
		if err := r.dispatch(payload); err != nil {
			return r.fail(err)
		}
		if ev, ok := support.Take(&r.pending); ok {
			return ev, nil
		}
	}
}

// dispatch turns the event the reader has collected into events.
//
// The events are queued, so they leave the reader in the order the
// endpoint sent them. An event whose payload does not parse is skipped,
// because a chunk the reader cannot read is not worth failing the run over.
func (r *Reader) dispatch(payload []byte) error {
	var chunk streamChunk
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		return nil
	}
	// A keep-alive is an SSE comment, which never becomes a payload, so
	// every chunk is the endpoint's own.
	r.progress.Mark()
	if chunk.Error != nil {
		r.done = true
		err := r.providerError(chunk.Error)
		r.err = err
		return err
	}

	events, err := r.events(chunk)
	if err != nil {
		r.done = true
		r.err = err
		return err
	}
	r.pending = append(r.pending, events...)
	return nil
}

// close ends the stream and returns the events that close it.
//
// The parser is flushed, so a text-mode tool call that arrived without a
// trailing newline is not lost, and the usage report is produced, so every
// request has one.
func (r *Reader) close() (core.StreamItem, error) {
	// The calls the model wrote as text wait for a native call that
	// would win over them. The endpoint sent one, so the calls the
	// model wrote are not the ones it made.
	flushed := flushFilters(r.filters)
	if r.sawToolCall {
		flushed = withoutToolCalls(flushed)
	} else {
		r.pending = append(r.pending, r.deferred...)
	}
	r.deferred = nil
	r.pending = append(r.pending, flushed...)
	r.pending = r.appendUsage(r.pending)
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	if r.err != nil {
		return core.StreamItem{}, r.err
	}
	return core.StreamItem{}, io.EOF
}

// withoutToolCalls drops the tool call events from a list of events.
//
// The endpoint sent a call of its own, so a call the model wrote as
// text is not one the model made.
func withoutToolCalls(events []core.StreamItem) []core.StreamItem {
	out := make([]core.StreamItem, 0, len(events))
	for _, ev := range events {
		if ev.Kind == "tool_call" {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// fail ends the stream with a failure.
//
// The usage report follows the failure, so a consumer sees the request's
// accounting even when the stream broke. The failure itself is returned by the
// next call.
func (r *Reader) fail(err error) (core.StreamItem, error) {
	r.done = true
	r.err = err
	r.pending = r.appendUsage(r.pending)
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	return core.StreamItem{}, err
}

// ReportUsage returns the usage report the reader holds.
//
// A stream that failed before its usage chunk arrived still produced
// tokens, so the reader reports what it knows.
func (r *Reader) ReportUsage() *core.UsageReport {
	return r.usage
}

// reasoningBlock is the type of the companion on a thinking block that
// arrived as `reasoning`, and so goes back under that name.
const reasoningBlock = "reasoning"

// ReportProviderBlocks records that the server names its thinking
// `reasoning`. A server reads the name it writes: Ollama ignores
// `reasoning_content` on a request. A response that used
// `reasoning_content` at all reports nothing, which is the default.
func (r *Reader) ReportProviderBlocks() []core.ProviderBlock {
	if !r.sawReasoning || r.sawReasoningContent {
		return nil
	}
	return []core.ProviderBlock{{API: core.APIChatCompletions, Type: reasoningBlock}}
}

// providerError turns an error chunk into a provider error.
//
// The chunk carries no status, so its class comes from the code and the
// message, and the server's own failure is the default.
func (r *Reader) providerError(body *support.ErrorBody) error {
	code := support.CodeString(body.Code)
	message := body.Message
	if message == "" {
		message = "the endpoint returned an error"
	}
	return support.NewProviderError(0, code, body.Type, message, core.ProviderKindServer)
}

// events turns one chunk into the events it carries.
func (r *Reader) events(chunk streamChunk) ([]core.StreamItem, error) {
	var out []core.StreamItem

	for _, choice := range chunk.Choices {
		delta := choice.Delta
		// Some servers send a final chunk with a full message instead of
		// deltas.
		if choice.Message != nil {
			delta.Role = choice.Message.Role
			delta.Content = choice.Message.Content
			delta.ReasoningContent = choice.Message.ReasoningContent
			delta.Reasoning = choice.Message.Reasoning
			delta.ToolCalls = choice.Message.ToolCalls
		}

		if !r.dropReasoning {
			if thinking := delta.ReasoningContent; thinking != "" {
				r.ttft.Mark()
				r.sawReasoningContent = true
				out = append(out, core.StreamItem{
					Kind:  "delta",
					Delta: &core.Delta{Kind: "thinking", Text: thinking},
				})
			} else if thinking := delta.Reasoning; thinking != "" {
				r.ttft.Mark()
				r.sawReasoning = true
				out = append(out, core.StreamItem{
					Kind:  "delta",
					Delta: &core.Delta{Kind: "thinking", Text: thinking},
				})
			}
		}

		if delta.Content != "" {
			r.ttft.Mark()
			// The filters own the text: they strip the call markup and
			// the thinking tags, and they emit the prose themselves.
			// Emitting the raw delta as well would double the prose and
			// leave the markup in the model's history.
			for _, ev := range applyFilters(r.filters, delta.Content) {
				if ev.Kind == "tool_call" && r.deferParsed {
					// The call the model wrote as text waits: a native
					// call wins over it.
					r.deferred = append(r.deferred, ev)
					continue
				}
				out = append(out, ev)
			}
		}

		for _, tc := range delta.ToolCalls {
			// A tool call is the first token too: a turn that only asks
			// for a tool call still has a time to its first token.
			r.ttft.Mark()
			r.sawToolCall = true
			// The native call wins over the calls the model wrote as
			// text, so the parsed ones are dropped.
			r.deferred = nil
			complete := support.IsCompleteJSON(tc.Function.Arguments)
			out = append(out, core.StreamItem{
				Kind: "tool_call",
				ToolCall: &core.ToolCallDelta{
					Index:     tc.Index,
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: []byte(tc.Function.Arguments),
					Complete:  complete,
					// The endpoint sent the call in its own field.
					Origin: core.CallOriginWire,
				},
			})
		}

		if choice.FinishReason != "" {
			out = append(out, core.StreamItem{
				Kind:         "finish",
				FinishReason: finishReason(choice.FinishReason),
			})
		}
	}

	if chunk.Usage != nil && !r.impossibleUsage(chunk.Usage.PromptTokens) {
		u := &core.UsageReport{
			InputTokens:  chunk.Usage.PromptTokens,
			OutputTokens: chunk.Usage.CompletionTokens,
			TTFTMS:       r.ttft.MS(),
		}
		switch {
		case chunk.Usage.PromptTokensDetails != nil:
			cached := chunk.Usage.PromptTokensDetails.CachedTokens
			u.CacheReadTokens = &cached
		case chunk.Usage.PromptCacheHitTokens != nil:
			// The official DeepSeek API's own words for the same count.
			cached := *chunk.Usage.PromptCacheHitTokens
			u.CacheReadTokens = &cached
		}
		r.usage = u
		r.usageSent = true
		out = append(out, core.StreamItem{Kind: "usage", Usage: u})
	}

	return out, nil
}

// impossibleUsage reports whether a usage report names more prompt tokens
// than the request could hold.
//
// An endpoint's count is the authority on the prompt it read, and the reader
// takes it: a client cannot tokenize a prompt the way the server did. What a
// request cannot do is hold more tokens than it has bytes, because every
// token covers at least one byte of it. A count above the request's size is
// therefore not a count of that request, and trusting it makes a run compact
// against a window it never filled.
func (r *Reader) impossibleUsage(promptTokens int) bool {
	return r.inputCeiling > 0 && promptTokens > r.inputCeiling
}

// finishReason maps the endpoint's stop reason to the core's.
//
// A content filter is the endpoint's refusal: the reply is withheld, so the
// run must not read the partial text as an answer. Every other reason keeps
// the endpoint's own word.
func finishReason(reason string) core.FinishReason {
	if reason == "content_filter" {
		return core.FinishRefusal
	}
	return core.FinishReason(reason)
}

// appendUsage adds the usage report to a list of events.
//
// Every request gets one, so a consumer can see the time to the first
// token even when the endpoint reports no token counts. A request whose
// endpoint reported its own usage already has one.
func (r *Reader) appendUsage(evs []core.StreamItem) []core.StreamItem {
	if r.usageSent {
		return evs
	}
	r.ensureUsage()
	return append(evs, core.StreamItem{Kind: "usage", Usage: r.usage})
}

// ensureUsage builds the usage report a request gets when the endpoint
// reported none.
func (r *Reader) ensureUsage() {
	if r.usage != nil {
		return
	}
	r.usage = &core.UsageReport{TTFTMS: r.ttft.MS()}
	r.usageSent = true
}

// Close releases the response.
func (r *Reader) Close() error {
	return r.closer.Close()
}
