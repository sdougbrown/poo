package chat

import (
	"log/slog"
	"strings"

	"github.com/sdougbrown/poo/core"
)

// The text filters.
//
// A filter sits between the endpoint and the consumer: it takes the text a
// model sends and returns the events that text produced. The filters run in the
// order the transport composed them, and each filter's text goes to the next
// one.

// TextFilter is a filter over the text a model sends.
//
// The filter takes the text as it arrives and returns the events it produced. A
// filter that needs more text than has arrived holds it back until it can
// decide.
type TextFilter interface {
	// Feed takes a text delta and returns the events it produced.
	Feed(text string) []core.StreamItem
	// Flush returns the events the filter holds at the end of a stream.
	Flush() []core.StreamItem
}

// applyFilters runs the text through the filters, in order.
//
// Each filter's text goes to the next filter, and the events are queued as they
// are made, so a filter's own events keep their place in the answer.
func applyFilters(filters []TextFilter, text string) []core.StreamItem {
	if len(filters) == 0 {
		return []core.StreamItem{textEvent(text)}
	}
	return feedFilter(filters, text, 0)
}

// feedFilter feeds the text to the filter at the index, and the filter's text
// to the one after it.
func feedFilter(filters []TextFilter, text string, idx int) []core.StreamItem {
	events := filters[idx].Feed(text)
	if idx+1 >= len(filters) {
		return events
	}
	var out []core.StreamItem
	for _, ev := range events {
		if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "text" {
			out = append(out, feedFilter(filters, ev.Delta.Text, idx+1)...)
			continue
		}
		out = append(out, ev)
	}
	return out
}

// flushFilters flushes the filters, in order.
func flushFilters(filters []TextFilter) []core.StreamItem {
	var out []core.StreamItem
	for _, f := range filters {
		out = append(out, f.Flush()...)
	}
	return out
}

// The thinking tags a model writes its reasoning in.
const (
	// thinkOpen opens a block of thinking.
	thinkOpen = "<think>"
	// thinkClose closes a block of thinking.
	thinkClose = "</think>"
)

// thinkFilter strips the thinking a model writes in its own tags.
//
// The model writes <think>...</think> around its reasoning. The
// thinking becomes a thinking block, and the answer is what is left.
type thinkFilter struct {
	// buf holds the text seen so far.
	buf string
	// thinking reports that the filter is inside a thinking block.
	thinking bool
	// inside holds the thinking of the open block.
	inside strings.Builder
}

// NewThinkFilter returns a filter that strips the thinking tags.
func NewThinkFilter() TextFilter {
	return &thinkFilter{}
}

// Feed takes a text delta and returns the events it produced.
//
// The thinking is held until its block closes, because the closing tag may be
// split over two deltas.
func (f *thinkFilter) Feed(text string) []core.StreamItem {
	f.buf += text
	var out []core.StreamItem
	for {
		if f.thinking {
			i := strings.Index(f.buf, thinkClose)
			if i < 0 {
				// The block has not closed yet. The thinking waits.
				break
			}
			f.inside.WriteString(f.buf[:i])
			f.buf = f.buf[i+len(thinkClose):]
			out = append(out, thinkingEvent(f.inside.String()))
			f.inside.Reset()
			f.thinking = false
			continue
		}
		i := strings.Index(f.buf, thinkOpen)
		if i < 0 {
			// The text may be the start of a tag, so the tail is held
			// back until it is known.
			keep := len(thinkOpen) - 1
			if keep > len(f.buf) {
				keep = len(f.buf)
			}
			split := len(f.buf) - keep
			if split > 0 {
				out = append(out, textEvent(f.buf[:split]))
				f.buf = f.buf[split:]
			}
			break
		}
		if i > 0 {
			out = append(out, textEvent(f.buf[:i]))
			f.buf = f.buf[i:]
		}
		f.thinking = true
		f.buf = f.buf[len(thinkOpen):]
	}
	return out
}

