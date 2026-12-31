package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/compact/native"
	"github.com/sdougbrown/poo/ext/compact/summary"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/provider/openai"
)

// The tests drive a model switch through the public API: the session
// switches between the runs, and the record and the event say what
// happened.

// chatModel is a model that serves the chat operation.
func chatModel(name string, limit int) core.ModelInfo {
	return core.ModelInfo{
		Name:         name,
		ModelID:      name,
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: limit,
	}
}

// providerBlockHook is a session-start hook that appends a message with
// a provider block.
//
// The block is the way a history holds a payload the harness must give
// back unchanged.
type providerBlockHook struct {
	// block is the block the appended message carries.
	block core.ProviderBlock
}

// SessionStart appends the message.
func (h *providerBlockHook) SessionStart(core.HookContext) (core.StartDecision, error) {
	return core.StartDecision{
		Append: []core.Message{{
			Role: core.RoleAssistant,
			Content: []core.ContentBlock{
				{Kind: core.ContentText, Text: "the model's own thinking"},
				{Kind: core.ContentProvider, Provider: &h.block},
			},
		}},
	}, nil
}

// modelsChanged returns the model-switch record the sink kept.
func modelsChanged(t *testing.T, sink *recordingSink) *core.ModelsChangedRecord {
	t.Helper()
	var found *core.ModelsChangedRecord
	for _, rec := range sink.allRecords() {
		if m, ok := rec.(*core.ModelsChangedRecord); ok {
			found = m
		}
	}
	if found == nil {
		t.Fatal("the sink kept no model-switch record")
	}
	return found
}

// TestTheSessionRefusesAModelSwitchWhileARunIsActive covers the timing:
// the switch happens between the runs.
func TestTheSessionRefusesAModelSwitchWhileARunIsActive(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	tool := &echoTool{call: func(ctx context.Context) (core.ToolResult, error) {
		close(started)
		<-release
		return core.ToolResult{Text: "done"}, nil
	}}
	tr := pootest.NewTransport(pootest.Turn{
		Text:  "working",
		Calls: []pootest.Call{{Name: "echo", Arguments: json.RawMessage(`{"text":"x"}`), ID: "c1"}},
	})
	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-started
	_, err := s.SetModel(chatModel("other", 32768))
	if !errors.Is(err, core.ErrBusy) {
		t.Errorf("the switch failed with %v, want it to be refused", err)
	}
	close(release)
	waitRun(t, s)
}

// TestTheSessionRefusesAModelWithoutTheChatOperation covers the first
// check: the model must serve the operation its role needs.
func TestTheSessionRefusesAModelWithoutTheChatOperation(t *testing.T) {
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, &recordingSink{}))

	model := core.ModelInfo{
		Name:    "gemma4",
		ModelID: "gemma4",
		Ops:     []core.Op{core.OpSystemOne},
	}
	_, err := s.SetModel(model)
	var perr *core.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the switch failed with %v, want a provider failure", err)
	}
	if perr.Kind != core.ProviderKindSessionIncompatible {
		t.Errorf("the failure is a %q, want %q", perr.Kind, core.ProviderKindSessionIncompatible)
	}
}

// TestTheSessionRefusesAModelSwitchWithARequiredForeignBlock covers the
// second check: a required block from another API cannot be carried, and
// the session is incompatible with the new model.
func TestTheSessionRefusesAModelSwitchWithARequiredForeignBlock(t *testing.T) {
	block := core.ProviderBlock{
		API:      core.APIAnthropicMessages,
		Type:     "thinking_signature",
		Data:     json.RawMessage(`"payload"`),
		Required: true,
	}
	sink := &recordingSink{}
	opts := testOptions(t, pootest.NewTransport(), &echoTool{}, sink)
	opts.Model.API = core.APIAnthropicMessages
	s := newTestSession(t, opts, core.WithSessionStart(&providerBlockHook{block: block}))

	_, err := s.SetModel(chatModel("other", 32768))
	var perr *core.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the switch failed with %v, want a provider failure", err)
	}
	if perr.Kind != core.ProviderKindSessionIncompatible {
		t.Errorf("the failure is a %q, want %q", perr.Kind, core.ProviderKindSessionIncompatible)
	}
	if sink.count("session.models_changed") != 0 {
		t.Errorf("the sink kept %d switch records, want none", sink.count("session.models_changed"))
	}
}

// TestTheSessionChecksTheForeignBlocksWithoutBeingToldTheAPI covers
// the default: the session speaks the Chat Completions API, so a
// required block from another API stops the switch even when the
// consumer named no API at all.
func TestTheSessionChecksTheForeignBlocksWithoutBeingToldTheAPI(t *testing.T) {
	block := core.ProviderBlock{
		API:      core.APIAnthropicMessages,
		Type:     "thinking_signature",
		Data:     json.RawMessage(`"payload"`),
		Required: true,
	}
	sink := &recordingSink{}
	opts := testOptions(t, pootest.NewTransport(), &echoTool{}, sink)
	s := newTestSession(t, opts, core.WithSessionStart(&providerBlockHook{block: block}))

	_, err := s.SetModel(chatModel("other", 32768))
	var perr *core.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the switch failed with %v, want a provider failure", err)
	}
	if perr.Kind != core.ProviderKindSessionIncompatible {
		t.Errorf("the failure is a %q, want %q", perr.Kind, core.ProviderKindSessionIncompatible)
	}
}

