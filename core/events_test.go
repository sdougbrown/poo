package core_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// deltaTransport answers with a fixed set of stream events.
type deltaTransport struct {
	events []core.StreamItem
}

// Stream hands out the fixed events.
func (t *deltaTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	return &fakeReader{events: t.events}, core.Rendered{API: core.APIChatCompletions}, nil
}

// Fork is not implemented by the fake.
func (t *deltaTransport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	return nil, errNoFork
}

// TestMessageDeltaCarriesItsFragment covers the streaming event: every
// delta carries the fragment's text, so a client can display it and
// reconstruct the message across several multi-byte fragments.
func TestMessageDeltaCarriesItsFragment(t *testing.T) {
	tr := &deltaTransport{events: []core.StreamItem{
		{Kind: "delta", Delta: &core.Delta{Kind: "thinking", Text: "rea"}},
		{Kind: "delta", Delta: &core.Delta{Kind: "thinking", Text: "soning 🐈"}},
		{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "hel"}},
		{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "lo "}},
		{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "🐈!"}},
		{Kind: "finish", FinishReason: core.FinishStop},
	}}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}))
	runSession(t, s, "start")

	text := map[string]string{}
	for _, ev := range s.Events() {
		if ev.Name != core.EventMessageDelta {
			continue
		}
		fragment, ok := ev.Payload["text"].(string)
		if !ok {
			t.Fatalf("message.delta has no text: %v", ev.Payload)
		}
		kind, _ := ev.Payload["kind"].(string)
		text[kind] += fragment
	}
	if got, want := text["text"], "hello 🐈!"; got != want {
		t.Errorf("the text deltas reconstruct %q, want %q", got, want)
	}
	if got, want := text["thinking"], "reasoning 🐈"; got != want {
		t.Errorf("the thinking deltas reconstruct %q, want %q", got, want)
	}
}
