// fakeclaude is a scripted stand-in for the Claude Code CLI.
//
// It speaks the subset of the CLI's stream-json protocol the
// claudeagent transport reads: user messages in on stdin, then a
// system/init event, one assistant message, and a result event on
// stdout. Behavior is scripted through the environment so a test writes
// a transcript without a real CLI or a real login:
//
//	FAKE_CLAUDE_STATE     directory for session files and launch records
//	FAKE_CLAUDE_REPLY     the assistant's text (default: a turn count
//	                      that proves resume carried history)
//	FAKE_CLAUDE_THINKING  a thinking block to emit before the text
//	FAKE_CLAUDE_TOOL_USE  JSON {"id","name","input"} of a tool call to
//	                      emit before the text (no MCP round trip)
//	FAKE_CLAUDE_SUBTYPE   the result's subtype (default "success")
//	FAKE_CLAUDE_IS_ERROR  "1" marks the result an error
//	FAKE_CLAUDE_INIT      the session id the init event names
//	FAKE_CLAUDE_HANG      "1" exits after init without a result
//
// Session files record the user messages a session has received, so a
// process resumed with -resume sees the earlier turns: the transport's
// resume bookkeeping is tested against state a previous process wrote,
// not against memory.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type contentBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Thinking string          `json:"thinking,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
}

type userMessage struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}

type envelope struct {
	Type    string      `json:"type"`
	Message userMessage `json:"message"`
}

func main() {
	model := flag.String("model", "", "")
	effort := flag.String("effort", "", "")
	sessionID := flag.String("session-id", "", "")
	resume := flag.String("resume", "", "")
	mcpConfig := flag.String("mcp-config", "", "")
	appendSystem := flag.String("append-system-prompt", "", "")
	settingSources := flag.String("setting-sources", "", "")
	maxTurns := flag.String("max-turns", "", "")
	printMode := flag.Bool("p", false, "")
	verbose := flag.Bool("verbose", false, "")
	outputFormat := flag.String("output-format", "", "")
	inputFormat := flag.String("input-format", "", "")
	replay := flag.Bool("replay-user-messages", false, "")
	_ = replay
	flag.Parse()

	_ = model
	_ = effort
	_ = mcpConfig
	_ = appendSystem
	_ = maxTurns
	_ = printMode
	_ = verbose
	_ = outputFormat

	state := os.Getenv("FAKE_CLAUDE_STATE")
	if state != "" {
		launches, err := json.Marshal(map[string]string{
			"args":                 strings.Join(os.Args[1:], " "),
			"session_id":           *sessionID,
			"resume":               *resume,
			"append_system_prompt": *appendSystem,
			"setting_sources":      *settingSources,
			"input_format":         *inputFormat,
		})
		if err == nil {
			_ = os.WriteFile(filepath.Join(state, "last_launch.json"), launches, 0o644)
		}
	}

	id := *resume
	if id == "" {
		id = *sessionID
	}
	if init := os.Getenv("FAKE_CLAUDE_INIT"); init != "" {
		id = init
	}
	if id == "" {
		id = "fake-session"
	}

	// Read the turn's user messages; record each in the session file.
	var turns []string
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var env envelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			continue
		}
		for _, block := range env.Message.Content {
			if block.Type == "text" {
				turns = append(turns, block.Text)
			}
		}
	}
	seen := turns
	if state != "" {
		path := filepath.Join(state, "sessions", id+".txt")
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if prior, err := os.ReadFile(path); err == nil && *resume != "" {
			seen = append(strings.Split(strings.TrimRight(string(prior), "\n"), "\n"), turns...)
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			for _, turn := range turns {
				fmt.Fprintln(f, turn)
			}
			f.Close()
		}
	}

	emit := func(v any) {
		encoded, err := json.Marshal(v)
		if err != nil {
			return
		}
		fmt.Println(string(encoded))
	}

	emit(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": id,
		"model":      *model,
		"tools":      []string{},
	})

	if os.Getenv("FAKE_CLAUDE_HANG") == "1" {
		// A CLI that dies after init: a stream that breaks without a
		// result event.
		os.Exit(3)
	}

	if os.Getenv("FAKE_CLAUDE_GARBAGE") == "1" {
		// A line the transport cannot decode, which it logs and skips.
		fmt.Println("not json")
	}

	var content []contentBlock
	if thinking := os.Getenv("FAKE_CLAUDE_THINKING"); thinking != "" {
		content = append(content, contentBlock{Type: "thinking", Thinking: thinking})
	}
	if tool := os.Getenv("FAKE_CLAUDE_TOOL_USE"); tool != "" {
		var call struct {
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal([]byte(tool), &call) == nil {
			content = append(content, contentBlock{Type: "tool_use", ID: call.ID, Name: call.Name, Input: call.Input})
		}
	}
	reply := os.Getenv("FAKE_CLAUDE_REPLY")
	if reply == "" {
		reply = fmt.Sprintf("I have seen %d of your messages", len(seen))
	}
	content = append(content, contentBlock{Type: "text", Text: reply})
	emit(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"id":      "msg_fake",
			"role":    "assistant",
			"model":   *model,
			"content": content,
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5},
		},
	})

	// A replayed tool result (--replay-user-messages), echoing the
	// tool_use block back with its result.
	if result := os.Getenv("FAKE_CLAUDE_TOOL_RESULT"); result != "" {
		emit(map[string]any{
			"type": "user",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": "toolu_1",
						"content":     []map[string]string{{"type": "text", "text": result}},
					},
				},
			},
		})
	}

	subtype := os.Getenv("FAKE_CLAUDE_SUBTYPE")
	if subtype == "" {
		subtype = "success"
	}
	emit(map[string]any{
		"type":    "result",
		"subtype": subtype,
		"is_error": subtype != "success",
		"result":         reply,
		"session_id":     id,
		"num_turns":      1,
		"total_cost_usd": 0,
		"usage": map[string]any{
			"input_tokens":              110,
			"output_tokens":             25,
			"cache_read_input_tokens":   90,
			"cache_creation_input_tokens": 0,
		},
	})
}