// TestTheSessionOmitsForeignBlocksAndRecordsTheOmission covers the
// second check's other half: a block that is not required is left out
// of the requests, and the omission is recorded.
func TestTheSessionOmitsForeignBlocksAndRecordsTheOmission(t *testing.T) {
	block := core.ProviderBlock{
		API:  core.APIAnthropicMessages,
		Type: "thinking_signature",
		Data: json.RawMessage(`"payload"`),
	}
	sink := &recordingSink{}
	opts := testOptions(t, pootest.NewTransport(), &echoTool{}, sink)
	opts.Model.API = core.APIAnthropicMessages
	tr := pootest.NewTransport(pootest.Turn{Text: "hello"})
	opts.Transport = tr
	s := newTestSession(t, opts, core.WithSessionStart(&providerBlockHook{block: block}))

	if _, err := s.SetModel(chatModel("other", 32768)); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	rec := modelsChanged(t, sink)
	if len(rec.Omitted) != 1 {
		t.Fatalf("the record holds %d omitted blocks, want 1", len(rec.Omitted))
	}
	if rec.Omitted[0].API != core.APIAnthropicMessages {
		t.Errorf("the omitted block belongs to %q, want %q", rec.Omitted[0].API, core.APIAnthropicMessages)
	}
	if rec.Omitted[0].Type != "thinking_signature" {
		t.Errorf("the omitted block is a %q, want thinking_signature", rec.Omitted[0].Type)
	}
	if rec.Omitted[0].Count != 1 {
		t.Errorf("the record counts %d omitted blocks, want 1", rec.Omitted[0].Count)
	}

	// The request leaves the block out.
	runSession(t, s, "hello")
	requests := tr.Requests()
	if len(requests) == 0 {
		t.Fatal("the transport received no request")
	}
	for _, msg := range requests[0].Messages {
		for _, c := range msg.Content {
			if c.Provider != nil {
				t.Errorf("the request carries the provider block %q", c.Provider.Type)
			}
			if c.Kind == core.ContentProvider {
				t.Errorf("the request carries a provider block")
			}
		}
	}
}

// TestASwitchToChatCompletionsOmitsForeignThinking covers the cross-API
// guard: another API's thinking block is left out of the Chat Completions
// view rather than replayed as reasoning_content, while the history and the
// record keep it.
func TestASwitchToChatCompletionsOmitsForeignThinking(t *testing.T) {
	for _, tc := range []struct {
		name  string
		api   core.API
		block core.ProviderBlock
	}{
		{
			name: "anthropic",
			api:  core.APIAnthropicMessages,
			block: core.ProviderBlock{
				API:  core.APIAnthropicMessages,
				Type: "thinking_signature",
				Data: json.RawMessage(`"signature"`),
			},
		},
		{
			name: "responses",
			api:  core.APIResponses,
			block: core.ProviderBlock{
				API:  core.APIResponses,
				Type: "reasoning",
				Data: json.RawMessage(`{"type":"reasoning","encrypted_content":"enc"}`),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := pootest.NewTransport(
				pootest.Turn{
					Thinking: "the foreign reasoning",
					Text:     "the answer",
					Blocks:   []core.ProviderBlock{tc.block},
				},
				pootest.Turn{Text: "the second answer"},
			)
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Model.API = tc.api
			s := newTestSession(t, opts)
			runSession(t, s, "question")

			if !hasForeignThinking(core.Messages(s), tc.block) {
				t.Fatal("the view lost its own thinking before the switch")
			}
			rec := recordedAssistant(t, sink)
			if !hasForeignThinking([]core.Message{{Content: rec.Content}}, tc.block) {
				t.Fatalf("the recorded message lost its thinking: %+v", rec.Content)
			}

			if _, err := s.SetModel(chatModel("chat", 32768)); err != nil {
				t.Fatalf("switching the model: %v", err)
			}
			for _, msg := range core.Messages(s) {
				for _, block := range msg.Content {
					if block.Kind == core.ContentThinking {
						t.Errorf("the Chat Completions view keeps a thinking block: %+v", block)
					}
				}
			}

			history, ok := core.TurnSpanMessages(s, 1)
			if !ok {
				t.Fatal("the session holds no span for turn 1")
			}
			if !hasForeignThinking(history, tc.block) {
				t.Errorf("the persisted history lost the thinking: %+v", history)
			}

			runSession(t, s, "another question")
			requests := tr.Requests()
			if len(requests) != 2 {
				t.Fatalf("the transport got %d requests, want 2", len(requests))
			}
			assistant := assistantIn(t, requests[1].Messages)
			if assistant.Text() != "the answer" {
				t.Errorf("the assistant text is %q, want %q", assistant.Text(), "the answer")
			}
			for _, block := range assistant.Content {
				if block.Kind == core.ContentThinking {
					t.Errorf("the Chat Completions request carries thinking: %+v", block)
				}
			}
		})
	}
}

