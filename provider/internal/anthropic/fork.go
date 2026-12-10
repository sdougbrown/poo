package anthropic

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// AppendMessages appends messages to a serialized request body, and replaces
// the output limit.
//
// The fork re-sends the snapshot as it was built, so the rewrite is the one
// the support package owns: the messages are marshaled here, because the
// Messages wire shape is this package's, and the body they join is the
// caller's own.
func AppendMessages(body []byte, messages []Message, maxTokens int) ([]byte, error) {
	encoded := make([][]byte, 0, len(messages))
	for _, m := range messages {
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: "the appended message does not encode",
			}
		}
		encoded = append(encoded, raw)
	}
	return transport.AppendMessagesToBody(body, encoded, maxTokens)
}

// WithoutTools rewrites the body's tool choice to none, so the fork's
// ask cannot be answered with work. A body that carries no tools is
// returned unchanged.
func WithoutTools(body []byte) ([]byte, error) {
	return transport.SetToolChoice(body, json.RawMessage(`{"type":"none"}`))
}
