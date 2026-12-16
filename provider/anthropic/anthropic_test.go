package anthropic_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/anthropic"
)

// frame builds one SSE data line.
func frame(payload string) string {
	return "data: " + payload + "\n\n"
}

// sseServer is a scripted Messages endpoint.
type sseServer struct {
	*httptest.Server
	// body is the raw response body the server sends.
	body string
	// requests holds the request bodies the server received.
	requests []map[string]any
	// raw holds the request bodies as the bytes they arrived as.
	raw [][]byte
	// headers holds the headers the server received.
	headers []http.Header
}

// newSSEServer starts a server that answers with a body.
func newSSEServer(t *testing.T, body string) *sseServer {
	t.Helper()
	s := &sseServer{body: body}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		s.requests = append(s.requests, decoded)
		s.raw = append(s.raw, raw)
		s.headers = append(s.headers, r.Header.Clone())

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, s.body)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// read drains a stream and returns the events.
func read(t *testing.T, reader core.StreamReader) []core.StreamItem {
	t.Helper()
	var events []core.StreamItem
	for {
		ev, err := reader.Next()
		if err == io.EOF {
			return events
		}
		if err != nil {
			events = append(events, core.StreamItem{})
			return events
		}
		events = append(events, ev)
	}
}

// thinkingModel is the model info a Messages model carries: an effort level
// rides as the output config's effort, and a temperature is never sent.
func thinkingModel() core.ModelInfo {
	return core.ModelInfo{
		ModelID: "claude-haiku-5-5",
		Tools:   core.ToolCalling{Mode: core.ToolsNative},
		Reasoning: core.ReasoningControl{
			Mode:  core.ReasoningEffort,
			Param: "output_config.effort",
		},
		ReasoningLevels: []string{"low", "medium", "high", "xhigh", "max"},
		Temperature:     core.TempFixed,
	}
}

func request(session string, msgs ...core.Message) core.ChatRequest {
	if msgs == nil {
		msgs = []core.Message{core.NewTextMessage(core.RoleUser, "hi")}
	}
	return core.ChatRequest{Model: "claude-haiku-5-5", Messages: msgs, MaxTokens: 32, SessionID: session}
}