// TestASwitchDropsCompanionFreeForeignThinking covers a thinking block the
// model reported without an opaque companion: it still names the API that
// produced it, so a Chat Completions model on the next turn does not replay
// it as reasoning_content.
func TestASwitchDropsCompanionFreeForeignThinking(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Thinking: "the foreign reasoning", Text: "the answer"})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Model.API = core.APIResponses
	s := newTestSession(t, opts)
	runSession(t, s, "question")

	rec := recordedAssistant(t, sink)
	var thinking *core.ContentBlock
	for i := range rec.Content {
		if rec.Content[i].Kind == core.ContentThinking {
			thinking = &rec.Content[i]
		}
	}
	if thinking == nil {
		t.Fatal("the recorded message holds no thinking block")
	}
	if thinking.Provider == nil || thinking.Provider.API != core.APIResponses {
		t.Fatalf("the thinking block carries provenance %+v, want %q", thinking.Provider, core.APIResponses)
	}

	nextServer := newBodyServer(t)
	next := chatModel("chat", 32768)
	nextTransport := openai.New(openai.Options{Endpoint: nextServer.URL, Model: next.ModelID, ModelInfo: next})
	if _, err := s.SetModel(next, nextTransport); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	switchRec := modelsChanged(t, sink)
	if len(switchRec.Omitted) != 1 || switchRec.Omitted[0].API != core.APIResponses || switchRec.Omitted[0].Type != "thinking" {
		t.Errorf("the switch recorded omitted blocks %+v, want the Responses thinking provenance", switchRec.Omitted)
	}

	runSession(t, s, "another question")
	body := nextServer.last(t)
	msgs, _ := body["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatalf("the request carries no messages: %v", body)
	}
	found := false
	for _, raw := range msgs {
		msg, _ := raw.(map[string]any)
		if _, present := msg["reasoning_content"]; present {
			t.Errorf("the request replays foreign thinking as reasoning_content: %v", msg)
		}
		if msg["role"] == "assistant" && msg["content"] == "the answer" {
			found = true
		}
	}
	if !found {
		t.Errorf("the request lost the assistant's answer: %v", msgs)
	}
}

// TestANativeChatCompletionsThinkingBlockReplays covers the other side: a
// thinking block from the Chat Completions API is tagged with that API and
// replayed as reasoning_content.
func TestANativeChatCompletionsThinkingBlockReplays(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Thinking: "the native thought", Text: "the answer"})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Model.API = core.APIChatCompletions
	s := newTestSession(t, opts)
	runSession(t, s, "question")

	rec := recordedAssistant(t, sink)
	var thinking *core.ContentBlock
	for i := range rec.Content {
		if rec.Content[i].Kind == core.ContentThinking {
			thinking = &rec.Content[i]
		}
	}
	if thinking == nil {
		t.Fatal("the recorded message holds no thinking block")
	}
	if thinking.Provider == nil || thinking.Provider.API != core.APIChatCompletions {
		t.Fatalf("the thinking block carries provenance %+v, want %q", thinking.Provider, core.APIChatCompletions)
	}

	nextServer := newBodyServer(t)
	next := chatModel("chat", 32768)
	nextTransport := openai.New(openai.Options{Endpoint: nextServer.URL, Model: next.ModelID, ModelInfo: next})
	if _, err := s.SetModel(next, nextTransport); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	runSession(t, s, "another question")
	body := nextServer.last(t)
	msgs, _ := body["messages"].([]any)
	found := false
	for _, raw := range msgs {
		msg, _ := raw.(map[string]any)
		if msg["role"] == "assistant" && msg["content"] == "the answer" {
			found = true
			if msg["reasoning_content"] != "the native thought" {
				t.Errorf("the assistant message carries reasoning_content %v, want the native thought", msg["reasoning_content"])
			}
		}
	}
	if !found {
		t.Errorf("the request lost the assistant's answer: %v", msgs)
	}
}

// hasForeignThinking reports whether a message list holds a thinking block
// with the given provider companion.
func hasForeignThinking(messages []core.Message, want core.ProviderBlock) bool {
	for _, msg := range messages {
		for _, block := range msg.Content {
			if block.Kind != core.ContentThinking || block.Text == "" || block.Provider == nil {
				continue
			}
			if block.Provider.API == want.API && block.Provider.Type == want.Type {
				return true
			}
		}
	}
	return false
}

// TestTheSessionWarnsWhenTheViewDoesNotFitTheNewWindow covers the third
// check: the history is never truncated, and without a compactor the next
// run's gate settles the run as context_exhausted.
func TestTheSessionWarnsWhenTheViewDoesNotFitTheNewWindow(t *testing.T) {
	sink := &recordingSink{}
	opts := testOptions(t, pootest.NewTransport(), &echoTool{}, sink)
	opts.Model.ContextLimit = 8000
	opts.SystemPrompt = ""
	s := newTestSession(t, opts, core.WithSessionStart(&bigHistoryHook{}))

	outcome, err := s.SetModel(chatModel("small", 4000))
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if len(outcome.Warnings) == 0 {
		t.Fatal("the switch carried no warning")
	}
	if !strings.HasSuffix(outcome.Warnings[0], "; the next run settles context_exhausted") {
		t.Errorf("the warning is %q, want it to promise the run settles context_exhausted", outcome.Warnings[0])
	}

	result := runSession(t, s, "hello")
	if result.Reason != core.ReasonContextExhausted {
		t.Errorf("the run settled as %q, want %q", result.Reason, core.ReasonContextExhausted)
	}
}

