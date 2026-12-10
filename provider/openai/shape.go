package openai

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/chat"
	"github.com/sdougbrown/poo/provider/internal/support"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// The request shaping.
//
// The plan: the request carries the output limit, the sampling
// parameters, the reasoning parameter and the tools. The limit is
// always computed, the tools are always in a stable order, and the
// reasoning parameter follows the model's reasoning control.

// requestSettings is the model info one request is shaped by, with the
// quirks it names.
//
// The request carries its own model info when the core supplies one; a
// direct consumer that passes none keeps the transport's configured
// one.
type requestSettings struct {
	// info is the model's info.
	info core.ModelInfo
	// quirks are the profiles the model info named, in its order.
	quirks []quirkProfile
	// sessionID is the session the request belongs to, empty when the
	// request names none. It is what a session header carries.
	sessionID string
}

// requestSettings returns the settings a request is shaped by.
func (t *Transport) requestSettings(req core.ChatRequest) requestSettings {
	info := req.ModelInfo
	if transport.ZeroModelInfo(info) {
		info = t.cfg.ModelInfo
	}
	return requestSettings{info: info, quirks: quirksFor(info.Quirks, t.logger), sessionID: req.SessionID}
}

// reasoningSetting returns the reasoning setting a request uses.
//
// The request's own level wins: it is the session's, and a session that
// changed it between the runs means it. A request that carries none falls
// back to the transport's configuration, and the model info's reasoning
// control decides how the setting is spelled.
func (t *Transport) reasoningSetting(req core.ChatRequest) string {
	if req.Reasoning != "" {
		return req.Reasoning
	}
	if t.cfg.Reasoning != "" {
		return t.cfg.Reasoning
	}
	return t.cfg.ReasoningEffort
}

// shapeReasoning sets the parameters that turn the reasoning on.
//
// The model info holds the rule: the setting is mapped through the
// model's reasoning control, and the fields the mapping names are the
// ones the request carries.
//
// A setting the model cannot honour is a configuration error, and the
// request never goes out.
func (t *Transport) shapeReasoning(req core.ChatRequest, info core.ModelInfo, shape *requestShape) error {
	fields, err := info.ReasoningFields(t.reasoningSetting(req))
	if err != nil {
		return support.ConfigErrorf("%s", support.ReasonError(err))
	}
	for _, field := range fields {
		shape.setParam(field.Path, field.Value)
	}
	return nil
}

// shapeSampling sets the sampling parameters the request carries.
//
// The model info holds the rule: the model's own defaults are the
// base, the configured overrides win over them, and a model that takes
// no temperature never gets one.
func (t *Transport) shapeSampling(info core.ModelInfo, shape *requestShape) {
	sampling := info.EffectiveSampling(t.cfg.Sampling)
	if v := sampling.Temperature; v != nil {
		shape.setParam("temperature", *v)
	}
	if v := sampling.TopP; v != nil {
		shape.setParam("top_p", *v)
	}
	if v := sampling.TopK; v != nil {
		shape.setParam("top_k", *v)
	}
	if v := sampling.MinP; v != nil {
		shape.setParam("min_p", *v)
	}
}

// buildBody turns a core request into the wire payload.
//
// The payload is shaped in three passes: the request's own fields, the
// model info's controls (the reasoning parameter, the sampling
// parameters), and the quirks the model info named, in its order.
func (t *Transport) buildBody(req core.ChatRequest) ([]byte, error) {
	return t.buildBodyWith(req, t.requestSettings(req))
}

// buildBodyWith turns a request into the wire payload under the settings
// the caller already resolved.
func (t *Transport) buildBodyWith(req core.ChatRequest, settings requestSettings) ([]byte, error) {
	model := req.Model
	if model == "" {
		model = t.cfg.Model
	}
	out := chat.Request{
		Model:     model,
		MaxTokens: t.maxTokens(req, settings.info),
		Stream:    true,
		// The usage chunk is asked for in every mode, because the log's
		// usage record needs the token accounting and a server that
		// reports it on its own still ignores the field.
		StreamOptions: &chat.StreamOptions{IncludeUsage: true},
		Params:        map[string]json.RawMessage{},
	}

	converted, err := chat.Messages(req.Messages)
	if err != nil {
		return nil, err
	}
	out.Messages = append(out.Messages, converted...)

	// In native mode the tools go in the request, and the model answers
	// with tool_calls. In text mode the tools are described in the
	// prompt instead, and the model answers with text that the parser
	// reads. In auto mode both happen.
	if mode := transport.ToolsMode(settings.info, t.cfg.ToolsMode); mode == "native" || mode == "auto" {
		for _, spec := range transport.SortedTools(req.Tools) {
			var ct chat.Tool
			ct.Type = "function"
			ct.Function.Name = spec.Name
			ct.Function.Description = spec.Description
			ct.Function.Parameters = spec.Schema
			if len(ct.Function.Parameters) == 0 {
				ct.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, ct)
		}
	}

	shape := &requestShape{
		request: &out,
		params:  out.Params,
	}
	if err := t.shapeReasoning(req, settings.info, shape); err != nil {
		return nil, err
	}
	t.shapeSampling(settings.info, shape)
	shapeThrough(settings.quirks, shape)
	return chat.Encode(out)
}

// maxTokens returns the output limit the request asks for.
//
// The caller computes the limit, because only it knows the size of
// the history. A request that arrives without one gets the model's own
// limit, or the default, and never the endpoint's.
//
// The limit is at least one token: a request asks for room, and a
// room of zero is no room at all.
func (t *Transport) maxTokens(req core.ChatRequest, info core.ModelInfo) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	limit := info.MaxTokens(0)
	if limit < 1 {
		limit = 1
	}
	return limit
}