func TestTheMessagesRequestCarriesItsOwnShape(t *testing.T) {
	body := frame(`{"type":"message_start","message":{"usage":{"input_tokens":23,"cache_read_input_tokens":4}}}`) +
		frame(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`) +
		frame(`{"type":"content_block_stop","index":0}`) +
		frame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)

	msgs := []core.Message{
		core.NewTextMessage(core.RoleSystem, "be brief"),
		core.NewTextMessage(core.RoleUser, "hi"),
	}
	tr := anthropic.New(anthropic.Options{
		Endpoint:      srv.URL,
		Model:         "claude-haiku-5-5",
		ModelInfo:     thinkingModel(),
		APIKey:        "oc_sk_test",
		SessionHeader: "x-opencode-session",
	})
	reader, rendered, err := tr.Stream(context.Background(), request("ses_one", msgs...))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	events := read(t, reader)
	if err := reader.Close(); err != nil {
		t.Fatalf("closing the stream: %v", err)
	}

	// The system prompt travels in its own field, as the block that carries
	// the cache breakpoint, and the output limit is always sent.
	sent := srv.requests[0]
	system, _ := sent["system"].([]any)
	if len(system) != 1 {
		t.Fatalf("the system prompt is %v, want one block", sent["system"])
	}
	systemBlock, _ := system[0].(map[string]any)
	if systemBlock["type"] != "text" || systemBlock["text"] != "be brief" {
		t.Errorf("the system block is %v, want the system message's text", systemBlock)
	}
	if cache, _ := systemBlock["cache_control"].(map[string]any); cache["type"] != "ephemeral" {
		t.Errorf("the system block carries no cache breakpoint: %v", systemBlock)
	}
	messages, _ := sent["messages"].([]any)
	if len(messages) == 0 {
		t.Fatal("the request carries no messages")
	}
	lastMessage, _ := messages[len(messages)-1].(map[string]any)
	content, _ := lastMessage["content"].([]any)
	if len(content) == 0 {
		t.Fatal("the last message carries no blocks")
	}
	lastBlock, _ := content[len(content)-1].(map[string]any)
	if cache, _ := lastBlock["cache_control"].(map[string]any); cache["type"] != "ephemeral" {
		t.Errorf("the last message carries no cache breakpoint: %v", lastBlock)
	}
	if sent["max_tokens"] != float64(32) {
		t.Errorf("the output limit is %v, want the request's", sent["max_tokens"])
	}
	if float64(rendered.MaxTokens) != sent["max_tokens"] {
		t.Errorf("the snapshot's output limit is %d, want the body's %v", rendered.MaxTokens, sent["max_tokens"])
	}
	if sent["stream"] != true {
		t.Errorf("the request does not stream: %v", sent)
	}
	headers := srv.headers[0]
	if got := headers.Get("anthropic-version"); got != "2023-06-01" {
		t.Errorf("the anthropic-version header is %q", got)
	}
	if got := headers.Get("Authorization"); got != "Bearer oc_sk_test" {
		t.Errorf("the Authorization header is %q, want the bearer token", got)
	}
	if got := headers.Get("x-opencode-session"); got != "ses_one" {
		t.Errorf("the session header is %q, want the session's id", got)
	}

	var text string
	var finish core.FinishReason
	for _, ev := range events {
		switch ev.Kind {
		case "delta":
			if ev.Delta.Kind == "text" {
				text += ev.Delta.Text
			}
		case "finish":
			finish = ev.FinishReason
		case "usage":
			// The input the API reports leaves the cached tokens out,
			// and the run charges the whole prompt.
			if ev.Usage.InputTokens != 27 || ev.Usage.OutputTokens != 9 {
				t.Errorf("the usage is %+v, want the whole prompt and the answer's tokens", ev.Usage)
			}
			if ev.Usage.CacheReadTokens == nil || *ev.Usage.CacheReadTokens != 4 {
				t.Errorf("the cache read is %v, want the reported count", ev.Usage.CacheReadTokens)
			}
		}
	}
	if text != "hi" {
		t.Errorf("the text is %q, want the streamed answer", text)
	}
	if finish != core.FinishStop {
		t.Errorf("the finish reason is %q, want stop", finish)
	}
}

// TestPromptCachingCanBeTurnedOff covers the transport's opt-out: an endpoint
// that rejects cache_control gets the same request without the markers.
func TestPromptCachingCanBeTurnedOff(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{
		Endpoint:           srv.URL,
		Model:              "claude-haiku-5-5",
		ModelInfo:          thinkingModel(),
		DisablePromptCache: true,
	})

	msgs := []core.Message{
		core.NewTextMessage(core.RoleSystem, "be brief"),
		core.NewTextMessage(core.RoleUser, "hi"),
	}
	reader, _, err := tr.Stream(context.Background(), request("", msgs...))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	sent := srv.requests[0]
	system, _ := sent["system"].([]any)
	if len(system) != 1 {
		t.Fatalf("the system prompt is %v, want one block", sent["system"])
	}
	systemBlock, _ := system[0].(map[string]any)
	if _, ok := systemBlock["cache_control"]; ok {
		t.Errorf("the system block carries a breakpoint with caching off: %v", systemBlock)
	}
	messages, _ := sent["messages"].([]any)
	last, _ := messages[len(messages)-1].(map[string]any)
	content, _ := last["content"].([]any)
	lastBlock, _ := content[len(content)-1].(map[string]any)
	if _, ok := lastBlock["cache_control"]; ok {
		t.Errorf("the last message carries a breakpoint with caching off: %v", lastBlock)
	}
}

// TestARefusalStreamReportsItsOwnFinish covers the endpoint's refusal: the
// run has to know the request was declined, not answered.
func TestARefusalStreamReportsItsOwnFinish(t *testing.T) {
	body := frame(`{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":0}}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	var finish core.FinishReason
	for _, ev := range read(t, reader) {
		if ev.Kind == "finish" {
			finish = ev.FinishReason
		}
	}
	_ = reader.Close()

	if finish != core.FinishRefusal {
		t.Errorf("the finish reason is %q, want refusal", finish)
	}
}

func TestAnEffortLevelRidesTheOutputConfig(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	req := request("")
	req.Reasoning = "high"
	reader, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	// The effort level rides as the output config's effort, and adaptive
	// thinking is what turns it on.
	sent := srv.requests[0]
	config, _ := sent["output_config"].(map[string]any)
	if config["effort"] != "high" {
		t.Errorf("the output config is %v, want effort high", sent["output_config"])
	}
	thinking, _ := sent["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Errorf("the thinking field is %v, want adaptive", sent["thinking"])
	}
}

// TestAnEffortModelToldOffRidesTheOutputConfig covers off on the effort
// path: the word the model's catalog declares is sent verbatim, and a
// model that declares no off word is sent its quietest declared level.
// The adaptive companion rides beside either, because the field is what
// turns the thinking on and the endpoint reads the word it is given.
func TestAnEffortModelToldOffRidesTheOutputConfig(t *testing.T) {
	cases := []struct {
		name    string
		levels  []string
		setting string
		want    any
	}{
		{name: "a declared off word is sent as the model spells it", levels: []string{"none", "low", "high"}, setting: "off", want: "none"},
		{name: "a model with no off word takes its quietest level", levels: []string{"low", "medium", "high"}, setting: "off", want: "low"},
		{name: "the default sends no effort at all", levels: []string{"none", "low", "high"}, setting: "default", want: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
			info := thinkingModel()
			info.ReasoningLevels = c.levels
			tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: info})

			req := request("")
			req.Reasoning = c.setting
			reader, _, err := tr.Stream(context.Background(), req)
			if err != nil {
				t.Fatalf("starting the request: %v", err)
			}
			read(t, reader)
			_ = reader.Close()

			sent := srv.requests[0]
			config, _ := sent["output_config"].(map[string]any)
			if c.want == nil {
				if _, sentAny := sent["output_config"]; sentAny {
					t.Errorf("the request carries an output config: %v", sent["output_config"])
				}
				if _, adaptive := sent["thinking"]; adaptive {
					t.Errorf("the default request turns the thinking on: %v", sent["thinking"])
				}
				return
			}
			if config["effort"] != c.want {
				t.Errorf("the output config is %v, want effort %v", sent["output_config"], c.want)
			}
			thinking, _ := sent["thinking"].(map[string]any)
			if thinking["type"] != "adaptive" {
				t.Errorf("the thinking field is %v, want adaptive", sent["thinking"])
			}
		})
	}
}