// TestAModelSwitchWarnsThatCompactionCanRestoreRoom covers the warning when
// a compactor is configured: the request gate runs the compactor before the
// budget check, and the next run compacts back into fit instead of settling.
func TestAModelSwitchWarnsThatCompactionCanRestoreRoom(t *testing.T) {
	big := strings.Repeat("x", 40000)
	tr := scripted([]fakeResponse{
		{text: big, calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)}}},
		{text: "done"},
		{text: "the summary"},
		{text: "the final answer"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Model.ContextLimit = 100000
	opts.SystemPrompt = ""
	opts.Compactor = summary.New(summary.Options{KeepRecentTokens: 1})
	s := newTestSession(t, opts)

	if res := runSession(t, s, "do the thing"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("the first run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}

	outcome, err := s.SetModel(chatModel("small", 8000))
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if len(outcome.Warnings) == 0 {
		t.Fatal("the switch carried no warning")
	}
	if !strings.HasSuffix(outcome.Warnings[0], "; the next run settles context_exhausted unless a compaction restores room") {
		t.Errorf("the warning is %q, want it to qualify the settle with compaction restoring room", outcome.Warnings[0])
	}

	res := runSession(t, s, "carry on")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the next run settled %q (%s), want end_turn after compaction", res.Reason, res.Detail.Text)
	}
	if got := sink.count("compaction"); got != 1 {
		t.Errorf("the next run wrote %d compactions, want 1", got)
	}
}

// bigHistoryHook is a session-start hook that appends a long message.
type bigHistoryHook struct{}

// SessionStart appends the message.
func (h *bigHistoryHook) SessionStart(core.HookContext) (core.StartDecision, error) {
	return core.StartDecision{
		Append: []core.Message{core.NewTextMessage(core.RoleUser, strings.Repeat("x", 20000))},
	}, nil
}

// TestTheSessionRecordsTheModelSwitch covers the record and the event.
func TestTheSessionRecordsTheModelSwitch(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, sink))

	outcome, err := s.SetModel(chatModel("gemma4", 32768))
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if outcome.From != "test-model" {
		t.Errorf("the switch came from %q, want test-model", outcome.From)
	}
	if outcome.To != "gemma4" {
		t.Errorf("the switch went to %q, want gemma4", outcome.To)
	}
	rec := modelsChanged(t, sink)
	if rec.From != "test-model" || rec.To != "gemma4" {
		t.Errorf("the record says %q -> %q, want test-model -> gemma4", rec.From, rec.To)
	}
	if rec.Meta().Record != "session.models_changed" {
		t.Errorf("the record is a %q, want session.models_changed", rec.Meta().Record)
	}
	var found bool
	for _, ev := range s.Events() {
		if ev.Name != core.EventModelsChanged {
			continue
		}
		found = true
		if ev.Payload["to"] != "gemma4" {
			t.Errorf("the event carries the model %v, want gemma4", ev.Payload["to"])
		}
	}
	if !found {
		t.Error("the session emitted no model-switch event")
	}
}

// TestTheSessionRendersThePromptWithTheNewModel covers the fourth
// check: the environment section names the model, so the prompt the next
// run renders names it too.
func TestTheSessionRendersThePromptWithTheNewModel(t *testing.T) {
	sink := &recordingSink{}
	opts := testOptions(t, pootest.NewTransport(), &echoTool{}, sink)
	opts.SystemPrompt = ""
	s := newTestSession(t, opts)

	if _, err := s.SetModel(chatModel("gemma4", 32768)); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	runSession(t, s, "hello")
	var prompt *core.SystemPromptRecord
	for _, rec := range sink.allRecords() {
		if p, ok := rec.(*core.SystemPromptRecord); ok {
			prompt = p
		}
	}
	if prompt == nil {
		t.Fatal("the session wrote no prompt record")
	}
	if !strings.Contains(prompt.Text, "Model: gemma4") {
		t.Errorf("the prompt does not name the model:\n%s", prompt.Text)
	}
}

// TestTheSessionSwitchesTheTransport covers the transport: a model on
// another endpoint needs its own transport.
func TestTheSessionSwitchesTheTransport(t *testing.T) {
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, sink))

	tr := pootest.NewTransport(pootest.Turn{Text: "hello"})
	if _, err := s.SetModel(chatModel("gemma4", 32768), tr); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	runSession(t, s, "hello")
	if len(tr.Requests()) != 1 {
		t.Errorf("the new transport received %d requests, want 1", len(tr.Requests()))
	}
}

// waitRun waits for the run to settle.
func waitRun(t *testing.T, s *core.Session) core.Result {
	t.Helper()
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	return res
}

// The switch is refused while a run is active, and the reason is the
// busy one: the caller waits for the run and tries again.
func TestTheSessionSwitchErrorNamesTheReason(t *testing.T) {
	s := newTestSession(t, testOptions(t, pootest.NewTransport(), &echoTool{}, &recordingSink{}))
	_, err := s.SetModel(core.ModelInfo{Name: "gemma4"})
	if err == nil {
		t.Fatal("the switch was made for a model with no operation")
	}
	if !strings.Contains(err.Error(), "gemma4") {
		t.Errorf("the failure is %v, want it to name the model", err)
	}
	if !strings.Contains(fmt.Sprint(err), "chat") {
		t.Errorf("the failure is %v, want it to name the operation", err)
	}
}

// bodyServer answers with an answer and keeps the bodies it was sent.
type bodyServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
}

// newBodyServer starts an endpoint that keeps every decoded body.
func newBodyServer(t *testing.T) *bodyServer {
	t.Helper()
	s := &bodyServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		s.mu.Lock()
		s.bodies = append(s.bodies, decoded)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(s.Close)
	return s
}

// last returns the last body the endpoint received.
func (s *bodyServer) last(t *testing.T) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bodies) == 0 {
		t.Fatal("the endpoint got no request")
	}
	return s.bodies[len(s.bodies)-1]
}

