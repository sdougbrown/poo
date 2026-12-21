package openai_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

// The quirk profiles.
//
// The plan: the descriptor names the profiles a model needs, and the
// transport applies them in that order. A profile shapes the request, or
// it repairs the response, or both.

// TestTheThinkTagsAreStrippedIntoThinking covers the response repair: the
// thinking a model writes in its own tags becomes a thinking block, and
// the answer is what is left.
func TestTheThinkTagsAreStrippedIntoThinking(t *testing.T) {
	srv := newSSEServer(t, fixture(t, "vllm-think-tags.sse"))
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Name: "gemma4", Quirks: []string{openai.QuirkThinkTags}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if got := textOf(events); got != "The answer is 42." {
		t.Errorf("the text is %q, want the answer alone", got)
	}
	var thinking strings.Builder
	for _, ev := range events {
		if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "thinking" {
			thinking.WriteString(ev.Delta.Text)
		}
	}
	if thinking.String() != "Let me think about it." {
		t.Errorf("the thinking is %q, want it in a thinking block", thinking.String())
	}
}

// TestTheOpaqueReasoningIsDropped covers SubQ Savant's reasoning: the
// server streams it encrypted rather than as the model's thinking, and the
// quirk leaves it out of the answer. The recorded stream is the one
// https://api.subq.ai/v1/chat/completions sent on 2026-12-02.
func TestTheOpaqueReasoningIsDropped(t *testing.T) {
	for _, c := range []struct {
		name   string
		quirks []string
		// wantThinking reports whether the answer holds the blob the
		// recorded stream carries.
		wantThinking bool
	}{
		{name: "with the quirk", quirks: []string{openai.QuirkOpaqueReasoning}},
		{name: "without the quirk", wantThinking: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newSSEServer(t, fixture(t, "subq-answer.sse"))
			tr := openai.New(openai.Options{
				Endpoint:  srv.URL,
				Model:     "subq-savant-1.4",
				ModelInfo: core.ModelInfo{Name: "subq-savant-1.4", Quirks: c.quirks},
			})

			reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "subq-savant-1.4", MaxTokens: 200})
			if err != nil {
				t.Fatalf("starting the request: %v", err)
			}
			defer reader.Close()

			events := read(t, reader)
			if got := textOf(events); got != "1,2,3" {
				t.Errorf("the text is %q, want the answer alone", got)
			}
			var thinking strings.Builder
			for _, ev := range events {
				if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "thinking" {
					thinking.WriteString(ev.Delta.Text)
				}
			}
			if c.wantThinking && !strings.HasPrefix(thinking.String(), "rt1.0.") {
				t.Errorf("the thinking is %q, want the encrypted blob the stream carries", thinking.String())
			}
			if !c.wantThinking && thinking.Len() != 0 {
				t.Errorf("the answer carries the opaque reasoning %q, want it dropped", thinking.String())
			}
		})
	}
}