func TestAToolUseStreamAccumulatesItsArguments(t *testing.T) {
	body := frame(`{"type":"message_start","message":{"usage":{"input_tokens":15}}}`) +
		frame(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\""}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":": \"Paris\"}"}}`) +
		frame(`{"type":"content_block_stop","index":0}`) +
		frame(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)

	tools := []core.ToolSpec{{
		Name:        "get_weather",
		Description: "Get the weather in a city",
		Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
	}}
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	req := request("")
	req.Tools = tools
	reader, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	events := read(t, reader)
	_ = reader.Close()

	// The request carries the tool in the Messages API's own shape.
	sent := srv.requests[0]
	toolsSent, _ := sent["tools"].([]any)
	if len(toolsSent) != 1 {
		t.Fatalf("the request carries %d tools, want one", len(toolsSent))
	}
	tool, _ := toolsSent[0].(map[string]any)
	if tool["name"] != "get_weather" {
		t.Errorf("the tool is %v", tool)
	}
	if _, ok := tool["input_schema"]; !ok {
		t.Errorf("the tool carries no input schema: %v", tool)
	}

	// The reader emits the fragments it is handed; the core assembles a
	// call by appending them. Each event names the block it belongs to,
	// so two open blocks keep their own arguments.
	var id, name string
	var arguments []byte
	var complete bool
	var finish core.FinishReason
	for _, ev := range events {
		switch ev.Kind {
		case "tool_call":
			if ev.ToolCall.ID != "" && ev.ToolCall.Arguments == nil {
				id, name = ev.ToolCall.ID, ev.ToolCall.Name
			}
			arguments = append(arguments, ev.ToolCall.Arguments...)
			complete = ev.ToolCall.Complete
		case "finish":
			finish = ev.FinishReason
		}
	}
	if id != "toolu_1" || name != "get_weather" {
		t.Errorf("the call is %q/%q", id, name)
	}
	if string(arguments) != `{"city": "Paris"}` {
		t.Errorf("the assembled arguments are %q", arguments)
	}
	if !complete {
		t.Error("the call is not complete, want the block's stop to finish it")
	}
	if finish != core.FinishToolCalls {
		t.Errorf("the finish reason is %q, want tool calls", finish)
	}
}

func TestAThinkingStreamReportsItsSignature(t *testing.T) {
	body := frame(`{"type":"message_start","message":{"usage":{"input_tokens":15}}}`) +
		frame(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me consider"}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`) +
		frame(`{"type":"content_block_stop","index":0}`) +
		frame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	events := read(t, reader)
	_ = reader.Close()

	var thinking string
	for _, ev := range events {
		if ev.Kind == "delta" && ev.Delta.Kind == "thinking" {
			thinking += ev.Delta.Text
		}
	}
	if thinking != "Let me consider" {
		t.Errorf("the thinking is %q, want the streamed thinking", thinking)
	}
	reporter, ok := reader.(core.ProviderBlockReporter)
	if !ok {
		t.Fatal("the reader reports no provider blocks")
	}
	blocks := reporter.ReportProviderBlocks()
	if len(blocks) != 1 {
		t.Fatalf("the reader reported %d blocks, want the signature", len(blocks))
	}
	if blocks[0].API != core.APIAnthropicMessages || blocks[0].Type != "thinking_signature" {
		t.Errorf("the block is %+v", blocks[0])
	}
	if string(blocks[0].Data) != `"sig_abc"` {
		t.Errorf("the signature is %s, want the signed string", blocks[0].Data)
	}
	if !blocks[0].Required {
		t.Error("the signature is not required, want a request that cannot leave it out")
	}
}

