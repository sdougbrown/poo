package anthropic

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// Message is the wire shape of one message: a role and its content blocks.
//
// The Messages API alternates user and assistant messages, and a tool's
// result is the user message that answers the assistant message whose blocks
// asked for the tool.
type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

// Block is one content block of a message.
//
// The API's blocks are one of a few kinds, each with its own fields; the
// kinds are told apart by Type, and the fields a kind does not carry stay
// empty.
type Block struct {
	Type string `json:"type"`
	// Text is the text of a text block.
	Text string `json:"text,omitempty"`
	// Thinking is the thinking of a thinking block, in the field the API
	// names for it, and Signature is the signature that block carries.
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	// CacheControl marks the block as a prompt-cache breakpoint.
	CacheControl *CacheControl `json:"cache_control,omitempty"`
	// ID and Name carry a tool use, and Input holds its arguments.
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// ToolUseID names the call a tool result answers, and Content holds the
	// result itself. IsError marks a result the model must see as a
	// failure.
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   any    `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	// Source is the attachment of an image or a document block.
	Source *Source `json:"source,omitempty"`
}

// Source is an attachment's bytes, in the only form the API takes them.
type Source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// Messages turns core messages into the wire shape, and returns the system
// prompt the messages carry.
//
// The system prompt travels in the request's own field, above the messages
// the API alternates. A tool's result is the user message that answers the
// call, and one assistant message's calls take one answer: the results a
// batch returns arrive as consecutive tool messages, and they merge into the
// one user message that answers them, because the API alternates roles and
// takes no two user messages in a row. The thinking the model did rides back
// as a thinking block with its signature, because a request that answers its
// own thinking must return it unchanged.
func Messages(msgs []core.Message) ([]Message, string, error) {
	var system []string
	out := make([]Message, 0, len(msgs))
	// answers is the index of the user message the tool results are
	// accumulating into, or -1 when the last message is not one.
	answers := -1
	for _, m := range msgs {
		switch m.Role {
		case core.RoleSystem:
			text, err := systemText(m)
			if err != nil {
				return nil, "", err
			}
			system = append(system, text)
			continue
		case core.RoleUser, core.RoleAssistant:
		case core.RoleTool:
			blocks, err := blocks(m)
			if err != nil {
				return nil, "", err
			}
			if len(blocks) == 0 {
				continue
			}
			// The results a batch returned answer one assistant message,
			// so the ones that follow the first ride in the message it
			// opened: two user messages in a row are a request the API
			// refuses. A history that opens with a result has no message
			// to add to, so the result opens one.
			if len(out) > 0 && answers == len(out)-1 {
				out[answers].Content = mergeToolAnswerBlocks(out[answers].Content, blocks)
				continue
			}
			out = append(out, Message{Role: "user", Content: blocks})
			answers = len(out) - 1
			continue
		default:
			return nil, "", &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: fmt.Sprintf("the Messages API carries no %q role", m.Role),
			}
		}
		blocks, err := blocks(m)
		if err != nil {
			return nil, "", err
		}
		if len(blocks) == 0 {
			// A message the wire cannot spell is dropped rather than
			// refused: an empty user message between the turns is one the
			// API refuses, and the history around it says what it said.
			continue
		}
		out = append(out, Message{Role: string(m.Role), Content: blocks})
		answers = -1
	}
	return out, strings.Join(system, "\n\n"), nil
}

// mergeToolAnswerBlocks merges consecutive tool-answer blocks into one user
// message while keeping every tool_result block ahead of trailing top-level
// attachments (such as document blocks), preserving order within each group.
func mergeToolAnswerBlocks(existing, added []Block) []Block {
	merged := make([]Block, 0, len(existing)+len(added))
	var trailing []Block
	for _, b := range existing {
		if b.Type == "tool_result" {
			merged = append(merged, b)
		} else {
			trailing = append(trailing, b)
		}
	}
	for _, b := range added {
		if b.Type == "tool_result" {
			merged = append(merged, b)
		} else {
			trailing = append(trailing, b)
		}
	}
	return append(merged, trailing...)
}

// systemText collects a system message's text.
func systemText(m core.Message) (string, error) {
	var parts []string
	for _, c := range m.Content {
		if c.Provider != nil {
			if err := transport.CarryError(core.APIAnthropicMessages, false, c.Provider); err != nil {
				return "", err
			}
		}
		if c.Kind != core.ContentText {
			return "", &core.ProviderError{
				Kind:    core.ProviderKindInvalidRequest,
				Message: "the system prompt carries a block the Messages API cannot spell",
			}
		}
		parts = append(parts, c.Text)
	}
	return strings.Join(parts, "\n\n"), nil
}

// blocks turns one message's content into wire blocks.
func blocks(m core.Message) ([]Block, error) {
	var out []Block
	var pending []Block
	for i := 0; i < len(m.Content); i++ {
		c := m.Content[i]
		// A thinking block's own companion is its signature, which the
		// block carries. Every other companion — and a thinking block's
		// companion when it belongs to another API — is data the Messages
		// request has no place for.
		if c.Provider != nil && !(c.Kind == core.ContentThinking && c.Provider.API == core.APIAnthropicMessages) {
			if err := transport.CarryError(core.APIAnthropicMessages, false, c.Provider); err != nil {
				return nil, err
			}
		}
		switch c.Kind {
		case core.ContentText:
			out = append(out, Block{Type: "text", Text: c.Text})
		case core.ContentThinking:
			out = append(out, thinkingBlock(c))
		case core.ContentToolCall:
			out = append(out, Block{Type: "tool_use", ID: c.ToolCallID, Name: c.Name, Input: c.Arguments})
		case core.ContentToolResult:
			// The result is a block of the user message that answers the
			// call. A result that follows results goes in the same message,
			// because one assistant message's calls take one answer.
			//
			// The attachments that follow the result in the same message
			// are its own, so they ride inside the result's content array:
			// a reader of the user message sees each picture beside the
			// result it belongs to rather than pooled after every result.
			var attachments []Block
			j := i + 1
			for ; j < len(m.Content); j++ {
				next := m.Content[j]
				if next.Kind != core.ContentImage && next.Kind != core.ContentAudio {
					break
				}
				if next.Provider != nil {
					if err := transport.CarryError(core.APIAnthropicMessages, false, next.Provider); err != nil {
						return nil, err
					}
				}
				block, ok := attachment(next)
				if !ok {
					continue
				}
				// Messages API tool_result content accepts text and image
				// blocks, not document blocks (such as PDFs). Leave document
				// blocks on the top-level pending list so they ride beside
				// the tool_result as before.
				if block.Type == "document" {
					pending = append(pending, block)
					continue
				}
				attachments = append(attachments, block)
			}
			i = j - 1
			result := Block{
				Type:      "tool_result",
				ToolUseID: c.ToolCallID,
				Content:   c.Text,
				IsError:   c.IsError,
			}
			if len(attachments) > 0 {
				content := make([]Block, 0, len(attachments)+1)
				if c.Text != "" {
					content = append(content, Block{Type: "text", Text: c.Text})
				}
				content = append(content, attachments...)
				result.Content = content
			}
			out = append(out, result)
		case core.ContentImage, core.ContentAudio:
			block, ok := attachment(c)
			if !ok {
				continue
			}
			pending = append(pending, block)
		}
	}
	// An attachment rides after the blocks of its own message: the API
	// takes one anywhere, and the last place is where a reader of the body
	// finds it beside the text it answers.
	return append(out, pending...), nil
}

// thinkingBlock turns a thinking block and its signature companion into the
// one block the API expects.
func thinkingBlock(c core.ContentBlock) Block {
	block := Block{Type: "thinking", Thinking: c.Text}
	if c.Provider != nil && c.Provider.API == core.APIAnthropicMessages && len(c.Provider.Data) > 0 {
		var signature string
		if err := json.Unmarshal(c.Provider.Data, &signature); err == nil {
			block.Signature = signature
		}
	}
	return block
}

// attachment turns a core attachment into an image or a document block.
//
// The API takes an image by its media type and a PDF as a document. Sound it
// does not take, so an audio block is left out and the message says what it
// said without it.
func attachment(c core.ContentBlock) (Block, bool) {
	if c.Kind == core.ContentAudio {
		return Block{}, false
	}
	kind := "image"
	if c.MediaType == "application/pdf" {
		kind = "document"
	}
	return Block{
		Type: kind,
		Source: &Source{
			Type:      "base64",
			MediaType: c.MediaType,
			Data:      base64.StdEncoding.EncodeToString(c.Data),
		},
	}, true
}