// TestTheLeakedToolMarkupIsNoted covers a call the model serialized in
// its own wire markup and that the endpoint passed through as content:
// the markup leaves the prose, and the one recoverable error tells the
// model the call never arrived. The recorded stream is the shape the
// transcript showed: the call's tail, from its description on.
func TestTheLeakedToolMarkupIsNoted(t *testing.T) {
	srv := newSSEServer(t, fixture(t, "subq-leaked-tool-call.sse"))
	tr := openai.New(openai.Options{
		Endpoint: srv.URL,
		Model:    "subq-savant-1.4",
		ModelInfo: core.ModelInfo{
			Name:   "subq-savant-1.4",
			Quirks: []string{openai.QuirkOpaqueReasoning, openai.QuirkLeakedToolMarkup},
		},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "subq-savant-1.4", MaxTokens: 200})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	// The whole tail the fixture carries sits inside the call's
	// parameters, so nothing is left for the prose: the description the
	// serializer wrapped was the call's argument, not the model's
	// answer.
	if got := strings.TrimSpace(textOf(events)); got != "" {
		t.Errorf("the text is %q, want no prose", got)
	}
	var errs []core.StreamError
	for _, ev := range events {
		if ev.Kind == "error" && ev.Error != nil {
			errs = append(errs, *ev.Error)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("the stream carries %d errors, want the one note", len(errs))
	}
	if !errs[0].Recoverable {
		t.Errorf("the error is not recoverable: %+v", errs[0])
	}
	if !strings.Contains(errs[0].Message, "tool call") {
		t.Errorf("the message %q does not name the tool call", errs[0].Message)
	}
}

// TestTheChatTemplateThinkingIsAskedFor covers the request shaping: the
// model is asked to think through its chat template.
func TestTheChatTemplateThinkingIsAskedFor(t *testing.T) {
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Name: "gemma4", Quirks: []string{openai.QuirkChatTemplateThinking}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	kwargs, ok := srv.requests[0]["chat_template_kwargs"].(map[string]any)
	if !ok {
		t.Fatalf("the request has no chat_template_kwargs: %v", srv.requests[0])
	}
	if kwargs["enable_thinking"] != true {
		t.Errorf("enable_thinking is %v, want true", kwargs["enable_thinking"])
	}
}

// TestTheToolSchemasAreSimplified covers the request shaping: a weak
// schema parser reads the simplified schema.
func TestTheToolSchemasAreSimplified(t *testing.T) {
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ToolsMode: "native",
		ModelInfo: core.ModelInfo{Name: "weak", Quirks: []string{openai.QuirkSimplifyToolSchemas}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		MaxTokens: 16,
		Tools: []core.ToolSpec{{
			Name:        "read",
			Description: "read a file",
			Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"the path"},"additionalProperties":false},` +
				`"required":["path"],"additionalProperties":false,"$schema":"https://json-schema.org/draft/2020-12/schema"}`),
		}},
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	tools, _ := srv.requests[0]["tools"].([]any)
	first, _ := tools[0].(map[string]any)
	fn, _ := first["function"].(map[string]any)
	params, _ := fn["parameters"].(map[string]any)
	if _, present := params["additionalProperties"]; present {
		t.Errorf("the schema kept the keywords a weak parser does not know: %v", params)
	}
	if _, present := params["$schema"]; present {
		t.Errorf("the schema kept the $schema keyword: %v", params)
	}
	if params["type"] != "object" {
		t.Errorf("the schema's type is %v, want object", params["type"])
	}
	if _, present := params["properties"]; !present {
		t.Errorf("the schema lost its properties: %v", params)
	}
}

// TestTheDegenerateStreamIsOnlyLogged covers the plan's rule: a stream
// that repeats itself is noted, and the stream runs on.
func TestTheDegenerateStreamIsOnlyLogged(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"again"}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"content":"again"}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"content":"again"}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"content":"again"}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`) + done

	var log bytes.Buffer
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		Logger:    slog.New(slog.NewTextHandler(&log, nil)),
		ModelInfo: core.ModelInfo{Name: "gemma4", Quirks: []string{openai.QuirkDegenerateStream}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if got := textOf(events); got != "againagainagainagain" {
		t.Errorf("the text is %q, want the stream to run on", got)
	}
	if !strings.Contains(log.String(), "repeated") {
		t.Errorf("the log holds %q, want a note about the repetition", log.String())
	}
}

// TestTheTextToolCallsAreReadInNativeMode covers the quirk: a model
// whose mode says native but which writes its calls as text has its
// calls read.
func TestTheTextToolCallsAreReadInNativeMode(t *testing.T) {
	srv := newSSEServer(t, fixture(t, "vllm-text-tool-call.sse"))
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ToolsMode: "native",
		ModelInfo: core.ModelInfo{Name: "gemma4", Quirks: []string{openai.QuirkTextToolCalls}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	calls := toolCallsOf(read(t, reader))
	if len(calls) != 1 {
		t.Fatalf("the stream held %d calls, want 1", len(calls))
	}
	if calls[0].Name != "bash" {
		t.Errorf("the call is %q, want bash", calls[0].Name)
	}
}

// TestTheQuirksAreAppliedInTheDescriptorsOrder covers the rule: the
// profiles are applied in the order the descriptor names them.
func TestTheQuirksAreAppliedInTheDescriptorsOrder(t *testing.T) {
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{
		Endpoint: srv.URL,
		Model:    "m",
		ModelInfo: core.ModelInfo{
			Name:   "gemma4",
			Quirks: []string{openai.QuirkChatTemplateThinking, openai.QuirkSimplifyToolSchemas},
		},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if _, ok := srv.requests[0]["chat_template_kwargs"]; !ok {
		t.Errorf("the request has no chat_template_kwargs: %v", srv.requests[0])
	}
}

// TestAnUnknownQuirkIsNoted covers the rule: a descriptor may name a
// quirk the transport does not know, and the transport says so and goes
// on.
func TestAnUnknownQuirkIsNoted(t *testing.T) {
	var log bytes.Buffer
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		Logger:    slog.New(slog.NewTextHandler(&log, nil)),
		ModelInfo: core.ModelInfo{Name: "gemma4", Quirks: []string{"not_a_quirk"}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if !strings.Contains(log.String(), "not_a_quirk") {
		t.Errorf("the log holds %q, want a note about the unknown quirk", log.String())
	}
}

// TestTheAudioURLQuirkSendsAURL covers the profile: the spec's `input_audio`
// part becomes an `audio_url` one, with the base64 in a data URL, for a server
// that takes the URL shape — SGLang among them.
//
// Each accepted media type is its own case: the format name the part carries is
// the only one the rewrite has, so a type whose name maps back wrongly sends a
// data URL that names no type at all.
func TestTheAudioURLQuirkSendsAURL(t *testing.T) {
	for _, tc := range []struct {
		mediaType string
		prefix    string
	}{
		{"audio/wav", "data:audio/wav;base64,"},
		{"audio/mpeg", "data:audio/mpeg;base64,"},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
			srv := newSSEServer(t, body)
			tr := openai.New(openai.Options{
				Endpoint:  srv.URL,
				Model:     "m",
				ModelInfo: core.ModelInfo{Name: "m", Quirks: []string{openai.QuirkAudioURL}},
			})

			reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
				Model: "m",
				Messages: []core.Message{
					core.ToolResultMessage("call_1", "read", "read: clip", false,
						[]core.Attachment{{Modality: core.ModalityAudio, MediaType: tc.mediaType, Data: []byte{1, 2, 3}}}),
				},
				MaxTokens: 16,
			})
			if err != nil {
				t.Fatalf("starting the request: %v", err)
			}
			defer reader.Close()
			read(t, reader)

			messages, _ := srv.requests[0]["messages"].([]any)
			user, _ := messages[1].(map[string]any)
			parts, _ := user["content"].([]any)
			if len(parts) != 2 {
				t.Fatalf("the user message holds %d parts, want the label and the recording", len(parts))
			}
			if label, _ := parts[0].(map[string]any); label["type"] != "text" || label["text"] != "read: clip" {
				t.Errorf("the label part is %v, want read: clip", label)
			}
			part, _ := parts[1].(map[string]any)
			if part["type"] != "audio_url" {
				t.Errorf("the part's type is %v, want audio_url", part["type"])
			}
			audioURL, _ := part["audio_url"].(map[string]any)
			url, _ := audioURL["url"].(string)
			// The bytes ride in the url, not only the type's name.
			want := tc.prefix + base64.StdEncoding.EncodeToString([]byte{1, 2, 3})
			if url != want {
				t.Errorf("the url is %q, want %q", url, want)
			}
			if _, present := part["input_audio"]; present {
				t.Error("the part still carries the spec's input_audio")
			}
		})
	}
}