func TestTheThinkingBlockReturnsWithItsSignature(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	// The history holds the model's own thinking, with the signature the
	// reader reported riding beside it.
	signature, err := json.Marshal("sig_abc")
	if err != nil {
		t.Fatalf("encoding the signature: %v", err)
	}
	thinking := core.Message{Role: core.RoleAssistant, Content: []core.ContentBlock{{
		Kind: core.ContentThinking,
		Text: "Let me consider",
		Provider: &core.ProviderBlock{
			API:      core.APIAnthropicMessages,
			Type:     "thinking_signature",
			Data:     signature,
			Required: true,
		},
	}}}
	msgs := []core.Message{core.NewTextMessage(core.RoleUser, "hi"), thinking}

	reader, _, err := tr.Stream(context.Background(), request("", msgs...))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	assistant, _ := srv.requests[0]["messages"].([]any)
	last, _ := assistant[len(assistant)-1].(map[string]any)
	blocks, _ := last["content"].([]any)
	var found bool
	for _, raw := range blocks {
		block, _ := raw.((map[string]any))
		if block["type"] == "thinking" && block["thinking"] == "Let me consider" && block["signature"] == "sig_abc" {
			found = true
		}
	}
	if !found {
		t.Errorf("the thinking block did not return with its signature: %v", blocks)
	}
}

func TestSignedThinkingStaysBesideAToolCallInTheNextRequest(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})
	signature, err := json.Marshal("sig_abc")
	if err != nil {
		t.Fatalf("encoding the signature: %v", err)
	}
	msgs := []core.Message{
		core.NewTextMessage(core.RoleUser, "weather?"),
		{Role: core.RoleAssistant, Content: []core.ContentBlock{
			{Kind: core.ContentThinking, Text: "Let me consider", Provider: &core.ProviderBlock{
				API: core.APIAnthropicMessages, Type: "thinking_signature", Data: signature, Required: true,
			}},
			{Kind: core.ContentToolCall, ToolCallID: "toolu_1", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Paris"}`)},
		}},
		{Role: core.RoleTool, Content: []core.ContentBlock{{Kind: core.ContentToolResult, ToolCallID: "toolu_1", Text: "sunny"}}},
	}
	reader, _, err := tr.Stream(context.Background(), request("", msgs...))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()
	wire, _ := srv.requests[0]["messages"].([]any)
	if len(wire) != 3 {
		t.Fatalf("request messages = %v, want three", wire)
	}
	assistant, _ := wire[1].(map[string]any)
	blocks, _ := assistant["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("assistant blocks = %v, want thinking and tool_use", blocks)
	}
	think, _ := blocks[0].(map[string]any)
	call, _ := blocks[1].(map[string]any)
	if think["type"] != "thinking" || think["thinking"] != "Let me consider" || think["signature"] != "sig_abc" || call["type"] != "tool_use" || call["id"] != "toolu_1" {
		t.Fatalf("assistant blocks = %v, want signed thinking before the tool call", blocks)
	}
	result, _ := wire[2].(map[string]any)
	resultBlocks, _ := result["content"].([]any)
	if result["role"] != "user" || len(resultBlocks) != 1 {
		t.Fatalf("tool result message = %v, want one result block", result)
	}
	block, _ := resultBlocks[0].(map[string]any)
	if block["type"] != "tool_result" || block["tool_use_id"] != "toolu_1" {
		t.Fatalf("tool result block = %v", block)
	}
}