// TestASwitchShapesEverythingTheNextRequestNeeds covers the descriptor
// after a switch: the ceiling, the sampling, the reasoning control, the
// tools mode and the transport all follow the new model.
func TestASwitchShapesEverythingTheNextRequestNeeds(t *testing.T) {
	oldServer := newBodyServer(t)
	nextServer := newBodyServer(t)

	first := core.ModelInfo{
		Name:         "old-model",
		ModelID:      "old-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 32768,
		MaxOutput:    4096,
		Tools:        core.ToolCalling{Mode: core.ToolsNative},
	}
	oldTransport := openai.New(openai.Options{Endpoint: oldServer.URL, Model: first.ModelID, ModelInfo: first})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:    oldTransport,
		Tools:        map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:    []string{"echo"},
		Sink:         sink,
		SessionID:    "s1",
		Model:        first,
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})

	topP := 0.9
	next := core.ModelInfo{
		Name:         "next-model",
		ModelID:      "next-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 32768,
		MaxOutput:    512,
		Sampling:     core.Sampling{TopP: &topP},
		Tools:        core.ToolCalling{Mode: core.ToolsText, TextFormat: "auto"},
		Reasoning:    core.ReasoningControl{Mode: core.ReasoningToggle, Param: core.ReasoningPathToggle},
	}
	nextTransport := openai.New(openai.Options{
		Endpoint:  nextServer.URL,
		Model:     next.ModelID,
		ModelInfo: next,
		Reasoning: "low",
	})
	if _, err := s.SetModel(next, nextTransport); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	runSession(t, s, "hi")

	nextServer.mu.Lock()
	n := len(nextServer.bodies)
	nextServer.mu.Unlock()
	if n == 0 {
		t.Fatalf("the new transport got no request; the records are %v", sink.Names())
	}
	body := nextServer.last(t)
	if got := body["max_tokens"]; got != float64(512) {
		t.Errorf("the ceiling is %v, want the new model's 512", got)
	}
	if got := body["top_p"]; got != 0.9 {
		t.Errorf("the top_p is %v, want the new model's 0.9", got)
	}
	kwargs, ok := body["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != true {
		t.Errorf("the reasoning control did not follow the new model: %v", body["chat_template_kwargs"])
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Error("the request carries reasoning_effort the new model does not take")
	}
	if tools, ok := body["tools"]; ok && tools != nil {
		t.Errorf("the text-mode request carries native tools: %v", tools)
	}
	oldServer.mu.Lock()
	oldBodies := len(oldServer.bodies)
	oldServer.mu.Unlock()
	if oldBodies != 0 {
		t.Errorf("the old transport got %d requests, want none", oldBodies)
	}
}

// TestTheSwitchReachesTheTransport covers the descriptor the
// request is shaped from after a model switch.
//
// The session's SetModel replaces poo.Options.Model, but the transport
// keeps the poo.ModelInfo it was built with: tools mode, temperature
// control, reasoning control and quirks all still come from the model
// the session started on.
func TestTheSwitchReachesTheTransport(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		bodies = append(bodies, decoded)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	first := core.ModelInfo{
		Name:         "native-model",
		ModelID:      "native-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 32768,
		Tools:        core.ToolCalling{Mode: core.ToolsNative},
		Temperature:  core.TempFree,
	}
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: first.ModelID, ModelInfo: first})
	s := newTestSession(t, core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:    []string{"echo"},
		Sink:         &recordingSink{},
		SessionID:    "s1",
		Model:        first,
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})

	// The new model writes its calls as text, so the request must not
	// carry the native tools array.
	next := core.ModelInfo{
		Name:         "text-model",
		ModelID:      "text-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 32768,
		Tools:        core.ToolCalling{Mode: core.ToolsText, TextFormat: "auto"},
		Temperature:  core.TempFree,
	}
	if _, err := s.SetModel(next); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	runSession(t, s, "hi")

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("the endpoint got no request")
	}
	body := bodies[len(bodies)-1]
	if got := body["model"]; got != "text-model" {
		t.Fatalf("the request names the model %v, want text-model", got)
	}
	if tools, ok := body["tools"]; ok && tools != nil {
		t.Errorf("the request still carries the native tools of the old model: %s", fieldOfBody(body, "tools"))
	}
}

// fieldOfBody renders one field of a decoded body.
func fieldOfBody(body map[string]any, field string) string {
	raw, err := json.Marshal(body[field])
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// TestTheSessionWarnsWhenTheViewDoesNotFitTheNewModelsInputCap covers the
// check against an endpoint that takes a smaller prompt than its window: the
// window would hold the view, and the input cap does not.
func TestTheSessionWarnsWhenTheViewDoesNotFitTheNewModelsInputCap(t *testing.T) {
	opts := testOptions(t, pootest.NewTransport(), &echoTool{}, &recordingSink{})
	opts.Model.ContextLimit = 8000
	opts.SystemPrompt = ""
	s := newTestSession(t, opts, core.WithSessionStart(&bigHistoryHook{}))

	capped := chatModel("capped", 8000)
	capped.InputLimit = 2000
	outcome, err := s.SetModel(capped)
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if len(outcome.Warnings) == 0 {
		t.Fatal("the switch carried no warning for a view over the input cap")
	}

	result := runSession(t, s, "hello")
	if result.Reason != core.ReasonContextExhausted {
		t.Errorf("the run settled %q, want context_exhausted", result.Reason)
	}
}

// TestAModelSwitchLetsTheNativeCompactionCompactAgain covers the guard a
// native compaction keeps: the input the last compaction left belongs to the
// window that measured it, so a switch that changes the window starts the
// guard over.
func TestAModelSwitchLetsTheNativeCompactionCompactAgain(t *testing.T) {
	tr := scripted([]fakeResponse{
		// The first run fills the small window and is compacted natively.
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}, usage: &core.UsageReport{InputTokens: 3600, OutputTokens: 5}},
		// The report after the compaction is still short, so the guard
		// suppresses the second compaction and the run settles.
		{calls: []core.ToolCall{{CallID: "c2", Name: "echo", Arguments: []byte(`{"text":"two"}`)}}, usage: &core.UsageReport{InputTokens: 3900, OutputTokens: 5}},
		// The second run, on the model the session switched to.
		{calls: []core.ToolCall{{CallID: "c3", Name: "echo", Arguments: []byte(`{"text":"three"}`)}}, usage: &core.UsageReport{InputTokens: 4000, OutputTokens: 5}},
		{text: "the answer"},
	})
	tr.SetWindow(nativeWindowOf(`{"encrypted_content":"abc"}`))
	s := newTestSession(t, nativeOptions(t, tr, "echoed", &recordingSink{}))

	if res := runSession(t, s, "do the thing"); res.Reason != core.ReasonContextExhausted {
		t.Fatalf("the first run settled %q (%s), want context_exhausted", res.Reason, res.Detail.Text)
	}
	if got := tr.Compactions(); got != 1 {
		t.Fatalf("the transport served %d native compactions, want 1", got)
	}

	// The new window is wider than the input the compaction left, so the
	// guard would read that input as short and never compact again.
	if _, err := s.SetModel(core.ModelInfo{
		Name: "wider", ModelID: "test-model", ContextLimit: 4800, MaxOutput: 1024,
		Ops: []core.Op{core.OpChat, core.OpCompact},
	}); err != nil {
		t.Fatalf("switching to the wider model: %v", err)
	}
	res := runSession(t, s, "carry on")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the second run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
	if got := tr.Compactions(); got != 2 {
		t.Errorf("the transport served %d native compactions, want the switch to let it compact again", got)
	}
}

