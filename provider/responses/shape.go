package responses

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/responses"
	"github.com/sdougbrown/poo/provider/internal/support"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// The request policy.
//
// The body is the stateless Responses API's shape. The whole history travels
// as input items, the response is not stored, and the answer streams. The
// endpoint's reasoning, sampling and tool fields are sent only when the caller
// asked for them. A compatibility endpoint then sees nothing it did not ask
// for.

// modelInfo returns the model info a request is shaped by.
//
// The request carries its own model info when the core supplies one; a direct
// consumer that passes none keeps the transport's configured one.
func (t *Transport) modelInfo(req core.ChatRequest) core.ModelInfo {
	if transport.ZeroModelInfo(req.ModelInfo) {
		return t.cfg.ModelInfo
	}
	return req.ModelInfo
}

// toolsMode returns how the run asks for tool calls.
//
// A model info that names a mode wins over the configured one.
func (t *Transport) toolsMode(info core.ModelInfo) string {
	return transport.ToolsMode(info, t.cfg.ToolsMode)
}

// buildBody turns a core request into the wire payload.
func (t *Transport) buildBody(req core.ChatRequest) ([]byte, error) {
	out, err := t.shapeRequest(req)
	if err != nil {
		return nil, err
	}
	return responses.Encode(out)
}

// shapeRequest shapes a core request into the request's wire fields.
func (t *Transport) shapeRequest(req core.ChatRequest) (responses.Request, error) {
	info := t.modelInfo(req)
	model := req.Model
	if model == "" {
		model = t.cfg.Model
	}
	if model == "" {
		model = info.ModelID
	}
	if model == "" {
		return responses.Request{}, support.ConfigErrorf("the request names no model")
	}

	out := responses.Request{
		Model: model,
		// The API is stateless: the request carries the whole history,
		// and the endpoint stores none of it.
		Store:  false,
		Stream: true,
	}

	items, instructions, err := responses.InputItems(req.Messages, responses.ModalitiesOf(info), 0)
	if err != nil {
		return responses.Request{}, err
	}
	out.Input = items
	if out.Input == nil {
		out.Input = []json.RawMessage{}
	}
	out.Instructions = instructions

	tools, err := t.tools(info, req.Tools)
	if err != nil {
		return responses.Request{}, err
	}
	out.Tools = tools

	out.MaxOutputTokens = maxTokens(req, info)

	sampling := info.EffectiveSampling(t.cfg.Sampling)
	if v := sampling.Temperature; v != nil {
		out.Temperature = v
	}
	if v := sampling.TopP; v != nil {
		out.TopP = v
	}

	if err := t.shapeReasoning(req, info, &out); err != nil {
		return responses.Request{}, err
	}
	out.Tools = responses.WithClock(out.Tools, out.Reasoning)

	return out, nil
}

// maxTokens returns the output limit a request is sent with.
//
// The request's own limit wins. A caller that computed none gets the core's
// own rule. That rule takes the model's limit or the default, clamps it to the
// window its context leaves, and floors it at one token.
func maxTokens(req core.ChatRequest, info core.ModelInfo) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	limit := info.MaxTokens(0)
	if limit < 1 {
		limit = 1
	}
	return limit
}

// tools returns the tools the request offers, in the order it sends them.
//
// The Responses API makes native tool calls only. A model that asks for the
// tools to be described in the prompt is a configuration error: its calls
// would never reach the wire.
func (t *Transport) tools(info core.ModelInfo, specs []core.ToolSpec) ([]responses.Tool, error) {
	return responses.ShapeTools(specs, t.toolsMode(info), "the Responses API")
}

// shapeReasoning sets the request's reasoning control.
//
// The shared Responses rule maps the model's control to the effort this
// endpoint takes. The subject names the endpoint in a failure.
func (t *Transport) shapeReasoning(req core.ChatRequest, info core.ModelInfo, out *responses.Request) error {
	reasoning, err := responses.ShapeReasoning(t.reasoningSetting(req), info, "the Responses API", t.reasoningSummary())
	if err != nil {
		return err
	}
	out.Reasoning = reasoning
	return nil
}

// reasoningSetting returns the reasoning setting a request uses.
//
// The request's own level wins: it is the session's, and a session that
// changed it between the runs means it. A request that carries none falls
// back to the transport's configuration.
func (t *Transport) reasoningSetting(req core.ChatRequest) string {
	if req.Reasoning != "" {
		return req.Reasoning
	}
	return t.cfg.Reasoning
}

// reasoningSummary returns the summary a reasoning request asks for.
func (t *Transport) reasoningSummary() string {
	if t.cfg.ReasoningSummary != "" {
		return t.cfg.ReasoningSummary
	}
	return "auto"
}