func TestAForkKeepsTheBodiesPrefixAndNamesTheSession(t *testing.T) {
	body := frame(`{"type":"message_start","message":{"usage":{"input_tokens":8}}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`) +
		frame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)
	tr := anthropic.New(anthropic.Options{
		Endpoint:      srv.URL,
		Model:         "claude-haiku-5-5",
		ModelInfo:     thinkingModel(),
		SessionHeader: "x-opencode-session",
	})

	reader, rendered, err := tr.Stream(context.Background(), request("ses_one",
		core.NewTextMessage(core.RoleSystem, "be brief"),
		core.NewTextMessage(core.RoleUser, "hi"),
	))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	reader, err = tr.Fork(context.Background(), rendered, []core.Message{core.NewTextMessage(core.RoleUser, "more")}, 64, core.ForkOptions{})
	if err != nil {
		t.Fatalf("forking the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	sent := srv.requests[1]
	if got := sent["max_tokens"]; got != float64(64) {
		t.Errorf("the fork's output limit is %v, want the caller's", got)
	}
	messages, _ := sent["messages"].([]any)
	if len(messages) != 2 {
		t.Errorf("the fork carries %d messages, want the appended one", len(messages))
	}
	// The snapshot's markers survive the fork: the system block and the
	// last block of the message the snapshot carried.
	system, _ := sent["system"].([]any)
	systemBlock, _ := system[0].(map[string]any)
	if cache, _ := systemBlock["cache_control"].(map[string]any); cache["type"] != "ephemeral" {
		t.Errorf("the fork dropped the system breakpoint: %v", systemBlock)
	}
	first, _ := messages[0].(map[string]any)
	content, _ := first["content"].([]any)
	firstBlock, _ := content[len(content)-1].(map[string]any)
	if cache, _ := firstBlock["cache_control"].(map[string]any); cache["type"] != "ephemeral" {
		t.Errorf("the fork dropped the snapshot's message breakpoint: %v", firstBlock)
	}
	if got := srv.headers[1].Get("x-opencode-session"); got != "ses_one" {
		t.Errorf("the fork carried session %q, want the snapshot's", got)
	}
	// The fork's prefix is the one the endpoint already saw: the body it
	// was built from is the fork's own beginning.
	if !strings.HasPrefix(string(rendered.Body), `{"model":"claude-haiku-5-5"`) {
		t.Errorf("the snapshot begins %q", string(rendered.Body)[:40])
	}
}

func TestARefusalClassifiesItsStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	}))
	defer srv.Close()

	opts := anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()}
	opts.ModelInfo.Retry = &core.Retry{Attempts: 1}
	tr := anthropic.New(opts)
	_, _, err := tr.Stream(context.Background(), request(""))
	if err == nil {
		t.Fatal("the request was not refused")
	}
	var perr *core.ProviderError
	if !asProviderError(err, &perr) {
		t.Fatalf("the failure is %T, want a provider error", err)
	}
	if perr.Kind != core.ProviderKindRateLimited {
		t.Errorf("the failure is %q, want rate limited", perr.Kind)
	}
}

