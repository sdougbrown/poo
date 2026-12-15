package claudeagent

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/sdougbrown/poo/core"
)

type wireBlock struct {
	Type   string           `json:"type"`
	Text   string           `json:"text,omitempty"`
	Source *wireImageSource `json:"source,omitempty"`
}

type wireImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type userEvent struct {
	Type            string       `json:"type"`
	SessionID       string       `json:"session_id"`
	ParentToolUseID *string      `json:"parent_tool_use_id"`
	Message         wireUserTurn `json:"message"`
}

type wireUserTurn struct {
	Role    string      `json:"role"`
	Content []wireBlock `json:"content"`
}

type mcpContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type toolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError"`
}

func splitSystem(messages []core.Message) (string, []core.Message) {
	var parts []string
	conv := make([]core.Message, 0, len(messages))
	for _, m := range messages {
		if m.Role == core.RoleSystem {
			for _, b := range m.Content {
				if b.Kind == core.ContentText && b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			continue
		}
		conv = append(conv, m)
	}
	return strings.Join(parts, "\n\n"), conv
}

type fpBlock struct {
	Kind       core.ContentKind `json:"kind"`
	Text       string           `json:"text,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Name       string           `json:"name,omitempty"`
	Arguments  string           `json:"arguments,omitempty"`
	IsError    bool             `json:"is_error,omitempty"`
	MediaType  string           `json:"media_type,omitempty"`
	DataHash   string           `json:"data_hash,omitempty"`
}

type fpMessage struct {
	Role         core.Role          `json:"role"`
	Content      []fpBlock          `json:"content"`
	DeliveryNote *core.DeliveryNote `json:"delivery_note,omitempty"`
	Partial      bool               `json:"partial,omitempty"`
	Cause        core.Cause         `json:"cause,omitempty"`
}

func fingerprints(messages []core.Message) []string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = hashMessage(m)
	}
	return out
}

func hashMessage(m core.Message) string {
	blocks := make([]fpBlock, 0, len(m.Content))
	for _, b := range m.Content {
		fb := fpBlock{
			Kind:       b.Kind,
			Text:       b.Text,
			ToolCallID: b.ToolCallID,
			Name:       b.Name,
			Arguments:  string(b.Arguments),
			IsError:    b.IsError,
			MediaType:  b.MediaType,
		}
		if len(b.Data) > 0 {
			sum := sha256.Sum256(b.Data)
			fb.DataHash = hex.EncodeToString(sum[:])
		}
		blocks = append(blocks, fb)
	}
	encoded, _ := json.Marshal(fpMessage{
		Role:         m.Role,
		Content:      blocks,
		DeliveryNote: m.DeliveryNote,
		Partial:      m.Partial,
		Cause:        m.Cause,
	})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func renderUserBlocks(messages []core.Message) ([]wireBlock, error) {
	var blocks []wireBlock
	for _, m := range messages {
		if m.Role != core.RoleUser {
			return nil, fmt.Errorf("claudeagent: a %s message cannot ride a new user turn", m.Role)
		}
		for _, b := range m.Content {
			switch b.Kind {
			case core.ContentText:
				if b.Text != "" {
					blocks = append(blocks, wireBlock{Type: "text", Text: b.Text})
				}
			case core.ContentImage:
				blocks = append(blocks, imageBlock(b.MediaType, b.Data))
			default:
				return nil, &core.ProviderError{
					Kind:    core.ProviderKindInvalidRequest,
					Message: fmt.Sprintf("a %s block cannot ride a cli_agent turn", b.Kind),
				}
			}
		}
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("claudeagent: the request carries no new user content")
	}
	return blocks, nil
}

func imageBlock(mediaType string, data []byte) wireBlock {
	return wireBlock{
		Type: "image",
		Source: &wireImageSource{
			Type:      "base64",
			MediaType: mediaType,
			Data:      base64.StdEncoding.EncodeToString(data),
		},
	}
}

type imageCollector struct {
	blocks []wireBlock
}

func (c *imageCollector) write(b *strings.Builder, block core.ContentBlock) {
	c.blocks = append(c.blocks, imageBlock(block.MediaType, block.Data))
	fmt.Fprintf(b, "[image %d: %s]\n", len(c.blocks), block.MediaType)
}

func renderResetBlocks(conv []core.Message) ([]wireBlock, error) {
	lastAssistant := -1
	for i := range conv {
		if conv[i].Role == core.RoleAssistant {
			lastAssistant = i
		}
	}
	history := []core.Message(nil)
	current := conv
	if lastAssistant >= 0 {
		history = conv[:lastAssistant+1]
		current = conv[lastAssistant+1:]
	}
	if len(current) == 0 {
		return nil, fmt.Errorf("claudeagent: the request carries no new messages")
	}
	var blocks []wireBlock
	var images imageCollector
	if len(history) > 0 {
		var b strings.Builder
		b.WriteString("<conversation-checkpoint>\n")
		b.WriteString("Prior conversation for context. Continue from the message after this checkpoint.\n")
		for _, m := range history {
			b.WriteString("\n")
			writeMessage(&b, m, &images)
		}
		b.WriteString("\n</conversation-checkpoint>")
		blocks = append(blocks, wireBlock{Type: "text", Text: b.String()})
	}
	if hasToolContent(current) {
		var b strings.Builder
		if len(history) > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("<tool-results>\n")
		for _, m := range current {
			switch m.Role {
			case core.RoleTool, core.RoleUser:
				for _, block := range m.Content {
					switch block.Kind {
					case core.ContentToolResult:
						fmt.Fprintf(&b, "<tool-result id=%q is_error=%q>\n%s\n</tool-result>\n", block.ToolCallID, strconv.FormatBool(block.IsError), block.Text)
					case core.ContentImage:
						images.write(&b, block)
					case core.ContentText:
						if block.Text != "" {
							b.WriteString(block.Text)
							b.WriteString("\n")
						}
					}
				}
			case core.RoleAssistant:
				writeMessage(&b, m, &images)
			}
		}
		b.WriteString("</tool-results>\nContinue from these tool results.")
		blocks = append(blocks, wireBlock{Type: "text", Text: b.String()})
		return append(blocks, images.blocks...), nil
	}
	blocks = append(blocks, images.blocks...)
	userBlocks, err := renderUserBlocks(current)
	if err != nil {
		return nil, err
	}
	blocks = append(blocks, userBlocks...)
	return blocks, nil
}

func hasToolContent(messages []core.Message) bool {
	for _, m := range messages {
		if m.Role == core.RoleTool {
			return true
		}
		for _, b := range m.Content {
			if b.Kind == core.ContentToolResult {
				return true
			}
		}
	}
	return false
}

func writeMessage(b *strings.Builder, m core.Message, images *imageCollector) {
	switch m.Role {
	case core.RoleUser:
		b.WriteString("<user>\n")
		writeBlocks(b, m.Content, images)
		b.WriteString("\n</user>")
	case core.RoleAssistant:
		b.WriteString("<assistant>\n")
		writeBlocks(b, m.Content, images)
		b.WriteString("\n</assistant>")
	case core.RoleTool:
		writeBlocks(b, m.Content, images)
	default:
		writeBlocks(b, m.Content, images)
	}
}

func writeBlocks(b *strings.Builder, blocks []core.ContentBlock, images *imageCollector) {
	for _, c := range blocks {
		switch c.Kind {
		case core.ContentText:
			if c.Text != "" {
				b.WriteString(c.Text)
			}
		case core.ContentToolCall:
			fmt.Fprintf(b, "<tool-call id=%q name=%q>\n%s\n</tool-call>\n", c.ToolCallID, c.Name, string(c.Arguments))
		case core.ContentToolResult:
			fmt.Fprintf(b, "<tool-result id=%q is_error=%q>\n%s\n</tool-result>\n", c.ToolCallID, strconv.FormatBool(c.IsError), c.Text)
		case core.ContentImage:
			images.write(b, c)
		case core.ContentAudio:
			fmt.Fprintf(b, "[audio %s]\n", c.MediaType)
		}
	}
}

func toolResultsFromMessages(messages []core.Message) (map[string]toolResult, error) {
	results := map[string]*toolResult{}
	order := []string{}
	current := ""
	for _, m := range messages {
		current = ""
		for _, b := range m.Content {
			switch b.Kind {
			case core.ContentToolResult:
				id := b.ToolCallID
				if id == "" {
					return nil, fmt.Errorf("claudeagent: a tool result carries no call id")
				}
				tr := &toolResult{IsError: b.IsError}
				if b.Text != "" {
					tr.Content = append(tr.Content, mcpContent{Type: "text", Text: b.Text})
				}
				if _, exists := results[id]; !exists {
					order = append(order, id)
				}
				results[id] = tr
				current = id
			case core.ContentImage:
				if current == "" {
					continue
				}
				results[current].Content = append(results[current].Content, mcpContent{
					Type:     "image",
					Data:     base64.StdEncoding.EncodeToString(b.Data),
					MimeType: b.MediaType,
				})
			case core.ContentAudio:
				if current == "" {
					continue
				}
				results[current].Content = append(results[current].Content, mcpContent{
					Type: "text",
					Text: fmt.Sprintf("[audio attachment %s omitted]", b.MediaType),
				})
			case core.ContentText:
				if current != "" && b.Text != "" {
					results[current].Content = append(results[current].Content, mcpContent{Type: "text", Text: b.Text})
				}
			default:
				return nil, fmt.Errorf("claudeagent: a %s block cannot ride a tool result", b.Kind)
			}
		}
	}
	out := make(map[string]toolResult, len(results))
	for _, id := range order {
		tr := results[id]
		if len(tr.Content) == 0 {
			tr.Content = append(tr.Content, mcpContent{Type: "text", Text: ""})
		}
		out[id] = *tr
	}
	return out, nil
}

func buildTools(specs []core.ToolSpec) ([]mcpTool, map[string]string, string) {
	tools := make([]mcpTool, 0, len(specs))
	names := map[string]string{}
	seen := map[string]bool{}
	for _, spec := range specs {
		if spec.Name == "" {
			continue
		}
		exposed := exposeToolName(spec.Name)
		if seen[exposed] {
			sum := sha256.Sum256([]byte(spec.Name + "\x00" + spec.Description))
			exposed = exposed[:min(len(exposed), 55)] + "_" + hex.EncodeToString(sum[:4])
		}
		seen[exposed] = true
		names[exposed] = spec.Name
		schema := json.RawMessage(bytes.TrimSpace(spec.Schema))
		if len(schema) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, mcpTool{
			Name:        exposed,
			Description: spec.Description,
			InputSchema: schema,
		})
	}
	encoded, _ := json.Marshal(tools)
	sum := sha256.Sum256(encoded)
	return tools, names, hex.EncodeToString(sum[:])
}

func exposeToolName(name string) string {
	if validMCPName(name) {
		return name
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	sum := sha256.Sum256([]byte(name))
	cleaned := b.String()
	if cleaned == "" {
		cleaned = "tool"
	}
	if len(cleaned) > 55 {
		cleaned = cleaned[:55]
	}
	return cleaned + "_" + hex.EncodeToString(sum[:4])
}

func validMCPName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