// Flush returns the events the filter holds at the end of a stream.
//
// A thinking block that never closed is still thinking, and the text after it is
// the answer.
func (f *thinkFilter) Flush() []core.StreamItem {
	var out []core.StreamItem
	if f.thinking {
		f.inside.WriteString(f.buf)
		out = append(out, thinkingEvent(f.inside.String()))
		f.inside.Reset()
		f.thinking = false
		f.buf = ""
		return out
	}
	if f.buf != "" {
		out = append(out, textEvent(f.buf))
		f.buf = ""
	}
	return out
}

// degenerateRepeats is how many times a model has to send the same text in a row
// before the stream is noted.
const degenerateRepeats = 3

// degenerateFilter notes a stream that repeats itself.
//
// A model that answers with the same text over and over is not making progress.
// The filter notes it and lets the stream run: a guard that aborts loses the
// answer, which is the pony lesson.
type degenerateFilter struct {
	// logger receives the note.
	logger *slog.Logger
	// model names the model, for the note.
	model string
	// last holds the text of the last delta.
	last string
	// repeats counts the deltas that repeated the last one.
	repeats int
	// noted reports that the note was made.
	noted bool
}

// NewDegenerateFilter returns a filter that notes a repeated stream.
func NewDegenerateFilter(logger *slog.Logger, model string) TextFilter {
	return &degenerateFilter{logger: logger, model: model}
}

// Feed takes a text delta and returns the events it produced.
//
// The filter never holds the text back: the answer reaches the consumer as it
// arrives.
func (f *degenerateFilter) Feed(text string) []core.StreamItem {
	if text != "" && text == f.last {
		f.repeats++
	} else {
		f.last = text
		f.repeats = 0
	}
	if !f.noted && f.repeats >= degenerateRepeats {
		f.noted = true
		f.logger.Warn("the model repeated the same text",
			"model", f.model,
			"repeats", f.repeats,
		)
	}
	return []core.StreamItem{textEvent(text)}
}

// Flush returns the events the filter holds at the end of a stream.
func (f *degenerateFilter) Flush() []core.StreamItem {
	return nil
}

// The markup a model's tool-call serializer writes when its output
// reaches the endpoint as content instead of its tool-call channel.
//
// The serializer tags its pieces with a wire tag of its own, and the tag
// rides inside brackets the endpoint never strips. The plain marker is
// what the prose carries, whatever the piece around it is.
const (
	// sqmlMarker is the wire tag the serializer names itself by.
	sqmlMarker = "|SQML|"
	// dsmlMarker is the wire tag DeepSeek's serializer names itself by.
	// It writes the name between two fullwidth vertical bars, so the
	// token is `<｜｜DSML｜｜ invoke name="bash">`.
	dsmlMarker = "｜｜DSML｜｜"
)

// leakedMarkers are the serializer tags the filter recognises.
//
// A model writes its calls in one serializer's markup, and the tags are
// distinct enough that reading them all is safe: the filter does not have
// to know which serializer a model uses before the leak happens.
var leakedMarkers = []string{sqmlMarker, dsmlMarker}

// leakedToolMarkupNote is what the model reads after its call arrived as
// markup instead of a tool call.
const leakedToolMarkupNote = "Your last turn carried your tool call as text markup instead of a tool call, so the call never arrived. Send it again as a tool call."

// leakedMarkupFilter strips the tool-call markup a model leaked into its
// prose and notes the loss.
//
// A model that serializes its calls in its own wire markup reaches a
// server that answers over tool_calls properly with the markup in the
// content: the server passes what it got through, and a call that failed
// to serialize arrives as prose. The filter removes the serializer's
// tokens, and what an open token holds is the call's payload rather than
// the model's prose, so it goes too. It emits one recoverable error, so
// the model is told the call never arrived and can send it again.
type leakedMarkupFilter struct {
	// buf holds the text seen so far that has not been emitted or
	// dropped.
	buf string
	// depth is the number of open tokens the filter is inside. Text
	// under an open token is the call's payload.
	depth int
	// noted reports that the note was made.
	noted bool
}

// NewLeakedMarkupFilter returns a filter that strips the leaked
// tool-call markup.
func NewLeakedMarkupFilter() TextFilter {
	return &leakedMarkupFilter{}
}

// Feed takes a text delta and returns the events it produced.
//
// The filter holds text back only while it may be the start of a marker
// or the middle of one; the rest of the prose goes on as it arrives.
func (f *leakedMarkupFilter) Feed(text string) []core.StreamItem {
	f.buf += text
	return f.drain(false)
}