func TestAMidStreamRefusalFailsTheStream(t *testing.T) {
	cases := []struct {
		event string
		kind  core.ProviderKind
	}{
		{`{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, core.ProviderKindServer},
		{`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, core.ProviderKindRateLimited},
	}
	for _, c := range cases {
		t.Run(c.event, func(t *testing.T) {
			srv := newSSEServer(t, frame(`{"type":"message_start","message":{"usage":{"input_tokens":8}}}`)+frame(c.event))
			tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})
			reader, _, err := tr.Stream(context.Background(), request(""))
			if err != nil {
				t.Fatalf("starting the request: %v", err)
			}
			var failure error
			for {
				_, err := reader.Next()
				if err != nil {
					failure = err
					break
				}
			}
			_ = reader.Close()
			if failure == io.EOF {
				t.Fatal("the stream ended cleanly, want the error event to fail it")
			}
			var perr *core.ProviderError
			if !errors.As(failure, &perr) {
				t.Fatalf("the failure is %T, want a provider error", failure)
			}
			if perr.Kind != c.kind {
				t.Errorf("the failure is %q, want %q", perr.Kind, c.kind)
			}
		})
	}
}

func TestTheSamplingAModelTakesIsSent(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	info := thinkingModel()
	info.Temperature = core.TempFree
	info.Sampling = core.Sampling{Temperature: ptr(0.5), TopP: ptr(0.9), TopK: ptr(40)}
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: info})

	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()
	sent := srv.requests[0]
	if sent["temperature"] != 0.5 || sent["top_p"] != 0.9 || sent["top_k"] != float64(40) {
		t.Errorf("the sampling is %v/%v/%v, want the model's own", sent["temperature"], sent["top_p"], sent["top_k"])
	}

	for _, mode := range []core.TempMode{core.TempFixed, core.TempUnsupported} {
		srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
		info := thinkingModel()
		info.Temperature = mode
		info.Sampling = core.Sampling{Temperature: ptr(0.5)}
		tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: info})
		reader, _, err := tr.Stream(context.Background(), request(""))
		if err != nil {
			t.Fatalf("starting the request: %v", err)
		}
		read(t, reader)
		_ = reader.Close()
		if sent := srv.requests[0]; sent["temperature"] != nil {
			t.Errorf("a %q model was sent a temperature, want none", mode)
		}
	}
}

func TestTwoToolBlocksKeepTheirOwnArguments(t *testing.T) {
	body := frame(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_a","name":"get_weather","input":{}}}`) +
		frame(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_b","name":"get_time","input":{}}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\""}}`) +
		frame(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"tz\""}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":": \"Paris\"}"}}`) +
		frame(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":": \"CET\"}"}}`) +
		frame(`{"type":"content_block_stop","index":0}`) +
		frame(`{"type":"content_block_stop","index":1}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	assembled := map[int][]byte{}
	ids := map[int]string{}
	for _, ev := range read(t, reader) {
		if ev.Kind != "tool_call" {
			continue
		}
		if ev.ToolCall.ID != "" && ev.ToolCall.Arguments == nil {
			ids[ev.ToolCall.Index] = ev.ToolCall.ID
		}
		assembled[ev.ToolCall.Index] = append(assembled[ev.ToolCall.Index], ev.ToolCall.Arguments...)
	}
	_ = reader.Close()
	if ids[0] != "toolu_a" || string(assembled[0]) != `{"city": "Paris"}` {
		t.Errorf("the first call is %q with arguments %q", ids[0], assembled[0])
	}
	if ids[1] != "toolu_b" || string(assembled[1]) != `{"tz": "CET"}` {
		t.Errorf("the second call is %q with arguments %q", ids[1], assembled[1])
	}
}