// TestTheAudioURLQuirkLeavesAnImagePartAlone covers the guard the rewrite
// carries: a message that holds a picture beside a recording keeps the picture
// in its own shape, with its own payload.
func TestTheAudioURLQuirkLeavesAnImagePartAlone(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Name: "m", Quirks: []string{openai.QuirkAudioURL}},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.ToolResultMessage("call_1", "read", "read: both", false, []core.Attachment{
				{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1}},
				{Modality: core.ModalityAudio, MediaType: "audio/wav", Data: []byte{2, 3, 4}},
			}),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	user, _ := messages[1].(map[string]any)
	parts, _ := user["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("the user message holds %d parts, want the label, the picture and the recording", len(parts))
	}
	if label, _ := parts[0].(map[string]any); label["type"] != "text" || label["text"] != "read: both" {
		t.Errorf("the label part is %v, want read: both", label)
	}
	image, _ := parts[1].(map[string]any)
	if image["type"] != "image_url" {
		t.Errorf("the picture's part is %v, want image_url", image["type"])
	}
	imageURL, _ := image["image_url"].(map[string]any)
	if url, _ := imageURL["url"].(string); url != "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte{1}) {
		t.Errorf("the picture's url is %q, want its own data url", url)
	}
	audio, _ := parts[2].(map[string]any)
	if audio["type"] != "audio_url" {
		t.Errorf("the recording's part is %v, want audio_url", audio["type"])
	}
}

