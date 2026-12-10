package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// The view hands out copies. A hook that mutates what it got back must
// not change the history the model sees, and the next read must see the
// original.

// TestTheViewReturnsDeepCopies covers the rule: the view hands
// out copies, and the nested content and tool payloads are deep-copied on
// access.
func TestTheViewReturnsDeepCopies(t *testing.T) {
	history := core.NewHistoryView([]core.Message{
		{
			Role:   core.RoleAssistant,
			Origin: core.OriginModel,
			ID:     "m1",
			Content: []core.ContentBlock{
				{Kind: core.ContentText, Text: "the answer"},
				{
					Kind:       core.ContentToolCall,
					ToolCallID: "call_1",
					Name:       "bash",
					Arguments:  json.RawMessage(`{"command":"ls"}`),
				},
				{
					Kind: core.ContentThinking,
					Text: "the thinking",
					Provider: &core.ProviderBlock{
						API:  core.APIAnthropicMessages,
						Type: "thinking_signature",
						Data: json.RawMessage(`"sig"`),
					},
				},
			},
		},
	}, nil, nil)

	// The caller mutates everything it got: the message's fields, the
	// content blocks, the raw arguments and the opaque provider payload.
	got := history.Messages()
	got[0].ID = "mutated"
	got[0].Content[0].Text = "mutated"
	got[0].Content[1].Arguments[2] = 'X'
	got[0].Content[2].Provider.Data[1] = 'X'

	// The next read sees the original.
	again := history.Messages()
	if again[0].Text() != "the answer" {
		t.Errorf("the message's text is %q, want %q", again[0].Text(), "the answer")
	}
	if again[0].ID != "m1" {
		t.Errorf("the message's id is %q, want m1", again[0].ID)
	}
	if again[0].Content[0].Text != "the answer" {
		t.Errorf("the first block's text is %q, want %q", again[0].Content[0].Text, "the answer")
	}
	if string(again[0].Content[1].Arguments) != `{"command":"ls"}` {
		t.Errorf("the call's arguments are %s, want the original", again[0].Content[1].Arguments)
	}
	if string(again[0].Content[2].Provider.Data) != `"sig"` {
		t.Errorf("the provider payload is %s, want the original", again[0].Content[2].Provider.Data)
	}
}

// TestTheViewCopiesTheDeliveryNote covers the note: it is part of the
// message, so it is copied with it.
func TestTheViewCopiesTheDeliveryNote(t *testing.T) {
	history := core.NewHistoryView([]core.Message{{
		Role: core.RoleUser,
		Content: []core.ContentBlock{
			{Kind: core.ContentText, Text: "the user typed this"},
		},
		DeliveryNote: &core.DeliveryNote{MessageID: "m6", UpToChars: 12, Text: "the note"},
	}}, nil, nil)

	got := history.Messages()
	got[0].DeliveryNote.Text = "mutated"
	got[0].DeliveryNote.UpToChars = 999

	again := history.Messages()
	if again[0].DeliveryNote.Text != "the note" {
		t.Errorf("the note's text is %q, want %q", again[0].DeliveryNote.Text, "the note")
	}
	if again[0].DeliveryNote.UpToChars != 12 {
		t.Errorf("the note's character count is %d, want 12", again[0].DeliveryNote.UpToChars)
	}
}

// TestTheViewCopiesTheToolResult covers the tool result the view hands
// out: its structured payload is copied too.
func TestTheViewCopiesTheToolResult(t *testing.T) {
	history := core.NewHistoryView(nil, map[string]core.ToolResult{
		"r1": {Text: "the result", Structured: json.RawMessage(`{"count":1}`)},
	}, nil)

	got, ok := history.Result("r1")
	if !ok {
		t.Fatal("the view has no result for r1")
	}
	got.Text = "mutated"
	got.Structured[10] = 'X'

	again, ok := history.Result("r1")
	if !ok {
		t.Fatal("the view has no result for r1")
	}
	if again.Text != "the result" {
		t.Errorf("the result's text is %q, want %q", again.Text, "the result")
	}
	if string(again.Structured) != `{"count":1}` {
		t.Errorf("the result's payload is %s, want the original", again.Structured)
	}
}

// TestTheHistoryCopiesTheMessagesItIsBuiltFrom covers the constructor: a
// caller that changes the slice it passed in does not change the view.
func TestTheHistoryCopiesTheMessagesItIsBuiltFrom(t *testing.T) {
	messages := []core.Message{{
		Role:    core.RoleUser,
		Content: []core.ContentBlock{{Kind: core.ContentText, Text: "the prompt"}},
	}}
	history := core.NewHistoryView(messages, nil, nil)
	messages[0].Content[0].Text = "mutated"

	if got := history.Messages(); got[0].Text() != "the prompt" {
		t.Errorf("the message's text is %q, want %q", got[0].Text(), "the prompt")
	}
}