// budgetRecordingCompactor records the budget it was asked about and lets the
// strategy it wraps decide.
type budgetRecordingCompactor struct {
	inner core.Compactor
	last  core.ContextBudget
}

// ShouldCompact records the budget and asks the strategy.
func (c *budgetRecordingCompactor) ShouldCompact(view core.View, budget core.ContextBudget) bool {
	c.last = budget
	return c.inner.ShouldCompact(view, budget)
}

// Compact asks the strategy.
func (c *budgetRecordingCompactor) Compact(ctx context.Context, in core.CompactionEnv) (core.Compaction, error) {
	return c.inner.Compact(ctx, in)
}

// TestAModelSwitchKeepsTheCompactedInputItStillMeasures covers the value the
// native guard reads across a switch: the input a compaction left belongs to
// the window that measured it, so a switch that keeps the window keeps the
// value, and one that changes the endpoint's input cap starts the guard over.
func TestAModelSwitchKeepsTheCompactedInputItStillMeasures(t *testing.T) {
	ops := []core.Op{core.OpChat, core.OpCompact}
	cases := []struct {
		name  string
		model core.ModelInfo
		want  int
	}{
		{
			name:  "the same window and no cap",
			model: core.ModelInfo{Name: "same", ModelID: "test-model", ContextLimit: 4000, MaxOutput: 512, Ops: ops},
			want:  3900,
		},
		{
			name:  "only the input cap changes",
			model: core.ModelInfo{Name: "capped", ModelID: "test-model", ContextLimit: 4000, MaxOutput: 512, InputLimit: 4000, Ops: ops},
			want:  0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}, usage: &core.UsageReport{InputTokens: 3600, OutputTokens: 5}},
				{calls: []core.ToolCall{{CallID: "c2", Name: "echo", Arguments: []byte(`{"text":"two"}`)}}, usage: &core.UsageReport{InputTokens: 3900, OutputTokens: 5}},
			})
			tr.SetWindow(nativeWindowOf(`{"encrypted_content":"abc"}`))
			probe := &budgetRecordingCompactor{inner: native.New(native.Options{})}
			opts := nativeOptions(t, tr, "echoed", &recordingSink{})
			opts.Compactor = probe
			s := newTestSession(t, opts)

			if res := runSession(t, s, "do the thing"); res.Reason != core.ReasonContextExhausted {
				t.Fatalf("the first run settled %q (%s), want context_exhausted", res.Reason, res.Detail.Text)
			}
			if got := probe.last.CompactedInput; got != 3900 {
				t.Fatalf("the first run's budget carries a compacted input of %d, want the report's 3900", got)
			}
			if _, err := s.SetModel(c.model); err != nil {
				t.Fatalf("switching the model: %v", err)
			}
			runSession(t, s, "carry on")
			if got := probe.last.CompactedInput; got != c.want {
				t.Errorf("the budget after the switch carries a compacted input of %d, want %d", got, c.want)
			}
		})
	}
}

// TestASwitchWarnsWhenTheFamilyGuidanceCannotFollow covers the family
// section's ride: a session whose prompt carries the section switches
// to a model whose variant names no family the prompt ships, and the
// switch warns instead of dropping the guidance silently. A model that
// names no variant at all stays quiet unless POO_DEBUG is enabled.
func TestASwitchWarnsWhenTheFamilyGuidanceCannotFollow(t *testing.T) {
	oldServer := newBodyServer(t)
	nextServer := newBodyServer(t)

	first := core.ModelInfo{
		Name:          "old-model",
		ModelID:       "old-model",
		API:           core.APIChatCompletions,
		Ops:           []core.Op{core.OpChat},
		ContextLimit:  32768,
		MaxOutput:     4096,
		PromptVariant: "gpt-6.2",
		Tools:         core.ToolCalling{Mode: core.ToolsNative},
	}
	oldTransport := openai.New(openai.Options{Endpoint: oldServer.URL, Model: first.ModelID, ModelInfo: first})
	s := newTestSession(t, core.Options{
		Transport:   oldTransport,
		Tools:       map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:   []string{"echo"},
		SessionID:   "s1",
		Model:       first,
		ModelFamily: true,
		WorkingDir:  t.TempDir(),
	})

	unknown := core.ModelInfo{
		Name:          "quiet-model",
		ModelID:       "quiet-model",
		API:           core.APIChatCompletions,
		Ops:           []core.Op{core.OpChat},
		ContextLimit:  32768,
		MaxOutput:     4096,
		PromptVariant: "made-up-family",
		Tools:         core.ToolCalling{Mode: core.ToolsNative},
	}
	outcome, err := s.SetModel(unknown, openai.New(openai.Options{Endpoint: nextServer.URL, Model: unknown.ModelID, ModelInfo: unknown}))
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if !slices.Contains(outcome.Warnings, `the prompt variant "made-up-family" names no family the prompt ships, so the model family's guidance does not render in a session that keeps it`) {
		t.Errorf("the switch's warnings are %v, want the family note", outcome.Warnings)
	}

	variantless := core.ModelInfo{
		Name:         "plain-model",
		ModelID:      "plain-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 32768,
		MaxOutput:    4096,
		Tools:        core.ToolCalling{Mode: core.ToolsNative},
	}
	outcome, err = s.SetModel(variantless, openai.New(openai.Options{Endpoint: nextServer.URL, Model: variantless.ModelID, ModelInfo: variantless}))
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if slices.Contains(outcome.Warnings, "the prompt renders with no variant, so the model family's guidance does not render") {
		t.Errorf("the switch warned %v without POO_DEBUG; want no variantless warning by default", outcome.Warnings)
	}

	t.Setenv("POO_DEBUG", "true")
	outcome, err = s.SetModel(variantless, openai.New(openai.Options{Endpoint: nextServer.URL, Model: variantless.ModelID, ModelInfo: variantless}))
	if err != nil {
		t.Fatalf("switching the model under POO_DEBUG: %v", err)
	}
	if !slices.Contains(outcome.Warnings, "the prompt renders with no variant, so the model family's guidance does not render") {
		t.Errorf("the switch's warnings under POO_DEBUG are %v, want the variantless note", outcome.Warnings)
	}
}

