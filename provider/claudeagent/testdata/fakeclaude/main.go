// fakeclaude is a scripted stand-in for the Claude Code CLI. It speaks the
// stream-json control protocol and is driven by environment variables.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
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
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Response  json.RawMessage `json:"response"`
	Message   *userMessage    `json:"message"`
}

type request struct {
	Subtype    string          `json:"subtype"`
	ServerName string          `json:"server_name"`
	Message    json.RawMessage `json:"message"`
}

type rpc struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type toolCallSpec struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type state struct {
	stateDir     string
	seen         int
	tools        []map[string]any
	toolCalls    []toolCallSpec
	toolResults  map[string]string
	waitingTools bool
	toolsUsed    bool
	mcpReady     bool
	pendingUser  *userMessage
}

func main() {
	flag.String("model", "", "")
	flag.String("effort", "", "")
	flag.String("output-format", "", "")
	flag.String("input-format", "", "")
	flag.String("permission-mode", "", "")
	flag.String("allowedTools", "", "")
	flag.String("tools", "", "")
	flag.String("setting-sources", "", "")
	flag.String("session-id", "", "")
	flag.String("resume", "", "")
	flag.String("mcp-config", "", "")
	flag.String("max-turns", "", "")
	flag.String("append-system-prompt", "", "")
	flag.Bool("p", false, "")
	flag.Bool("verbose", false, "")
	flag.Bool("safe-mode", false, "")
	flag.Bool("strict-mcp-config", false, "")
	flag.Bool("disable-slash-commands", false, "")
	flag.Bool("no-session-persistence", false, "")
	flag.Bool("include-partial-messages", false, "")
	flag.Bool("replay-user-messages", false, "")
	flag.Parse()

	st := &state{
		stateDir:    os.Getenv("FAKE_CLAUDE_STATE"),
		toolResults: map[string]string{},
	}
	version := os.Getenv("FAKE_CLAUDE_VERSION")
	if version == "" {
		version = "2.1.346"
	}
	if st.stateDir != "" {
		recordLaunch(st.stateDir, version)
	}

	out := bufio.NewWriter(os.Stdout)
	emit := func(v any) {
		encoded, err := json.Marshal(v)
		if err != nil {
			return
		}
		out.Write(encoded)
		out.WriteByte('\n')
		out.Flush()
	}
	send := func(v any) { emit(v) }
	respond := func(requestID string, payload any) {
		send(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": requestID,
				"response":   payload,
			},
		})
	}
	respondError := func(requestID, message string) {
		send(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "error",
				"request_id": requestID,
				"error":      message,
			},
		})
	}
	requestMCP := func(requestID, method string, params any) {
		msg := map[string]any{"jsonrpc": "2.0", "method": method}
		if requestID != "mcp-notify" {
			msg["id"] = 1
		}
		if params != nil {
			msg["params"] = params
		}
		send(map[string]any{
			"type":       "control_request",
			"request_id": requestID,
			"request": map[string]any{
				"subtype":     "mcp_message",
				"server_name": "poo",
				"message":     msg,
			},
		})
	}

	startMCP := func() {
		requestMCP("mcp-init", "initialize", map[string]any{"protocolVersion": "2025-11-25"})
	}
	toolSpecs := func() []toolCallSpec {
		raw := os.Getenv("FAKE_CLAUDE_TOOL")
		if raw == "" {
			return nil
		}
		var calls []toolCallSpec
		if err := json.Unmarshal([]byte(raw), &calls); err != nil {
			var one toolCallSpec
			if err := json.Unmarshal([]byte(raw), &one); err == nil {
				calls = []toolCallSpec{one}
			}
		}
		return calls
	}

	emitMessage := func(msgID, model string, blocks []contentBlock, stop string, usage map[string]any) {
		assistantOnlyUsage := os.Getenv("FAKE_CLAUDE_USAGE_ON_ASSISTANT_ONLY") == "1"
		startMessage := map[string]any{"id": msgID, "model": model}
		if !assistantOnlyUsage {
			startMessage["usage"] = usage
		}
		emit(map[string]any{"type": "stream_event", "event": map[string]any{
			"type":    "message_start",
			"message": startMessage,
		}})
		for i, block := range blocks {
			switch block.Type {
			case "text":
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_start", "index": i,
					"content_block": map[string]any{"type": "text", "text": ""},
				}})
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "text_delta", "text": block.Text},
				}})
			case "thinking":
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_start", "index": i,
					"content_block": map[string]any{"type": "thinking", "thinking": ""},
				}})
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "thinking_delta", "thinking": block.Thinking},
				}})
			case "tool_use":
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_start", "index": i,
					"content_block": map[string]any{"type": "tool_use", "id": block.ID, "name": block.Name, "input": map[string]any{}},
				}})
				raw, _ := json.Marshal(block.Input)
				emit(map[string]any{"type": "stream_event", "event": map[string]any{
					"type": "content_block_delta", "index": i,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": string(raw)},
				}})
			}
			emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_stop", "index": i}})
		}
		deltaEvent := map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": stop},
		}
		if !assistantOnlyUsage {
			deltaEvent["usage"] = usage
		}
		assistantBeforeStop := os.Getenv("FAKE_CLAUDE_ASSISTANT_BEFORE_STOP") == "1"
		emitAssistant := func() {
			if os.Getenv("FAKE_CLAUDE_NO_ASSISTANT_FALLBACK") == "1" {
				return
			}
			emit(map[string]any{"type": "assistant", "parent_tool_use_id": nil, "message": map[string]any{
				"id": msgID, "model": model, "role": "assistant",
				"content": blocks, "usage": usage,
			}})
		}
		if assistantBeforeStop {
			emitAssistant()
		}
		emit(map[string]any{"type": "stream_event", "event": deltaEvent})
		emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "message_stop"}})
		if !assistantBeforeStop {
			emitAssistant()
		}
	}
	emitResult := func(text string, isError bool) {
		subtype := "success"
		terminal := "completed"
		if isError {
			terminal = "api_error"
		}
		usage := map[string]any{
			"input_tokens": 2, "output_tokens": 25,
			"cache_read_input_tokens": 90, "cache_creation_input_tokens": 100,
		}
		send(map[string]any{
			"type": "result", "subtype": subtype, "is_error": isError,
			"result": text, "stop_reason": "end_turn", "terminal_reason": terminal,
			"session_id": "fake-session", "usage": usage,
		})
	}

	var runTurn func(text string, content []contentBlock)

	startPendingTurn := func() {
		if st.pendingUser == nil {
			return
		}
		msg := st.pendingUser
		st.pendingUser = nil
		var textParts []string
		for _, block := range msg.Content {
			if block.Type == "text" {
				textParts = append(textParts, block.Text)
			}
		}
		runTurn(strings.Join(textParts, "\n"), msg.Content)
	}

	finishTools := func() {
		if st.stateDir != "" {
			raw, _ := json.Marshal(st.toolResults)
			_ = os.WriteFile(filepath.Join(st.stateDir, "tool_results.json"), raw, 0o644)
		}
		var parts []string
		for _, call := range st.toolCalls {
			if v, ok := st.toolResults[call.ID]; ok {
				parts = append(parts, v)
			}
		}
		st.toolResults = map[string]string{}
		st.toolCalls = nil
		st.waitingTools = false
		reply := os.Getenv("FAKE_CLAUDE_REPLY")
		if reply == "" {
			reply = "tool result: " + strings.Join(parts, "; ")
		}
		usage := map[string]any{
			"input_tokens": 2, "output_tokens": 25,
			"cache_read_input_tokens": 90, "cache_creation_input_tokens": 100,
		}
		emitMessage("msg-final", "fake-model", []contentBlock{{Type: "text", Text: reply}}, "end_turn", usage)
		emitResult(reply, false)
	}

	runTurn = func(text string, content []contentBlock) {
		if os.Getenv("FAKE_CLAUDE_HANG") == "1" {
			return
		}
		if os.Getenv("FAKE_CLAUDE_EXIT_AFTER_USER") == "1" {
			os.Exit(3)
		}
		if os.Getenv("FAKE_CLAUDE_GARBAGE") == "1" {
			fmt.Fprintln(out, "not json")
			out.Flush()
		}
		if mode := os.Getenv("FAKE_CLAUDE_ERROR"); mode != "" {
			sendErrorResult(mode, send)
			return
		}
		if mode := os.Getenv("FAKE_CLAUDE_FAIL_ONCE"); mode != "" && st.stateDir != "" {
			marker := filepath.Join(st.stateDir, "failed-once")
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				if err := os.WriteFile(marker, []byte("1"), 0o644); err == nil {
					sendErrorResult(mode, send)
					return
				}
			}
		}
		if os.Getenv("FAKE_CLAUDE_EXIT_ONCE") == "1" && st.stateDir != "" {
			marker := filepath.Join(st.stateDir, "exited-once")
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				if err := os.WriteFile(marker, []byte("1"), 0o644); err == nil {
					os.Exit(3)
				}
			}
		}
		if calls := toolSpecs(); len(calls) > 0 && !st.toolsUsed {
			st.toolsUsed = true
			st.toolCalls = calls
			st.waitingTools = true
			usage := map[string]any{
				"input_tokens": 2, "output_tokens": 10,
				"cache_read_input_tokens": 90, "cache_creation_input_tokens": 100,
			}
			blocks := make([]contentBlock, 0, len(calls))
			for _, call := range calls {
				args := call.Arguments
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				blocks = append(blocks, contentBlock{Type: "tool_use", ID: call.ID, Name: call.Name, Input: args})
			}
			emitMessage("msg-tools", "fake-model", blocks, "tool_use", usage)
			callbacks := append([]toolCallSpec(nil), calls...)
			if os.Getenv("FAKE_CLAUDE_REVERSE_CALLBACKS") == "1" {
				for i, j := 0, len(callbacks)-1; i < j; i, j = i+1, j-1 {
					callbacks[i], callbacks[j] = callbacks[j], callbacks[i]
				}
			}
			for _, call := range callbacks {
				args := call.Arguments
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				params := map[string]any{
					"name": call.Name, "arguments": args,
				}
				if os.Getenv("FAKE_CLAUDE_NO_TOOL_META") != "1" {
					params["_meta"] = map[string]any{"claudecode/toolUseId": call.ID}
				}
				msg := map[string]any{
					"jsonrpc": "2.0", "id": 2, "method": "tools/call",
					"params": params,
				}
				send(map[string]any{
					"type":       "control_request",
					"request_id": "tool-" + call.ID,
					"request": map[string]any{
						"subtype": "mcp_message", "server_name": "poo", "message": msg,
					},
				})
			}
			return
		}
		reply := os.Getenv("FAKE_CLAUDE_REPLY")
		if reply == "" {
			reply = fmt.Sprintf("I have seen %d of your messages", st.seen)
		}
		var blocks []contentBlock
		if thinking := os.Getenv("FAKE_CLAUDE_THINKING"); thinking != "" {
			blocks = append(blocks, contentBlock{Type: "thinking", Thinking: thinking})
		}
		blocks = append(blocks, contentBlock{Type: "text", Text: reply})
		usage := map[string]any{
			"input_tokens": 2, "output_tokens": 25,
			"cache_read_input_tokens": 90, "cache_creation_input_tokens": 100,
		}
		emitMessage("msg-"+fmt.Sprint(st.seen), "fake-model", blocks, "end_turn", usage)
		emitResult(reply, false)
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var env envelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			continue
		}
		switch env.Type {
		case "control_request":
			var req request
			if err := json.Unmarshal(env.Request, &req); err != nil {
				continue
			}
			switch req.Subtype {
			case "initialize":
				if st.stateDir != "" {
					_ = os.WriteFile(filepath.Join(st.stateDir, "initialize.json"), env.Request, 0o644)
				}
				if errText := os.Getenv("FAKE_CLAUDE_INIT_ERROR"); errText != "" {
					respondError(env.RequestID, errText)
					continue
				}
				respond(env.RequestID, map[string]any{
					"claude_code_version": version,
					"models": []map[string]any{
						{"value": "default", "resolvedModel": "claude-opus-5-5", "displayName": "Default"},
						{"value": "opus", "resolvedModel": "claude-opus-5-5", "displayName": "Opus", "supportsEffort": true, "supportedEffortLevels": []string{"low", "medium", "high", "xhigh", "max"}, "supportsThinkingOff": false},
						{"value": "sonnet", "resolvedModel": "claude-sonnet-5-5", "displayName": "Sonnet", "supportsEffort": true, "supportedEffortLevels": []string{"low", "medium", "high", "xhigh", "max"}, "supportsThinkingOff": false},
					},
				})
				if os.Getenv("FAKE_CLAUDE_STALL_STDIN") == "1" {
					if st.stateDir != "" {
						_ = os.WriteFile(filepath.Join(st.stateDir, "stalled"), []byte("1"), 0o644)
					}
					time.Sleep(time.Hour)
				}
				if os.Getenv("FAKE_CLAUDE_NO_MCP") != "1" {
					startMCP()
				}
			case "set_model":
				var p struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(req.Message, &p)
				var body struct{ Subtype, Model string }
				_ = json.Unmarshal(env.Request, &body)
				modelName := p.Model
				if modelName == "" {
					modelName = body.Model
				}
				respond(env.RequestID, map[string]any{"model": modelName})
			case "get_context_usage":
				if st.stateDir != "" {
					_ = os.WriteFile(filepath.Join(st.stateDir, "probing"), []byte("1"), 0o644)
				}
				// A gate holds the probe open until the test lets it finish,
				// so a test can prove what a reader may do while discovery
				// is still running.
				if gate := os.Getenv("FAKE_CLAUDE_PROBE_GATE"); gate != "" {
					deadline := time.Now().Add(time.Minute)
					for time.Now().Before(deadline) {
						if _, err := os.Stat(gate); err == nil {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				if raw := os.Getenv("FAKE_CLAUDE_PROBE_DELAY"); raw != "" {
					if d, err := time.ParseDuration(raw); err == nil {
						time.Sleep(d)
					}
				}
				limit := 1000000
				if v := os.Getenv("FAKE_CLAUDE_CONTEXT"); v != "" {
					fmt.Sscanf(v, "%d", &limit)
				}
				respond(env.RequestID, map[string]any{"rawMaxTokens": limit})
			default:
				respond(env.RequestID, map[string]any{})
			}
		case "control_response":
			if env.Response == nil {
				continue
			}
			var base struct {
				RequestID string          `json:"request_id"`
				Response  json.RawMessage `json:"response"`
			}
			if json.Unmarshal(env.Response, &base) != nil {
				continue
			}
			switch base.RequestID {
			case "mcp-init":
				requestMCP("mcp-notify", "notifications/initialized", nil)
				continue
			case "mcp-notify":
				requestMCP("mcp-tools", "tools/list", nil)
				continue
			case "mcp-tools":
				var mrpc struct {
					Response struct {
						MCPResponse struct {
							Result struct {
								Tools []map[string]any `json:"tools"`
							} `json:"result"`
						} `json:"mcp_response"`
					} `json:"response"`
				}
				if json.Unmarshal(env.Response, &mrpc) == nil {
					st.tools = mrpc.Response.MCPResponse.Result.Tools
					recordMCPTools(st.stateDir, st.tools)
				}
				st.mcpReady = true
				startPendingTurn()
				continue
			}
			if !strings.HasPrefix(base.RequestID, "tool-") {
				continue
			}
			var toolResp struct {
				Response struct {
					MCPResponse struct {
						Result struct {
							Content []struct {
								Text string `json:"text"`
							} `json:"content"`
						} `json:"result"`
					} `json:"mcp_response"`
				} `json:"response"`
			}
			if json.Unmarshal(env.Response, &toolResp) != nil || !st.waitingTools {
				continue
			}
			id := strings.TrimPrefix(base.RequestID, "tool-")
			var parts []string
			for _, c := range toolResp.Response.MCPResponse.Result.Content {
				if c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
			st.toolResults[id] = strings.Join(parts, "\n")
			if len(st.toolResults) == len(st.toolCalls) {
				finishTools()
			}
		case "user":
			if env.Message == nil {
				continue
			}
			st.seen++
			var textParts []string
			images := 0
			for _, block := range env.Message.Content {
				if block.Type == "text" {
					textParts = append(textParts, block.Text)
				}
				if block.Type == "image" {
					images++
				}
			}
			recordMessage(st.stateDir, st.seen, strings.Join(textParts, "\n"), images)
			if os.Getenv("FAKE_CLAUDE_NO_MCP") == "1" || st.mcpReady {
				runTurn(strings.Join(textParts, "\n"), env.Message.Content)
			} else {
				st.pendingUser = env.Message
			}
		}
	}
}

func sendErrorResult(mode string, send func(any)) {
	msg := "the request failed"
	status := 0
	terminal := "api_error"
	switch mode {
	case "auth":
		msg = "invalid x-api-key"
		status = 401
	case "rate":
		msg = "rate limit exceeded"
		status = 429
	case "server":
		status = 500
	case "usage":
		msg = "usage limit reached"
		terminal = "usage_limit"
	case "blocked":
		msg = "You've hit your session limit"
		status = 429
		send(map[string]any{
			"type":            "rate_limit_event",
			"rate_limit_info": map[string]any{"status": "rejected", "resetsAt": 1893456000, "rateLimitType": "five_hour"},
		})
	case "blocked_then_server":
		status = 500
		send(map[string]any{
			"type":            "rate_limit_event",
			"rate_limit_info": map[string]any{"status": "rejected", "resetsAt": 1893456000},
		})
	case "spent_window":
		msg = "usage limit reached"
		terminal = "usage_limit"
		send(map[string]any{
			"type": "rate_limit_event",
			"rate_limit_info": map[string]any{"status": "allowed", "resetsAt": 1893000000, "unifiedWindows": map[string]any{
				"five_hour": map[string]any{"status": "allowed", "resetsAt": 1893000000, "utilization": 0.2},
				"seven_day": map[string]any{"status": "allowed", "resetsAt": 1893456000, "utilization": 1},
			}},
		})
	}
	send(map[string]any{
		"type": "result", "subtype": "success", "is_error": true,
		"result": msg, "stop_reason": "stop_sequence", "terminal_reason": terminal,
		"api_error_status": status, "api_error_type": "api_error",
	})
}

func recordLaunch(dir, version string) {
	raw, _ := json.Marshal(map[string]any{
		"pid": os.Getpid(), "args": os.Args[1:], "version": version,
		"entrypoint":                   os.Getenv("CLAUDE_CODE_ENTRYPOINT"),
		"no_prefix":                    os.Getenv("CLAUDE_AGENT_SDK_MCP_NO_PREFIX"),
		"disable_autocompact":          os.Getenv("DISABLE_AUTO_COMPACT"),
		"enable_tool_search":           os.Getenv("ENABLE_TOOL_SEARCH"),
		"disable_nonessential_traffic": os.Getenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"),
	})
	path := filepath.Join(dir, "launches.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		f.Write(raw)
		f.Write([]byte("\n"))
		f.Close()
	}
	_ = os.WriteFile(filepath.Join(dir, "last_launch.json"), raw, 0o644)
}

func recordMessage(dir string, n int, text string, images int) {
	if dir == "" {
		return
	}
	raw, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "n": n, "text": text, "images": images})
	path := filepath.Join(dir, "messages.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		f.Write(raw)
		f.Write([]byte("\n"))
		f.Close()
	}
}

func recordMCPTools(dir string, tools []map[string]any) {
	if dir == "" {
		return
	}
	raw, _ := json.Marshal(tools)
	_ = os.WriteFile(filepath.Join(dir, "mcp_tools.json"), raw, 0o644)
}
