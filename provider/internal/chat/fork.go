package chat

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// AppendMessages appends messages to a serialized request body.
//
// The fork re-sends the snapshot as it was built, so the rewrite is the one
// the support package owns: the messages are marshaled here, because the
// wire shape is this package's, and the body they join is the caller's own.
//
// The appended messages arrive in the wire shape, already shaped by the
// profiles the snapshot was shaped with: they are new, so the caller decides
// what they need, and this package decides only where they go.
func AppendMessages(body []byte, messages []Message, maxTokens int) ([]byte, error) {
	encoded := make([][]byte, 0, len(messages))
	for _, cm := range messages {
		raw, err := json.Marshal(cm)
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
	return transport.SetToolChoice(body, json.RawMessage(`"none"`))
}

// JSONResponse rewrites the body's response format to a JSON object, so
// the fork's reply comes back as JSON. A body that already names a
// response format keeps it.
func JSONResponse(body []byte) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: "the request snapshot does not hold a JSON body",
		}
	}
	if _, ok := payload["response_format"]; ok {
		return body, nil
	}
	payload["response_format"] = json.RawMessage(`{"type":"json_object"}`)
	order, err := transport.JSONKeyOrder(body)
	if err != nil {
		return nil, err
	}
	order = transport.WithKeys(order, payload, []string{"response_format"})
	return transport.EncodeObject(payload, order), nil
}