type sliceTransport struct {
	turns []string
}

func (sliceTransport) Stream(context.Context, core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	return nil, core.Rendered{}, errors.New("not called")
}

func (sliceTransport) Fork(context.Context, core.Rendered, []core.Message, int, core.ForkOptions) (core.StreamReader, error) {
	return nil, errors.New("not called")
}

func TestSwitchingANonComparableTransportDoesNotPanic(t *testing.T) {
	s := newTestSession(t, core.Options{
		Transport:    sliceTransport{turns: []string{"old"}},
		Tools:        map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:    []string{"echo"},
		SessionID:    "s1",
		Model:        chatModel("old", 100000),
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})
	if _, err := s.SetModel(chatModel("next", 100000), sliceTransport{turns: []string{"next"}}); err != nil {
		t.Fatalf("switching models: %v", err)
	}
}

func TestModelSwitchAdmissionOrdersWithHibernate(t *testing.T) {
	alpha := core.ModelInfo{
		Name:         "alpha",
		ModelID:      "alpha-id",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 16000,
	}
	beta := core.ModelInfo{
		Name:         "beta",
		ModelID:      "beta-id",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: 16000,
	}
	newSession := func(t *testing.T, sink *lifecycleSink) *core.Session {
		t.Helper()
		opts := testOptions(t, scripted(nil), &echoTool{}, sink)
		opts.Model = alpha
		return newTestSession(t, opts, core.WithOpening("logged"))
	}

	t.Run("switch admitted before unload writes models_changed first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			s := newSession(t, sink)
			startRev := s.LiveState().Rev
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseHook()
			defer s.SetModelSwitchHooks(&core.ModelSwitchHooks{BeforeModelsChangedWrite: func() {
				close(entered)
				<-release
			}})()

			type configureOutcome struct {
				result core.ConfigureResult
				err    error
			}
			configured := make(chan configureOutcome, 1)
			go func() {
				result, err := s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: beta}})
				configured <- configureOutcome{result: result, err: err}
			}()
			<-entered

			if got := s.LiveState(); got.Model.Chat != "alpha" || got.Rev != startRev {
				releaseHook()
				t.Fatalf("live state at the write barrier: chat=%q rev=%d, want alpha rev=%d", got.Model.Chat, got.Rev, startRev)
			}
			state, err := s.Hibernate(context.Background())
			if !errors.Is(err, core.ErrNotHibernatable) {
				releaseHook()
				t.Fatalf("Hibernate while the switch write is outstanding = %v, want ErrNotHibernatable", err)
			}
			if !hasBlocker(state, core.BlockerOutstandingWrite) {
				releaseHook()
				t.Fatalf("Hibernate blockers = %v, want outstanding_write", state.Blockers)
			}
			if got := sink.count("session.models_changed"); got != 0 {
				releaseHook()
				t.Fatalf("session.models_changed records = %d, want 0 before the switch write is released", got)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				releaseHook()
				t.Fatalf("session.hibernated records = %d, want 0 while the switch write is outstanding", got)
			}

			releaseHook()
			outcome := awaitSignal(t, configured, "Configure")
			if outcome.err != nil {
				t.Fatalf("Configure: %v", outcome.err)
			}
			if outcome.result.ModelSwitch == nil || outcome.result.ModelSwitch.To != "beta" {
				t.Fatalf("Configure model switch = %+v, want switch to beta", outcome.result.ModelSwitch)
			}
			if got := sink.count("session.models_changed"); got != 1 {
				t.Fatalf("session.models_changed records = %d, want 1", got)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records before retry = %d, want 0", got)
			}
			if got := s.LiveState(); got.Model.Chat != "beta" || got.Rev != startRev+1 {
				t.Fatalf("live state after the switch: chat=%q rev=%d, want beta rev=%d", got.Model.Chat, got.Rev, startRev+1)
			}

			state, err = s.Hibernate(context.Background())
			if err != nil {
				t.Fatalf("Hibernate after the switch wrote its record: %v", err)
			}
			if !state.Eligible {
				t.Fatalf("Hibernate state = %+v, want eligible", state)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			var names []string
			for _, rec := range sink.allRecords() {
				switch rec.Meta().Record {
				case "session.models_changed", "session.hibernated":
					names = append(names, rec.Meta().Record)
				}
			}
			if !slices.Equal(names, []string{"session.models_changed", "session.hibernated"}) {
				t.Fatalf("record order = %v, want session.models_changed before session.hibernated", names)
			}
		})
	})

	t.Run("unload first refuses the switch without mutation or write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			s := newSession(t, sink)
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseHook()
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				close(entered)
				<-release
			}})()

			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			<-entered

			before := s.LiveState()
			result, err := s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: beta}})
			if !errors.Is(err, core.ErrSessionClosed) {
				releaseHook()
				t.Fatalf("Configure while the unload claim stands = %v, want ErrSessionClosed", err)
			}
			if result.ModelSwitch != nil {
				releaseHook()
				t.Fatalf("Configure model switch = %+v, want nil", result.ModelSwitch)
			}
			if got := s.LiveState(); got.Model.Chat != "alpha" || got.Rev != before.Rev || got.Admission != before.Admission {
				releaseHook()
				t.Fatalf("live state after the refused switch: chat=%q rev=%d admission=%q, want alpha rev=%d admission=%q",
					got.Model.Chat, got.Rev, got.Admission, before.Rev, before.Admission)
			}
			if got := sink.count("session.models_changed"); got != 0 {
				releaseHook()
				t.Fatalf("session.models_changed records = %d, want 0", got)
			}

			releaseHook()
			if err := awaitSignal(t, hib, "Hibernate"); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}

			result, err = s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: beta}})
			if !errors.Is(err, core.ErrSessionClosed) {
				t.Fatalf("Configure after the unload committed = %v, want ErrSessionClosed", err)
			}
			if result.ModelSwitch != nil {
				t.Fatalf("Configure after the unload committed model switch = %+v, want nil", result.ModelSwitch)
			}
			if got := s.LiveState(); got.Model.Chat != "alpha" {
				t.Fatalf("live state after the unload: chat=%q, want alpha", got.Model.Chat)
			}
			if got := sink.count("session.models_changed"); got != 0 {
				t.Fatalf("session.models_changed records = %d, want 0", got)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
		})
	})
}