// Flush returns the events the filter holds at the end of a stream.
func (f *leakedMarkupFilter) Flush() []core.StreamItem {
	return f.drain(true)
}

// drain walks the buffer, emitting the prose with the serializer's
// tokens and payload gone.
//
// A token opens at the bracket before its marker — one serializer writes
// `<|SQML|` and `</|SQML|`, the other `<｜｜DSML｜｜` and `</｜｜DSML｜｜`, and a marker
// with no bracket before it is a token of its own — and closes at the
// bracket after it. Both serializers' opening and closing tokens are read
// the same way, so a third is a marker added to `leakedMarkers`. A token that
// opens raises the depth, and a token that closes lower it: the text
// under an open token is the call's payload and is dropped. The prose
// before a token, stray brackets included, is the model's own. A token
// whose close has not arrived holds the prose before it, because the
// close may arrive in the next delta; a close that never arrives is
// decided at the flush. At a stream's end everything held is let go.
func (f *leakedMarkupFilter) drain(flush bool) []core.StreamItem {
	var out []core.StreamItem
	for {
		i, marker := f.findMarker()
		if i < 0 {
			break
		}
		start := i
		switch {
		case i >= 2 && (f.buf[i-2:i] == "<|" || f.buf[i-2:i] == "</"):
			start = i - 2
		case i >= 1 && f.buf[i-1] == '<':
			start = i - 1
		}
		end := strings.Index(f.buf[i+len(marker):], ">")
		if end < 0 {
			if !flush {
				return out
			}
			// At the stream's end the close never came, so
			// the prose before the token is the model's own
			// and the rest is markup.
			if f.depth == 0 && start > 0 {
				if prose := f.buf[:start]; strings.TrimSpace(prose) != "" {
					out = append(out, textEvent(prose))
				}
			}
			f.note(&out)
			f.buf = ""
			return out
		}
		end += i + len(marker)
		if f.depth == 0 && start > 0 {
			if prose := f.buf[:start]; strings.TrimSpace(prose) != "" {
				out = append(out, textEvent(prose))
			}
		}
		f.note(&out)
		if strings.HasPrefix(f.buf[start:], "</") {
			if f.depth > 0 {
				f.depth--
			}
		} else {
			f.depth++
		}
		f.buf = f.buf[end+1:]
	}
	// Whatever is left may be the start of a token that has not arrived
	// whole, so only a safe prefix is consumed.
	keep := 0
	if !flush {
		keep = markerTail(f.buf)
	}
	if keep < len(f.buf) {
		text := f.buf[:len(f.buf)-keep]
		f.buf = f.buf[len(f.buf)-keep:]
		if f.depth == 0 && strings.TrimSpace(text) != "" {
			out = append(out, textEvent(text))
		}
	}
	return out
}

// note sends the one recoverable error a stream may carry.
func (f *leakedMarkupFilter) note(out *[]core.StreamItem) {
	if f.noted {
		return
	}
	f.noted = true
	*out = append(*out, core.StreamItem{
		Kind: "error",
		Error: &core.StreamError{
			Message:     leakedToolMarkupNote,
			Recoverable: true,
		},
	})
}

// findMarker returns the offset of the earliest serializer tag in the
// buffer and the tag it found, or -1 when the buffer holds none.
func (f *leakedMarkupFilter) findMarker() (int, string) {
	at, found := -1, ""
	for _, marker := range leakedMarkers {
		if i := strings.Index(f.buf, marker); i >= 0 && (at < 0 || i < at) {
			at, found = i, marker
		}
	}
	return at, found
}

// markerTail returns how many characters of the buffer's tail are a
// prefix of an opening marker, so a marker split over deltas waits
// whole. Both the call's opening and its closing tokens start with the
// bracket and the marker, and either may arrive split.
func markerTail(buf string) int {
	for _, marker := range leakedMarkers {
		for _, open := range []string{"<" + marker, "</" + marker} {
			for n := len(open) - 1; n > 0; n-- {
				if len(buf) >= n && buf[len(buf)-n:] == open[:n] {
					return n
				}
			}
		}
	}
	return 0
}