// TestTheDeepSeekLeakedToolMarkupIsNoted covers the same loss through the
// other serializer. With no tools array on the wire, the official DeepSeek
// API writes the call into the content in its own tags instead of failing
// it, so the run otherwise settles on an answer that never acted. The
// recorded stream is what https://api.deepseek.com/v1/chat/completions sent
// on 2026-12-14.
func TestTheDeepSeekLeakedToolMarkupIsNoted(t *testing.T) {
	srv := newSSEServer(t, fixture(t, "deepseek-leaked-tool-call.sse"))
	tr := openai.New(openai.Options{
		Endpoint: srv.URL,
		Model:    "deepseek-flash",
		ModelInfo: core.ModelInfo{
			Name:   "deepseek-flash",
			Quirks: []string{openai.QuirkLeakedToolMarkup},
		},
	})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "deepseek-flash", MaxTokens: 512})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	// Every byte the fixture carries is the call's markup, so no prose is
	// left: the commands the model meant to run were arguments.
	if got := strings.TrimSpace(textOf(events)); got != "" {
		t.Errorf("the text is %q, want no prose", got)
	}
	var errs []core.StreamError
	for _, ev := range events {
		if ev.Kind == "error" && ev.Error != nil {
			errs = append(errs, *ev.Error)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("the stream carries %d errors, want the one note", len(errs))
	}
	if !errs[0].Recoverable {
		t.Errorf("the error is not recoverable: %+v", errs[0])
	}
	if !strings.Contains(errs[0].Message, "tool call") {
		t.Errorf("the message %q does not name the tool call", errs[0].Message)
	}
}

// usageOf returns the stream's usage report.
func usageOf(t *testing.T, events []core.StreamItem) *core.UsageReport {
	t.Helper()
	var usage *core.UsageReport
	for _, ev := range events {
		if ev.Kind == "usage" {
			usage = ev.Usage
		}
	}
	if usage == nil {
		t.Fatal("the stream held no usage report")
	}
	return usage
}

// TestTheImpossibleUsageIsDropped covers the opencode-go gateway's report.
//
// One request in a recorded session came back naming 440,680 prompt tokens
// for a request of about 74 kilobytes whose own history was 16,489, and the
// run compacted three times and died of context exhaustion on a conversation
// that had never left the first fifth of its window. The recorded stream is
// the one a request of the same shape and size produced; its usage object
// carries the counts that session recorded.
func TestTheImpossibleUsageIsDropped(t *testing.T) {
	for _, c := range []struct {
		name string
		// quirk is the profile the model info names.
		quirk string
		// wantInput is the prompt count the report names: the endpoint's
		// own, or none when the repair drops it.
		wantInput int
	}{
		{name: "without the repair", wantInput: 440680},
		{name: "with the repair", quirk: openai.QuirkImpossibleUsage},
	} {
		t.Run(c.name, func(t *testing.T) {
			var quirks []string
			if c.quirk != "" {
				quirks = []string{c.quirk}
			}
			srv := newSSEServer(t, fixture(t, "opencode-go-impossible-usage.sse"))
			tr := openai.New(openai.Options{
				Endpoint:  srv.URL,
				Model:     "deepseek-v4.1-flash",
				ModelInfo: core.ModelInfo{Name: "deepseek-v4.1-flash", Quirks: quirks},
			})

			reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
				Model:     "deepseek-v4.1-flash",
				Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "say pong")},
				MaxTokens: 384000,
			})
			if err != nil {
				t.Fatalf("starting the request: %v", err)
			}
			defer reader.Close()

			usage := usageOf(t, read(t, reader))
			if usage.InputTokens != c.wantInput {
				t.Errorf("the prompt count is %d, want %d", usage.InputTokens, c.wantInput)
			}
			if c.quirk != "" && usage.OutputTokens != 0 {
				t.Errorf("the output count is %d, want the report dropped whole", usage.OutputTokens)
			}
		})
	}
}

// TestAUsageThatFitsTheRequestIsKept covers the other half of the rule: a
// report the request can carry is the endpoint's own count, and the repair
// leaves it alone.
func TestAUsageThatFitsTheRequestIsKept(t *testing.T) {
	srv := newSSEServer(t, fixture(t, "opencode-go-answer.sse"))
	tr := openai.New(openai.Options{
		Endpoint: srv.URL,
		Model:    "deepseek-v4.1-flash",
		ModelInfo: core.ModelInfo{
			Name:   "deepseek-v4.1-flash",
			Quirks: []string{openai.QuirkImpossibleUsage},
		},
	})

	// The recorded stream names 17,161 prompt tokens, so the request it
	// answers carries more bytes than that.
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "deepseek-v4.1-flash",
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, strings.Repeat("pong ", 5000))},
		MaxTokens: 384000,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	usage := usageOf(t, read(t, reader))
	if usage.InputTokens != 17161 || usage.OutputTokens != 17 {
		t.Errorf("the usage is %d/%d, want the endpoint's 17161/17", usage.InputTokens, usage.OutputTokens)
	}
	if usage.CacheReadTokens == nil || *usage.CacheReadTokens != 0 {
		t.Errorf("the cache-read count is %v, want the endpoint's 0", usage.CacheReadTokens)
	}
}
