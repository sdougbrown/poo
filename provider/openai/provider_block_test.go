package openai_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

// providerMessage is an assistant message with one visible block and one
// provider block of its own.
func providerMessage(block core.ProviderBlock) core.Message {
	return core.Message{
		Role: core.RoleAssistant,
		Content: []core.ContentBlock{
			{Kind: core.ContentText, Text: "visible"},
			{Kind: core.ContentProvider, Provider: &block},
		},
	}
}

func providerRequest(block core.ProviderBlock) core.ChatRequest {
	return core.ChatRequest{
		Model:     "m",
		MaxTokens: 16,
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hi"), providerMessage(block)},
	}
}

func rawData(s string) json.RawMessage { return json.RawMessage(s) }

// TestAnOptionalForeignBlockIsOmitted covers a provider block for another
// API that the request does not need.
func TestAnOptionalForeignBlockIsOmitted(t *testing.T) {
	srv := newForkServer(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	block := core.ProviderBlock{API: core.APIResponses, Type: "reasoning", Data: rawData(`"secret-payload"`)}
	reader, _, err := tr.Stream(context.Background(), providerRequest(block))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if len(srv.bodies) != 1 {
		t.Fatalf("the server received %d bodies, want 1", len(srv.bodies))
	}
	var sent struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(srv.bodies[0]), &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Messages) != 2 || sent.Messages[1].Content != "visible" {
		t.Errorf("the sent messages are %+v, want the visible text alone", sent.Messages)
	}
	if contains(srv.bodies[0], "secret-payload") {
		t.Errorf("the body carries the foreign payload: %s", srv.bodies[0])
	}
}

// TestARequiredForeignBlockFailsTheRequest covers a provider block for
// another API that the request cannot do without.
func TestARequiredForeignBlockFailsTheRequest(t *testing.T) {
	srv := newForkServer(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	block := core.ProviderBlock{API: core.APIResponses, Type: "compaction", Data: rawData(`{}`), Required: true}

	_, _, err := tr.Stream(context.Background(), providerRequest(block))
	assertSessionIncompatible(t, err)
	if len(srv.bodies) != 0 {
		t.Errorf("the server received %d bodies, want none", len(srv.bodies))
	}

	// A fork's appended messages follow the same rule.
	_, rendered, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	_, err = tr.Fork(context.Background(), rendered, []core.Message{providerMessage(block)}, 16, core.ForkOptions{})
	assertSessionIncompatible(t, err)
}

// A required block on a thinking block's companion is checked as well.
func TestARequiredForeignCompanionFailsTheRequest(t *testing.T) {
	tr := openai.New(openai.Options{Endpoint: "http://127.0.0.1:1", Model: "m"})
	block := core.ProviderBlock{API: core.APIAnthropicMessages, Type: "thinking_signature", Data: rawData(`"sig"`), Required: true}
	req := core.ChatRequest{Model: "m", MaxTokens: 16, Messages: []core.Message{{
		Role: core.RoleAssistant,
		Content: []core.ContentBlock{
			{Kind: core.ContentThinking, Text: "hmm", Provider: &block},
		},
	}}}
	_, _, err := tr.Stream(context.Background(), req)
	assertSessionIncompatible(t, err)
}

// TestAChatCompletionsBlockIsOmittedOnlyWhenOptional covers the
// transport's own API: the wire has no field for opaque data, so an
// optional block is left out and a required one fails the request.
func TestAChatCompletionsBlockIsOmittedOnlyWhenOptional(t *testing.T) {
	srv := newForkServer(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	optional := core.ProviderBlock{API: core.APIChatCompletions, Type: "x", Data: rawData(`"own-payload"`)}
	reader, _, err := tr.Stream(context.Background(), providerRequest(optional))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	reader.Close()
	if contains(srv.bodies[0], "own-payload") {
		t.Errorf("the body carries the payload: %s", srv.bodies[0])
	}

	required := optional
	required.Required = true
	_, _, err = tr.Stream(context.Background(), providerRequest(required))
	assertSessionIncompatible(t, err)
}

// TestARequiredBlockAfterAToolResultFailsTheRequest covers a block that
// follows a tool result in the same message.
func TestARequiredBlockAfterAToolResultFailsTheRequest(t *testing.T) {
	srv := newForkServer(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	block := core.ProviderBlock{API: core.APIResponses, Type: "compaction", Data: rawData(`{}`), Required: true}
	msg := core.Message{Role: core.RoleTool, Content: []core.ContentBlock{
		{Kind: core.ContentToolResult, ToolCallID: "c1", Text: "out"},
		{Kind: core.ContentProvider, Provider: &block},
	}}

	_, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16, Messages: []core.Message{msg}})
	assertSessionIncompatible(t, err)

	_, rendered, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	_, err = tr.Fork(context.Background(), rendered, []core.Message{msg}, 16, core.ForkOptions{})
	assertSessionIncompatible(t, err)
}

func assertSessionIncompatible(t *testing.T, err error) {
	t.Helper()
	var pe *core.ProviderError
	if !errors.As(err, &pe) {
		t.Fatalf("the error is %v, want a provider error", err)
	}
	if pe.Kind != core.ProviderKindSessionIncompatible {
		t.Errorf("the kind is %q, want session_incompatible", pe.Kind)
	}
	if pe.Retryable() {
		t.Error("a session incompatibility is retryable, want terminal")
	}
}
