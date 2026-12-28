package responses

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
)

// The assistant message phase.
//
// A response's message items each carry a phase, such as "commentary" or
// "final_answer", and the API asks for it back when the history is replayed.
// The core holds a response's text as one block, so the block's companion
// records where each message ends and what its phase was.

// textMessage is one message item's share of a text block.
type textMessage struct {
	// Bytes is the length of the message's text.
	Bytes int `json:"bytes"`
	// Phase is the phase the endpoint named, and empty when it named none.
	Phase string `json:"phase,omitempty"`
}

// textMessages is the payload of the text block's companion.
type textMessages struct {
	Messages []textMessage `json:"messages"`
}

// textSpan is a run of text one output index emitted.
type textSpan struct {
	index int
	bytes int
}

// addText records text an output index emitted.
func (r *Reader) addText(index, n int) {
	if last := len(r.spans) - 1; last >= 0 && r.spans[last].index == index {
		r.spans[last].bytes += n
		return
	}
	r.spans = append(r.spans, textSpan{index: index, bytes: n})
}

// setPhase records the phase a finished message item named.
func (r *Reader) setPhase(index int, phase string) {
	if phase == "" {
		return
	}
	if r.phases == nil {
		r.phases = map[int]string{}
	}
	r.phases[index] = phase
}

// phaseBlock returns the text companion for a response's messages, and whether
// any of them named a phase.
func phaseBlock(spans []textSpan, phases map[int]string) (core.ProviderBlock, bool) {
	if len(phases) == 0 {
		return core.ProviderBlock{}, false
	}
	messages := make([]textMessage, len(spans))
	for i, span := range spans {
		messages[i] = textMessage{Bytes: span.bytes, Phase: phases[span.index]}
	}
	data, err := json.Marshal(textMessages{Messages: messages})
	if err != nil {
		return core.ProviderBlock{}, false
	}
	return core.ProviderBlock{API: core.APIResponses, Type: core.ProviderBlockTextCompanion, Data: data}, true
}

// messageText is the text of one message item to replay, and its phase.
type messageText struct {
	text  string
	phase string
}

// splitMessages cuts a text block into the messages its companion records.
//
// Text past the recorded messages is a message with no phase. A companion that
// does not fit the text leaves it whole.
func splitMessages(text string, p *core.ProviderBlock) []messageText {
	whole := []messageText{{text: text}}
	if p == nil || p.API != core.APIResponses || p.Type != core.ProviderBlockTextCompanion {
		return whole
	}
	var recorded textMessages
	if err := json.Unmarshal(p.Data, &recorded); err != nil {
		return whole
	}
	var out []messageText
	rest := text
	for _, m := range recorded.Messages {
		if m.Bytes <= 0 || m.Bytes > len(rest) {
			return whole
		}
		out = append(out, messageText{text: rest[:m.Bytes], phase: m.Phase})
		rest = rest[m.Bytes:]
	}
	if rest != "" {
		out = append(out, messageText{text: rest})
	}
	return out
}