func TestAForkResendsTheSnapshotAsItWas(t *testing.T) {
	body := frame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`) + frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	reader, rendered, err := tr.Stream(context.Background(), request("ses_one"))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()
	first := srv.raw[0]

	// A fork that appends nothing and names no limit is the same bytes.
	reader, err = tr.Fork(context.Background(), rendered, nil, 0, core.ForkOptions{})
	if err != nil {
		t.Fatalf("forking the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()
	if string(srv.raw[1]) != string(first) {
		t.Errorf("a fork with nothing to add resent different bytes:\n%s\n%s", first, srv.raw[1])
	}
}

// TestAForkWithToolsForbidsTheirUse covers the fork's tool choice: the
// tools stay in the request, so the prefix the endpoint cached is
// intact, and the choice forbids their use.
func TestAForkWithToolsForbidsTheirUse(t *testing.T) {
	body := frame(`{"type":"message_start","message":{"usage":{"input_tokens":8}}}`) +
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`) +
		frame(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`) +
		frame(`{"type":"message_stop"}`)
	srv := newSSEServer(t, body)
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	req := request("ses_one")
	req.Tools = []core.ToolSpec{{Name: "echo", Description: "echo", Schema: []byte(`{"type":"object"}`)}}
	reader, rendered, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	reader, err = tr.Fork(context.Background(), rendered, []core.Message{core.NewTextMessage(core.RoleUser, "more")}, 64, core.ForkOptions{})
	if err != nil {
		t.Fatalf("forking the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	sent := srv.requests[1]
	choice, ok := sent["tool_choice"].(map[string]any)
	if !ok || choice["type"] != "none" {
		t.Errorf("the fork's tool choice is %v, want none", sent["tool_choice"])
	}
	tools, ok := sent["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Errorf("the fork carries the tools %v, want the one it was offered", sent["tools"])
	}
}

func TestAForkRefusesWhatIsNotItsOwn(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})

	if _, err := tr.Fork(context.Background(), core.Rendered{API: core.APIChatCompletions, Body: []byte(`{}`)}, nil, 0, core.ForkOptions{}); err == nil {
		t.Error("a foreign snapshot was forked, want it refused")
	}
	if _, err := tr.Fork(context.Background(), core.Rendered{API: core.APIAnthropicMessages}, nil, 0, core.ForkOptions{}); err == nil {
		t.Error("an empty snapshot was forked, want it refused")
	}
	if len(srv.requests) != 0 {
		t.Errorf("the refusals sent %d requests, want none to leave", len(srv.requests))
	}
}

func TestATruncatedAnswerReportsItsReason(t *testing.T) {
	srv := newSSEServer(t,
		frame(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`)+
			frame(`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`)+
			frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})
	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	var finish core.FinishReason
	for _, ev := range read(t, reader) {
		if ev.Kind == "finish" {
			finish = ev.FinishReason
		}
	}
	_ = reader.Close()
	if finish != core.FinishLength {
		t.Errorf("the finish reason is %q, want length", finish)
	}
}

func TestABudgetRidesTheThinkingObject(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	info := thinkingModel()
	info.Reasoning = core.ReasoningControl{Mode: core.ReasoningBudget, Param: core.ReasoningPathBudget}
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: info})

	req := request("")
	req.Reasoning = "2048"
	reader, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()

	thinking, _ := srv.requests[0]["thinking"].(map[string]any)
	if thinking["type"] != "enabled" {
		t.Errorf("the thinking field is %v, want thinking enabled", srv.requests[0]["thinking"])
	}
	if thinking["budget_tokens"] != float64(2048) {
		t.Errorf("the thinking budget is %v, want 2048", thinking["budget_tokens"])
	}
}

func TestTheUserAgentNamesTheClient(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel(), UserAgent: "poo/test"})
	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()
	if got := srv.headers[0].Get("User-Agent"); got != "poo/test" {
		t.Errorf("the request named itself %q, want poo/test", got)
	}
}

func TestAKeylessEndpointSendsNoAuthorization(t *testing.T) {
	srv := newSSEServer(t, frame(`{"type":"message_stop"}`))
	tr := anthropic.New(anthropic.Options{Endpoint: srv.URL, Model: "claude-haiku-5-5", ModelInfo: thinkingModel()})
	reader, _, err := tr.Stream(context.Background(), request(""))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	_ = reader.Close()
	if got := srv.headers[0].Get("Authorization"); got != "" {
		t.Errorf("the request carried %q, want no credential", got)
	}
}

// ptr returns a pointer to a float.
func ptr(v float64) *float64 { return &v }

// asProviderError reports whether an error, or any error it wraps, is a
// provider error.
func asProviderError(err error, target **core.ProviderError) bool {
	perr, ok := err.(*core.ProviderError)
	if ok {
		*target = perr
	}
	return ok
}
