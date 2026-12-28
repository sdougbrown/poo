package responses

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// The response stream.
//
// Terminal events use either response.completed or response.done.
// response.incomplete stopped early, and a failed response carries the failure
// the run settles with.

// event is one SSE data payload.
type event struct {
	Type        string             `json:"type"`
	OutputIndex int                `json:"output_index"`
	Delta       string             `json:"delta"`
	Arguments   string             `json:"arguments"`
	Item        json.RawMessage    `json:"item"`
	Response    *response          `json:"response"`
	Code        string             `json:"code"`
	Message     string             `json:"message"`
	Error       *support.ErrorBody `json:"error"`
}

// item is the output item an event adds or completes.
type item struct {
	Type             string `json:"type"`
	Phase            string `json:"phase"`
	CallID           string `json:"call_id"`
	Name             string `json:"name"`
	Arguments        string `json:"arguments"`
	Content          []part `json:"content"`
	Summary          []part `json:"summary"`
	EncryptedContent string `json:"encrypted_content"`
}

// part is one part of an item's content or summary.
type part struct {
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

// text is the part's text, whether it is a summary part or a content
// part, and whether it holds an answer or a refusal.
func (p part) text() string {
	if p.Text != "" {
		return p.Text
	}
	return p.Refusal
}

// response is the response a terminal event carries.
type response struct {
	Status string `json:"status"`
	// Output is the response's items, whole. The encrypted reasoning
	// payload may arrive only here.
	Output            []json.RawMessage  `json:"output"`
	Error             *support.ErrorBody `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *usage `json:"usage"`
}

// usage is the token accounting a terminal event carries.
type usage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// slotKey names what one output index of the response produced.
//
// The kind is part of the key. A text answer, a reasoning summary and a tool
// call are three namespaces on the wire. An event that names no index lands on
// an index another kind already took.
type slotKey struct {
	// index is the output index the event carried.
	index int
	// kind is what the slot holds: "text", "thinking" or "tool_call".
	kind string
}

// itemSlot is what one output index of the response produced so far.
//
// The endpoint streams a reasoning item, a message and a tool call as
// one slot each, keyed by the output index the deltas carry.
type itemSlot struct {
	// kind is what the slot holds: "text", "thinking" or "tool_call".
	kind string
	// text is the text or thinking the deltas assembled.
	text strings.Builder
	// arguments is the tool call's JSON, as the deltas assembled it.
	arguments strings.Builder
}

// Reader reads a Responses SSE answer.
type Reader struct {
	// closer releases the response and the request's bound.
	closer support.Closer
	frames *support.Frames
	// ctx is the request's context. A stream that ends because the
	// context ended reports the context's error, not a network failure.
	ctx context.Context
	// parent is the context the transport's own timeout was applied to.
	// A stream the run's context ended reports the parent's error; a
	// stream the transport's timeout ended is a network failure.
	parent context.Context
	// pending holds the events the reader has decoded but not returned.
	pending []core.StreamItem
	// slots maps an output index and a kind to what it has produced so
	// far.
	slots map[slotKey]*itemSlot
	// reasoning holds the reasoning items the response produced, in
	// order, so the core records them with the response's message.
	reasoning []core.ProviderBlock
	// timing holds the persistent request's timing items, in order. They
	// are kept apart from the reasoning items: the core pairs the first
	// reasoning block with the response's thinking block, and a deadline
	// is not that block's companion.
	timing []core.ProviderBlock
	// messages holds the length and phase of each message item's text, in
	// order. textBytes counts the text emitted so far, and messageBytes
	// the part of it those items cover.
	messages     []textMessage
	textBytes    int
	messageBytes int
	// captureOutput reports that the reader keeps the response's output
	// items whole. A compaction reads them back; a turn's reader does not
	// hold a second copy of its answer.
	captureOutput bool
	// output holds the response's output items, whole and in the order
	// the endpoint sent them, when the reader captures them.
	output []json.RawMessage
	// done reports that the stream is finished.
	done bool
	// sawTerminal reports that a terminal response event arrived.
	sawTerminal bool
	// err holds the failure that ended the stream.
	err error
	// ttft is the time to the first streamed token.
	ttft support.TTFT
	// usageSent reports that the usage report has been produced.
	usageSent bool
	// usageReported reports that the endpoint itself reported token
	// counts for the response.
	usageReported bool
	// usage holds the usage report, so a stream that fails before its
	// terminal event arrives can still report what it knows.
	usage *core.UsageReport
	// sawToolCall reports that the response carried a tool call.
	sawToolCall bool
	// progress restarts the stream's progress bound.
	progress support.Progress
}

// NewReader returns a reader over the answer a request opened.
func NewReader(stream support.Stream) *Reader {
	return &Reader{
		closer:   support.Closer{Body: stream.Body, Cancel: stream.Cancel},
		frames:   support.NewFrames(support.SSEScanner(stream.Reader)),
		ctx:      stream.Context,
		parent:   stream.Parent,
		ttft:     stream.TTFT,
		progress: stream.Progress,
		slots:    map[slotKey]*itemSlot{},
	}
}

// Capture asks the reader to keep the response's output items whole.
//
// Only a caller that reads the answer's items back needs them: a compaction
// does, because the window is the response's own items. A turn's reader is
// left out of it, so it does not hold a second copy of its answer.
func (r *Reader) Capture() {
	r.captureOutput = true
}

// Output returns the response's output items, whole and in the order the
// endpoint sent them, for a reader that captured them.
func (r *Reader) Output() []json.RawMessage {
	return r.output
}

// Next returns the next event.
func (r *Reader) Next() (core.StreamItem, error) {
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	if r.done {
		return r.finishReading()
	}

	for {
		payload, err := r.frames.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				// The stream ended. A stream that never named its end fails,
				// because the run cannot know whether the answer was whole.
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
		if r.done {
			return r.finishReading()
		}
	}
}

// finishReading returns what is left of a stream that has ended.
func (r *Reader) finishReading() (core.StreamItem, error) {
	if r.err != nil {
		return core.StreamItem{}, r.err
	}
	return core.StreamItem{}, io.EOF
}

// dispatch turns the event the reader has collected into events.
//
// An event whose payload does not parse is skipped. A chunk the transport
// cannot read is not worth failing the run over, and the endpoint's own error
// event is what fails it.
func (r *Reader) dispatch(payload []byte) error {
	var ev event
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return nil
	}
	if ev.Type == "" {
		return nil
	}
	r.progress.Mark()
	items, err := r.events(ev)
	if err != nil {
		return err
	}
	r.pending = append(r.pending, items...)
	return nil
}

// close ends a stream whose bytes ran out.
//
// The event still buffered is dispatched first. A stream that never named
// its terminal response event is a protocol failure. The run cannot know
// whether the answer was complete, and the retry layer decides whether it may
// be asked for again.
func (r *Reader) close() (core.StreamItem, error) {
	if !r.sawTerminal {
		return r.fail(&core.ProviderError{
			Kind:    core.ProviderKindServer,
			Message: "the stream ended before a terminal response event",
		})
	}
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	return r.finishReading()
}

// fail ends the stream with a failure.
//
// The usage report follows, so a consumer sees the request's accounting
// even when the stream broke; the failure itself is returned by the next
// call.
func (r *Reader) fail(err error) (core.StreamItem, error) {
	r.done = true
	r.err = err
	if !r.usageSent {
		r.pending = append(r.pending, r.usageItem())
	}
	if ev, ok := support.Take(&r.pending); ok {
		return ev, nil
	}
	return core.StreamItem{}, err
}

// ReportUsage returns the usage the response reported.
//
// A stream that failed before its terminal event still produced tokens,
// so the transport reports what it knows.
func (r *Reader) ReportUsage() *core.UsageReport {
	return r.usage
}

// ReportedUsage returns the usage the endpoint itself reported, and nil
// when it reported none.
//
// ReportUsage answers with a report once the stream ended even when the
// endpoint gave no counts. The time to the first token is still worth having.
// A compaction's accounting needs the counts. A request whose usage the
// endpoint withheld is charged the estimate a side request gets, not zero.
func (r *Reader) ReportedUsage() *core.UsageReport {
	if !r.usageReported {
		return nil
	}
	return r.usage
}

// ReportProviderBlocks returns the reasoning items the response
// produced, in order, then the timing items.
//
// The endpoint returns the reasoning it thought with as an item that is
// opaque to the harness. The item's summary is what the model wrote, and its
// encrypted payload has to travel back with the next request. The core records
// them with the response's message, so the next request gives them back.
//
// A persistent request's timing items follow: the deadline, the time
// reminders and the clock calls. They are opaque too, and the API asks for
// them back with the next request. They come after the reasoning because the
// core gives the first block to the thinking block, and the reasoning item is
// the one that belongs there.
func (r *Reader) ReportProviderBlocks() []core.ProviderBlock {
	out := make([]core.ProviderBlock, 0, len(r.reasoning)+len(r.timing))
	out = append(out, r.reasoning...)
	out = append(out, r.timing...)
	if block, ok := phaseBlock(r.messages); ok {
		out = append(out, block)
	}
	return out
}

// capture records an output item when the reader was asked to keep the
// response's items whole.
//
// Every item a done event carries is kept, including one the reader cannot
// decode. The window refuses an item it cannot read, rather than installing
// the items around it as if the response held nothing else.
func (r *Reader) capture(raw json.RawMessage) {
	if !r.captureOutput {
		return
	}
	r.output = append(r.output, raw)
}

// Close releases the response.
func (r *Reader) Close() error {
	return r.closer.Close()
}

// events turns one event into the events the reader queues.
func (r *Reader) events(ev event) ([]core.StreamItem, error) {
	switch ev.Type {
	case "response.output_item.added":
		return r.itemAdded(ev), nil
	case "response.output_text.delta", "response.refusal.delta":
		return r.textDelta(ev, "text"), nil
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return r.textDelta(ev, "thinking"), nil
	case "response.reasoning_summary_part.done":
		return r.thinkingGap(ev), nil
	case "response.function_call_arguments.delta":
		return r.callDelta(ev), nil
	case "response.function_call_arguments.done":
		return r.callDone(ev), nil
	case "response.output_item.done":
		return r.itemDone(ev), nil
	case "response.completed", "response.done", "response.incomplete":
		return r.terminal(ev)
	case "response.failed":
		r.sawTerminal = true
		r.done = true
		return nil, r.responseFailure(ev)
	case "error":
		r.sawTerminal = true
		r.done = true
		return nil, r.eventFailure(ev)
	}
	return nil, nil
}

// itemAdded starts the slot an output item announces.
//
// A tool call's slot carries the call on its first fragment. The core creates
// a call from the fragment that names it, and appends the arguments the later
// fragments carry.
func (r *Reader) itemAdded(ev event) []core.StreamItem {
	it, ok := decodeItem(ev.Item)
	if !ok {
		return nil
	}
	switch it.Type {
	case "reasoning":
		r.slotFor(ev.OutputIndex, "thinking")
	case "message":
		r.slotFor(ev.OutputIndex, "text")
	case "function_call":
		r.slotFor(ev.OutputIndex, "tool_call")
		r.ttft.Mark()
		r.sawToolCall = true
		return []core.StreamItem{{
			Kind: "tool_call",
			ToolCall: &core.ToolCallDelta{
				Index:  ev.OutputIndex,
				ID:     it.CallID,
				Name:   it.Name,
				Origin: core.CallOriginWire,
			},
		}}
	}
	return nil
}

// textDelta emits a text or thinking fragment.
func (r *Reader) textDelta(ev event, kind string) []core.StreamItem {
	if ev.Delta == "" {
		return nil
	}
	slot := r.slotFor(ev.OutputIndex, kind)
	if slot == nil {
		return nil
	}
	r.ttft.Mark()
	slot.text.WriteString(ev.Delta)
	if kind == "text" {
		r.textBytes += len(ev.Delta)
	}
	return []core.StreamItem{{
		Kind:  "delta",
		Delta: &core.Delta{Kind: kind, Text: ev.Delta},
	}}
}

// thinkingGap emits the break between two reasoning summary parts.
func (r *Reader) thinkingGap(ev event) []core.StreamItem {
	slot := r.slotFor(ev.OutputIndex, "thinking")
	if slot == nil || slot.text.Len() == 0 {
		return nil
	}
	slot.text.WriteString("\n\n")
	return []core.StreamItem{{
		Kind:  "delta",
		Delta: &core.Delta{Kind: "thinking", Text: "\n\n"},
	}}
}

// callDelta emits a tool call's argument fragment.
func (r *Reader) callDelta(ev event) []core.StreamItem {
	slot := r.slots[slotKey{ev.OutputIndex, "tool_call"}]
	if slot == nil || ev.Delta == "" {
		return nil
	}
	slot.arguments.WriteString(ev.Delta)
	return []core.StreamItem{{
		Kind:     "tool_call",
		ToolCall: argumentFragment(slot, ev.OutputIndex, ev.Delta),
	}}
}

// callDone emits the argument text the deltas did not carry.
//
// The endpoint repeats the call's whole argument string when it is done.
// Only the part the core has not seen is emitted, because the core
// assembles a call by appending its fragments. An argument string that
// disagrees with the fragments is left alone for the same reason. There
// is no way to replace what the core already holds.
func (r *Reader) callDone(ev event) []core.StreamItem {
	slot := r.slots[slotKey{ev.OutputIndex, "tool_call"}]
	if slot == nil {
		return nil
	}
	have := slot.arguments.String()
	if ev.Arguments == "" || ev.Arguments == have || !strings.HasPrefix(ev.Arguments, have) {
		return nil
	}
	suffix := ev.Arguments[len(have):]
	slot.arguments.WriteString(suffix)
	return []core.StreamItem{{
		Kind:     "tool_call",
		ToolCall: argumentFragment(slot, ev.OutputIndex, suffix),
	}}
}

// itemDone closes the slot an output item finishes.
//
// A server that only sends the finished item, without the deltas, is read
// here. The item's own text is emitted as the one delta the answer has. A
// reasoning item is held as a provider block, so the reasoning the endpoint
// encrypted can travel back with the next request.
func (r *Reader) itemDone(ev event) []core.StreamItem {
	r.capture(ev.Item)
	it, ok := decodeItem(ev.Item)
	if !ok {
		return nil
	}
	if isTimingItem(it.Type) {
		// The timing items are the endpoint's own: the deadline the
		// persistent request runs under, the time reminders, and the clock
		// calls. They are opaque to the harness and have to travel back
		// with the next request, the way reasoning does.
		r.timing = append(r.timing, timingBlock(ev.Item, it))
		return nil
	}
	switch it.Type {
	case "reasoning":
		if block, ok := reasoningBlock(ev.Item, it); ok {
			r.reasoning = append(r.reasoning, block)
		}
		slot := r.slotFor(ev.OutputIndex, "thinking")
		if slot == nil || slot.text.Len() > 0 {
			return nil
		}
		text := partsText(it.Summary)
		if text == "" {
			text = partsText(it.Content)
		}
		if text == "" {
			return nil
		}
		slot.text.WriteString(text)
		return []core.StreamItem{{
			Kind:  "delta",
			Delta: &core.Delta{Kind: "thinking", Text: text},
		}}
	case "message":
		var items []core.StreamItem
		slot := r.slotFor(ev.OutputIndex, "text")
		if slot != nil && slot.text.Len() == 0 {
			if text := partsText(it.Content); text != "" {
				slot.text.WriteString(text)
				r.textBytes += len(text)
				items = []core.StreamItem{{
					Kind:  "delta",
					Delta: &core.Delta{Kind: "text", Text: text},
				}}
			}
		}
		r.endMessage(it.Phase)
		return items
	case "function_call":
		return r.finishCall(ev.OutputIndex, it)
	}
	return nil
}

// finishCall emits the arguments a finished call still owes the core.
//
// A call the endpoint never announced is announced here: the item names
// it, and the core needs the name before it can run anything.
func (r *Reader) finishCall(index int, it item) []core.StreamItem {
	key := slotKey{index, "tool_call"}
	var items []core.StreamItem
	if _, announced := r.slots[key]; !announced {
		r.ttft.Mark()
		r.sawToolCall = true
		items = append(items, core.StreamItem{
			Kind: "tool_call",
			ToolCall: &core.ToolCallDelta{
				Index:  index,
				ID:     it.CallID,
				Name:   it.Name,
				Origin: core.CallOriginWire,
			},
		})
	}
	slot := r.slotFor(index, "tool_call")
	defer delete(r.slots, key)
	arguments := it.Arguments
	have := slot.arguments.String()
	switch {
	case arguments == "" && have == "":
		// A call with no arguments is a call with an empty object: the
		// core parses what it assembles, and nothing is not valid JSON.
		slot.arguments.WriteString("{}")
		return append(items, core.StreamItem{
			Kind:     "tool_call",
			ToolCall: argumentFragment(slot, index, "{}"),
		})
	case strings.HasPrefix(arguments, have):
		suffix := arguments[len(have):]
		if suffix == "" {
			return items
		}
		slot.arguments.WriteString(suffix)
		return append(items, core.StreamItem{
			Kind:     "tool_call",
			ToolCall: argumentFragment(slot, index, suffix),
		})
	}
	return items
}

// argumentFragment is one piece of a tool call's arguments.
func argumentFragment(slot *itemSlot, index int, text string) *core.ToolCallDelta {
	return &core.ToolCallDelta{
		Index:     index,
		Arguments: []byte(text),
		Complete:  support.IsCompleteJSON(slot.arguments.String()),
		Origin:    core.CallOriginWire,
	}
}

// terminal ends the stream with the terminal response event's outcome.
//
// The response's status says why it stopped. A completed response is the
// model's answer. An incomplete one stopped on its output limit or on a reason
// the run has to know, and a failed one carries the failure. A status this
// reader does not know is read as an answer, because a provider that adds one
// has still said the response ended.
func (r *Reader) terminal(ev event) ([]core.StreamItem, error) {
	resp := ev.Response
	r.sawTerminal = true
	r.done = true
	if resp == nil {
		// The endpoint ended the response without describing it. The run
		// still gets the finish and the usage, because the stream did
		// end and the answer it carried is all there is.
		r.pending = append(r.pending, core.StreamItem{Kind: "finish", FinishReason: r.finishReason(resp)})
		r.pending = append(r.pending, r.usageItem())
		return nil, nil
	}
	if resp.Usage != nil {
		r.setUsage(resp.Usage)
	}
	// The terminal response carries its items whole. A captured item is
	// recorded once, not again from the events before it, and the reasoning
	// item's encrypted payload rides only here.
	if r.captureOutput && len(resp.Output) > 0 {
		r.output = resp.Output
	}
	if blocks, ok := terminalReasoning(resp.Output); ok {
		r.reasoning = blocks
	}
	if blocks, ok := terminalTiming(resp.Output); ok {
		r.timing = blocks
	}

	switch resp.Status {
	case "incomplete":
		reason := ""
		if resp.IncompleteDetails != nil {
			reason = resp.IncompleteDetails.Reason
		}
		switch reason {
		case "max_output_tokens":
			r.pending = append(r.pending, core.StreamItem{Kind: "finish", FinishReason: core.FinishLength})
		case "content_filter":
			r.pending = append(r.pending, core.StreamItem{Kind: "finish", FinishReason: core.FinishRefusal})
		case "reasoning_deadline_exceeded":
			// The persistent deadline is a limit the request set, not a
			// fault of the endpoint, and it is not the output limit: the
			// stop is named for what ran out.
			return nil, &core.ProviderError{
				Kind:    core.ProviderKindDeadlineExceeded,
				Code:    reason,
				Message: "the persistent reasoning deadline ran out before the model finished",
			}
		default:
			return nil, &core.ProviderError{
				Kind:    core.ProviderKindServer,
				Code:    reason,
				Message: "the response is incomplete: " + reason,
			}
		}
	case "failed", "cancelled":
		return nil, r.responseFailure(ev)
	default:
		r.pending = append(r.pending, core.StreamItem{Kind: "finish", FinishReason: r.finishReason(resp)})
	}
	r.pending = append(r.pending, r.usageItem())
	return nil, nil
}

// finishReason returns why a response that ended stopped.
//
// A response that called a tool stopped to have it run; every other
// response that ended is the model's answer.
func (r *Reader) finishReason(resp *response) core.FinishReason {
	if r.sawToolCall {
		return core.FinishToolCalls
	}
	return core.FinishStop
}

// responseFailure is the failure a failed terminal event names.
func (r *Reader) responseFailure(ev event) error {
	resp := ev.Response
	if resp != nil && resp.Usage != nil {
		r.setUsage(resp.Usage)
	}
	code, message := "", ""
	if resp != nil && resp.Error != nil {
		code, message = support.CodeString(resp.Error.Code), resp.Error.Message
	}
	if message == "" {
		if resp != nil && resp.IncompleteDetails != nil && resp.IncompleteDetails.Reason != "" {
			message = "the response is incomplete: " + resp.IncompleteDetails.Reason
		} else {
			message = "the endpoint reported a failed response"
		}
	}
	if code == "" {
		code = ev.Code
	}
	return support.NewProviderError(0, code, "", message, core.ProviderKindServer)
}

// eventFailure is the failure an in-band error event names.
func (r *Reader) eventFailure(ev event) error {
	code, message := ev.Code, ev.Message
	if ev.Error != nil {
		if named := support.CodeString(ev.Error.Code); named != "" {
			code = named
		}
		if ev.Error.Message != "" {
			message = ev.Error.Message
		}
	}
	if message == "" {
		message = "the endpoint reported an error"
	}
	return support.NewProviderError(0, code, "", message, core.ProviderKindServer)
}

// setUsage records the token accounting the terminal event carried.
//
// The endpoint's input count is the whole prompt, the tokens it served
// from its cache included. poo's input count is the same number, because the
// run's budget counts the prompt it sent. The cached tokens ride beside it,
// because a reader that wants the cache hit rate asks for them and not for a
// subtraction.
func (r *Reader) setUsage(u *usage) {
	var cacheRead *int
	if details := u.InputTokensDetails; details != nil {
		value := details.CachedTokens
		cacheRead = &value
	}
	r.usage = &core.UsageReport{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: cacheRead,
	}
	r.usageReported = true
}

// usageItem returns the event that reports the request's usage.
//
// Every request gets one, so a consumer can see the time to the first
// token even when the endpoint reported no token counts.
func (r *Reader) usageItem() core.StreamItem {
	if r.usage == nil {
		r.usage = &core.UsageReport{}
	}
	r.usage.TTFTMS = r.ttft.MS()
	r.usageSent = true
	return core.StreamItem{Kind: "usage", Usage: r.usage}
}

// slotFor returns the slot an output index has for a kind of content, and
// makes it when the response has not announced it.
//
// The kinds are separate slots on one index because the wire separates them.
// An event that names no index lands on an index another kind took, and it is
// still the item it says it is.
func (r *Reader) slotFor(index int, kind string) *itemSlot {
	key := slotKey{index, kind}
	if slot, ok := r.slots[key]; ok {
		return slot
	}
	slot := &itemSlot{kind: kind}
	r.slots[key] = slot
	return slot
}

// terminalReasoning returns the reasoning items the terminal response
// carries, and reports whether it carried any.
//
// The endpoint streams a reasoning item as a summary, and reports the item
// again in the terminal response's output. The encrypted payload that has to
// travel back with the next request rides only there. The terminal items are
// the response's items whole, so they replace what the stream holds when there
// are any. A response that reports none keeps the items its events carried.
func terminalReasoning(output []json.RawMessage) ([]core.ProviderBlock, bool) {
	var blocks []core.ProviderBlock
	for _, raw := range output {
		it, ok := decodeItem(raw)
		if !ok || it.Type != "reasoning" {
			continue
		}
		if block, keep := reasoningBlock(raw, it); keep {
			blocks = append(blocks, block)
		}
	}
	return blocks, len(blocks) > 0
}

// terminalTiming returns the timing items the terminal response carries,
// and reports whether it carried any.
//
// The endpoint may report the timing items only in the terminal response's
// output, as it does the encrypted reasoning. The terminal items are the
// response's items whole, so they replace what the stream holds when there
// are any. A response that reports none keeps the items its events carried.
func terminalTiming(output []json.RawMessage) ([]core.ProviderBlock, bool) {
	var blocks []core.ProviderBlock
	for _, raw := range output {
		it, ok := decodeItem(raw)
		if !ok || !isTimingItem(it.Type) {
			continue
		}
		blocks = append(blocks, timingBlock(raw, it))
	}
	return blocks, len(blocks) > 0
}

// timingBlock returns the provider block a timing item rides as.
//
// The item is the endpoint's own, and the API asks for it back with the next
// request, so it is kept verbatim.
func timingBlock(raw json.RawMessage, it item) core.ProviderBlock {
	return core.ProviderBlock{
		API:  core.APIResponses,
		Type: it.Type,
		Data: append(json.RawMessage(nil), raw...),
	}
}

// reasoningBlock returns the provider block a reasoning item rides as,
// and whether the endpoint could take the item back.
//
// The item is opaque: the transport keeps it verbatim, because only the
// endpoint can read what it encrypted. An item that carries no encrypted
// payload cannot be given back. The next request would name a reasoning
// item the endpoint cannot match, so such an item is not a block at all. Its
// summary already travelled as the thinking text.
func reasoningBlock(raw json.RawMessage, it item) (core.ProviderBlock, bool) {
	if it.EncryptedContent == "" {
		return core.ProviderBlock{}, false
	}
	return core.ProviderBlock{
		API:  core.APIResponses,
		Type: "reasoning",
		Data: append(json.RawMessage(nil), raw...),
	}, true
}

// isTimingItem reports whether an item type is one of the timing items.
//
// The API returns the absolute deadline, the current time, and the clock
// calls that read it. None of them is an answer or a tool call the harness
// runs.
func isTimingItem(t string) bool {
	switch t {
	case "reasoning_deadline", "current_time_reminder", "clock_call", "clock_call_output":
		return true
	}
	return false
}

// decodeItem decodes the item an event carries.
func decodeItem(raw json.RawMessage) (item, bool) {
	var it item
	if len(raw) == 0 {
		return it, false
	}
	if err := json.Unmarshal(raw, &it); err != nil {
		return it, false
	}
	return it, true
}

// partsText joins an item's parts into the text they carry.
func partsText(parts []part) string {
	var b strings.Builder
	for _, part := range parts {
		b.WriteString(part.text())
	}
	return b.String()
}