// blockingClassificationError is a sink failure whose Is method holds the
// error classification at a barrier, so a test can act while the session has
// not yet published the broken state.
type blockingClassificationError struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

// Error describes the refused write.
func (e *blockingClassificationError) Error() string {
	return "the model-change record was refused"
}

// Is reports that the error is not the write-fenced sentinel, after holding
// the classification at the barrier.
func (e *blockingClassificationError) Is(target error) bool {
	e.once.Do(func() { close(e.entered) })
	<-e.release
	return false
}

// TestModelSwitchWriteFailureKeepsUnloadBlocked covers the ordering at a
// failed chat model switch: the admitted switch keeps its unload exclusion
// through error classification and broken-state publication. Hibernate cannot
// commit in that interval, and the broken session refuses a later unload.
func TestModelSwitchWriteFailureKeepsUnloadBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		opts := testOptions(t, scripted(nil), &echoTool{}, sink)
		opts.Model = chatModel("alpha", 16000)
		s := newTestSession(t, opts, core.WithOpening("logged"))
		startRev := s.LiveState().Rev

		writeErr := &blockingClassificationError{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(writeErr.release) }) }
		defer release()
		sink.setBefore(func(rec core.Record) error {
			if rec.Meta().Record == "session.models_changed" {
				return writeErr
			}
			return nil
		})

		type configureOutcome struct {
			result core.ConfigureResult
			err    error
		}
		configured := make(chan configureOutcome, 1)
		go func() {
			result, err := s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: chatModel("beta", 16000)}})
			configured <- configureOutcome{result: result, err: err}
		}()
		awaitSignal(t, writeErr.entered, "the model-switch write failure classification")

		state, err := s.Hibernate(context.Background())
		if !errors.Is(err, core.ErrNotHibernatable) {
			release()
			t.Fatalf("Hibernate during failure classification = %v, want ErrNotHibernatable", err)
		}
		if !hasBlocker(state, core.BlockerOutstandingWrite) {
			release()
			t.Fatalf("Hibernate blockers during classification = %v, want outstanding_write", state.Blockers)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			release()
			t.Fatalf("session.hibernated records during classification = %d, want 0", got)
		}
		if got := s.LiveState(); got.Model.Chat != "alpha" || got.Rev != startRev {
			release()
			t.Fatalf("live state during classification: chat=%q rev=%d, want alpha rev=%d", got.Model.Chat, got.Rev, startRev)
		}

		release()
		outcome := awaitSignal(t, configured, "Configure failure")
		if outcome.err == nil {
			t.Fatal("Configure succeeded, want the models_changed write failure")
		}
		if outcome.result.ModelSwitch == nil || outcome.result.ModelSwitch.To != "beta" {
			t.Fatalf("Configure model switch = %+v, want the applied switch to beta", outcome.result.ModelSwitch)
		}
		if got := sink.count("session.models_changed"); got != 0 {
			t.Fatalf("session.models_changed records = %d, want 0", got)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}
		if got := s.LiveState(); got.Model.Chat != "beta" || got.Rev <= startRev {
			t.Fatalf("live state after the failed switch: chat=%q rev=%d, want beta published after rev %d", got.Model.Chat, got.Rev, startRev)
		}

		state = s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerBroken) {
			t.Fatalf("HibernateState after the failed switch = %+v, want the broken blocker", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrSessionBroken) {
			t.Fatalf("Hibernate after the failed switch = %v, want ErrSessionBroken", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records after the failure = %d, want 0", got)
		}
	})
}
