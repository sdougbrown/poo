package responses

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// AppendInput appends messages to a serialized request body.
//
// The body is decoded, and the converted messages are appended after the last
// input item. The result is serialized again in the order the body already had
// its keys. Every other byte is the body's own, so a fork's prefix is the one
// the endpoint has already cached.
func AppendInput(body []byte, appended []core.Message, reads Modalities) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: "the request snapshot does not hold a JSON body",
		}
	}

	if len(appended) > 0 {
		var items []json.RawMessage
		if raw, ok := payload["input"]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, &core.ProviderError{
					Kind:    core.ProviderKindInvalidRequest,
					Message: "the request snapshot's input does not decode",
				}
			}
		}
		converted, instructions, err := InputItems(appended, reads, len(items))
		if err != nil {
			return nil, err
		}
		// A system message the fork appends cannot become the request's
		// instructions: those are part of the snapshot's prefix. It rides
		// as the instruction item a later system message rides as.
		if instructions != "" {
			raw, err := json.Marshal(inputMessage{
				Role:    "developer",
				Content: []inputPart{{Type: "input_text", Text: instructions}},
			})
			if err != nil {
				return nil, &core.ProviderError{
					Kind:    core.ProviderKindInvalidRequest,
					Message: "the appended instruction does not encode",
				}
			}
			items = append(items, raw)
		}
		items = append(items, converted...)
		raw, err := json.Marshal(items)
		if err != nil {
			return nil, &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: "the input items do not encode",
			}
		}
		payload["input"] = raw
	}

	order, err := transport.JSONKeyOrder(body)
	if err != nil {
		return nil, err
	}
	// A snapshot can lack input. Include the added field in the order so
	// encoding retains the appended items.
	order = transport.WithKeys(order, payload, []string{"input"})
	return transport.EncodeObject(payload, order), nil
}

// WithMaxOutputTokens replaces the body's output limit.
//
// The fork re-sends the snapshot's fields, but the caller's limit is the room
// the next answer has. A body that carries no limit gains one. A maxTokens of
// zero leaves the body alone, so a caller that computed none keeps the
// snapshot's own.
func WithMaxOutputTokens(body []byte, maxTokens int) ([]byte, error) {
	if maxTokens <= 0 {
		return body, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: "the request snapshot does not hold a JSON body",
		}
	}
	raw, err := json.Marshal(maxTokens)
	if err != nil {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: "the output limit does not encode",
		}
	}
	payload["max_output_tokens"] = raw
	order, err := transport.JSONKeyOrder(body)
	if err != nil {
		return nil, err
	}
	order = transport.WithKeys(order, payload, []string{"max_output_tokens"})
	return transport.EncodeObject(payload, order), nil
}

// WithJSONFormat asks the endpoint for a JSON object as the answer.
//
// The fork's response format rides the request's text field, so the prefix the
// endpoint cached is untouched. A snapshot that already names a format the
// transport cannot preserve is refused. The caller asks again without the JSON
// ask, the way the pointer strategy retries.
func WithJSONFormat(body []byte) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: "the request snapshot does not hold a JSON body",
		}
	}
	format := json.RawMessage(`{"type":"json_object"}`)
	raw, ok := payload["text"]
	if !ok {
		payload["text"] = json.RawMessage(`{"format":{"type":"json_object"}}`)
	} else {
		var text map[string]json.RawMessage
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: "the request snapshot's text field is not an object",
			}
		}
		if text == nil {
			text = map[string]json.RawMessage{}
		}
		if existing, ok := text["format"]; ok {
			var named struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(existing, &named) == nil && named.Type == "json_object" {
				return body, nil
			}
			return nil, &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: "the request snapshot already names a response format the JSON ask cannot replace",
			}
		}
		text["format"] = format
		order, err := transport.JSONKeyOrder(raw)
		if err != nil {
			return nil, err
		}
		order = transport.WithKeys(order, text, []string{"format"})
		payload["text"] = transport.EncodeObject(text, order)
	}
	order, err := transport.JSONKeyOrder(body)
	if err != nil {
		return nil, err
	}
	order = transport.WithKeys(order, payload, []string{"text"})
	return transport.EncodeObject(payload, order), nil
}

// WithoutTools rewrites the body's tool choice to none, so the fork's
// ask cannot be answered with work. A body that carries no tools is
// returned unchanged.
func WithoutTools(body []byte) ([]byte, error) {
	return transport.SetToolChoice(body, json.RawMessage(`"none"`))
}