// resultPeekHook reads one tool result through the view.
type resultPeekHook struct {
	text string
	ok   bool
	seen bool
}

// AfterTurn reads r1 the first time it runs.
func (h *resultPeekHook) AfterTurn(ctx core.HookContext) (core.TurnDecision, error) {
	if !h.seen {
		h.seen = true
		r, ok := ctx.HistoryView.Result("r1")
		h.text, h.ok = r.Text, ok
	}
	return core.TurnDecision{}, nil
}

// TestTheViewCarriesTheToolResult covers the rule: a hook that
// asks the view for a tool result gets the result the call produced.
func TestTheViewCarriesTheToolResult(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"hello"}`)}}},
		{text: "done"},
	})
	tool := &echoTool{result: "echoed"}
	hook := &resultPeekHook{}
	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.AfterTurn = []core.AfterTurnHook{hook}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !hook.ok {
		t.Fatal("the view has no result for r1")
	}
	if want := core.HandleLine("r1", "echo") + "\n" + "echoed"; hook.text != want {
		t.Errorf("the view's result text is %q, want %q", hook.text, want)
	}
}

// TestTheViewReturnsTurnSummariesAsCopies covers the turn summaries: a
// caller that mutates the returned slice, its entries or the calls does
// not change the history's turns.
func TestTheViewReturnsTurnSummariesAsCopies(t *testing.T) {
	history := core.NewHistoryView(nil, nil, []core.TurnSummary{{
		Index: 1,
		Calls: []core.ToolCallSummary{{Handle: "r1", Tool: "bash"}},
	}})

	got := history.Turns()
	got[0].Index = 99
	got[0].Calls[0].Handle = "mutated"
	got[0].Calls = append(got[0].Calls, core.ToolCallSummary{Handle: "extra"})

	again := history.Turns()
	if again[0].Index != 1 {
		t.Errorf("the turn's index is %d, want 1", again[0].Index)
	}
	if len(again[0].Calls) != 1 || again[0].Calls[0].Handle != "r1" {
		t.Errorf("the turn's calls are %+v, want one call r1", again[0].Calls)
	}
}

// TestTheViewOrderMatchesTheRequestOrder covers the rule: the view
// a hook reads is the model's history in the order the request sends it.
func TestTheViewOrderMatchesTheRequestOrder(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "done"}, {text: "done"}})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	var mu sync.Mutex
	var histories [][]core.Message
	opts.AfterTurn = []core.AfterTurnHook{afterTurnFunc(func(ctx core.HookContext) (core.TurnDecision, error) {
		mu.Lock()
		histories = append(histories, ctx.HistoryView.Messages())
		mu.Unlock()
		return core.TurnDecision{}, nil
	})}
	s := newTestSession(t, opts)
	runSession(t, s, "one")
	runSession(t, s, "two")

	mu.Lock()
	view := histories[1]
	mu.Unlock()
	req := tr.Requests()[1].Messages
	if len(view) < len(req) {
		t.Fatalf("the view holds %d messages, the request %d", len(view), len(req))
	}
	view = view[:len(req)]
	for i := range req {
		if req[i].Role != view[i].Role || req[i].Text() != view[i].Text() {
			t.Fatalf("the view and request differ at %d: view=%s:%q request=%s:%q", i, view[i].Role, view[i].Text(), req[i].Role, req[i].Text())
		}
	}
}

// TestATurnSummaryNamesItsMessageRange covers the contract a compaction
// strategy reads: a turn summary names the turn's own messages in the
// view, so a strategy can size a turn and read what it said.
func TestATurnSummaryNamesItsMessageRange(t *testing.T) {
	tr := scripted([]fakeResponse{
		{text: "the first reply", calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "the answer"},
	})
	opts := testOptions(t, tr, &echoTool{result: "the output"}, &recordingSink{})
	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	view := core.SessionView(s)
	messages := view.Messages()
	turns := view.Turns()
	if len(turns) < 1 {
		t.Fatalf("the view reports %d turns, want at least 1", len(turns))
	}
	first := turns[0]
	if first.Removed {
		t.Fatalf("the view reports the first turn as removed")
	}
	if first.Start < 0 || first.End > len(messages) || first.Start >= first.End {
		t.Fatalf("the first turn's range is %d to %d of %d messages", first.Start, first.End, len(messages))
	}
	got := messages[first.Start:first.End]
	if !strings.Contains(got[0].Text(), "the first reply") {
		t.Errorf("the turn's range starts at %q, want the model's reply", got[0].Text())
	}
	result := got[len(got)-1]
	found := false
	for _, c := range result.Content {
		if c.Kind == core.ContentToolResult && strings.Contains(c.Text, "the output") {
			found = true
		}
	}
	if !found {
		t.Errorf("the turn's range ends at %+v, want the tool's result", result.Content)
	}
}
