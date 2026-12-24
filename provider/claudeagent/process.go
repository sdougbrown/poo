package claudeagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
)

const (
	minVersion     = "2.1.248"
	startupTimeout = 30 * time.Second
	stopTimeout    = 5 * time.Second
	writeTimeout   = 30 * time.Second
	maxLineBytes   = 16 << 20
)

type wireUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type pendingCall struct {
	requestID   string
	mcpID       json.RawMessage
	toolUseID   string
	exposedName string
	arguments   json.RawMessage
}

type processConfig struct {
	executable   string
	dir          string
	env          []string
	model        string
	effort       string
	systemPrompt string
	tools        []mcpTool
	log          *slog.Logger
}

type wireEnvelope struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype"`
	RequestID       string          `json:"request_id"`
	Request         json.RawMessage `json:"request"`
	Response        json.RawMessage `json:"response"`
	Event           json.RawMessage `json:"event"`
	Message         json.RawMessage `json:"message"`
	ParentToolUseID *string         `json:"parent_tool_use_id"`
	SessionID       string          `json:"session_id"`
	Result          string          `json:"result"`
	IsError         bool            `json:"is_error"`
	StopReason      string          `json:"stop_reason"`
	TerminalReason  string          `json:"terminal_reason"`
	APIErrorStatus  int             `json:"api_error_status"`
	APIErrorType    string          `json:"api_error_type"`
	Errors          []string        `json:"errors"`
	Usage           *wireUsage      `json:"usage"`
	RateLimit       *wireRateLimit  `json:"rate_limit_info"`
}

// wireRateLimit is what a rate_limit_event says about the account's limit.
type wireRateLimit struct {
	Status         string                `json:"status"`
	ResetsAt       float64               `json:"resetsAt"`
	UnifiedWindows map[string]wireWindow `json:"unifiedWindows"`
}

// wireWindow is one of the limits a rate_limit_event reports.
type wireWindow struct {
	Status      string  `json:"status"`
	ResetsAt    float64 `json:"resetsAt"`
	Utilization float64 `json:"utilization"`
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type responseResult struct {
	subtype string
	err     string
	raw     json.RawMessage
}

type process struct {
	cmd       *exec.Cmd
	stdinMu   sync.Mutex
	stdin     io.WriteCloser
	writeMu   sync.Mutex
	stderr    *lockedBuffer
	cancel    context.CancelFunc
	done      chan struct{}
	initID    string
	initRaw   json.RawMessage
	respMu    sync.Mutex
	waiters   map[string]chan responseResult
	log       *slog.Logger
	session   *session
	tools     []mcpTool
	closeOnce sync.Once
}

func startProcess(ctx context.Context, cfg processConfig, sess *session) (*process, error) {
	if cfg.executable == "" {
		cfg.executable = "claude"
	}
	if cfg.log == nil {
		cfg.log = slog.New(slog.DiscardHandler)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(runCtx, cfg.executable, cliArgs(cfg)...)
	if cfg.dir != "" {
		cmd.Dir = cfg.dir
	}
	cmd.Env = buildEnv(cfg.env)
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, asProviderError(fmt.Errorf("claudeagent: stdin: %w", err), core.ProviderKindNetwork)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, asProviderError(fmt.Errorf("claudeagent: stdout: %w", err), core.ProviderKindNetwork)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		kind := core.ProviderKindNetwork
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			kind = core.ProviderKindInvalidRequest
		}
		return nil, asProviderError(fmt.Errorf("claudeagent: start %s: %w", cfg.executable, err), kind)
	}
	p := &process{
		cmd:     cmd,
		stdin:   stdin,
		stderr:  stderr,
		cancel:  cancel,
		done:    make(chan struct{}),
		initID:  "initialize",
		waiters: map[string]chan responseResult{},
		log:     cfg.log,
		session: sess,
		tools:   cfg.tools,
	}
	go p.run(stdout)
	if err := p.initialize(ctx, cfg.systemPrompt); err != nil {
		_ = p.close()
		return nil, err
	}
	return p, nil
}

func cliArgs(cfg processConfig) []string {
	args := []string{
		"--output-format", "stream-json",
		"--verbose",
		"--input-format", "stream-json",
		"--include-partial-messages",
		"--safe-mode",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--permission-mode", "dontAsk",
		"--allowedTools", "mcp__poo__*",
		"--no-session-persistence",
		"--tools", "",
		"--setting-sources", "",
	}
	if cfg.model != "" {
		args = append(args, "--model", cfg.model)
	}
	if cfg.effort != "" {
		args = append(args, "--effort", cfg.effort)
	}
	return args
}

func buildEnv(base []string) []string {
	if len(base) == 0 {
		base = os.Environ()
	}
	env := map[string]string{}
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i > 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}
	env["CLAUDE_CODE_ENTRYPOINT"] = "poo"
	env["CLAUDE_AGENT_SDK_MCP_NO_PREFIX"] = "1"
	env["DISABLE_AUTO_COMPACT"] = "1"
	env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
	env["CLAUDE_CODE_DISABLE_CLAUDE_MDS"] = "1"
	env["ENABLE_TOOL_SEARCH"] = "false"
	env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func (p *process) initialize(ctx context.Context, systemPrompt string) error {
	waitCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	raw, err := p.controlRequest(waitCtx, p.initID, map[string]any{
		"subtype":       "initialize",
		"sdkMcpServers": []string{"poo"},
		"systemPrompt":  systemPrompt,
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return &core.ProviderError{
				Kind:    core.ProviderKindDeadlineExceeded,
				Message: fmt.Sprintf("claudeagent: the Claude CLI did not initialize within %s", startupTimeout),
			}
		}
		return asProviderError(fmt.Errorf("claudeagent: initialize: %w", err), core.ProviderKindServer)
	}
	p.initRaw = raw
	var payload struct {
		Version string `json:"claude_code_version"`
	}
	_ = json.Unmarshal(raw, &payload)
	if err := checkVersion(payload.Version); err != nil {
		return asProviderError(err, core.ProviderKindInvalidRequest)
	}
	return nil
}

func (p *process) controlRequest(ctx context.Context, id string, request any) (json.RawMessage, error) {
	ch := make(chan responseResult, 1)
	p.respMu.Lock()
	p.waiters[id] = ch
	p.respMu.Unlock()
	defer func() {
		p.respMu.Lock()
		delete(p.waiters, id)
		p.respMu.Unlock()
	}()
	if err := p.writeJSONContext(ctx, map[string]any{
		"type":       "control_request",
		"request_id": id,
		"request":    request,
	}); err != nil {
		return nil, err
	}
	select {
	case result := <-ch:
		if result.err != "" {
			return nil, errors.New(result.err)
		}
		if result.subtype != "success" {
			return nil, fmt.Errorf("the CLI answered %q", result.subtype)
		}
		return result.raw, nil
	case <-p.done:
		return nil, p.exitFailure("the Claude CLI exited")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *process) run(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	var readErr error
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		p.handleLine(line)
	}
	if err := scanner.Err(); err != nil {
		readErr = err
		p.cancel()
	}
	waitErr := p.cmd.Wait()
	if waitErr == nil {
		waitErr = readErr
	}
	p.failWaiters(p.exitFailure("the Claude CLI exited"))
	close(p.done)
	if p.session != nil {
		p.session.processExited(p, waitErr)
	}
}

func (p *process) failWaiters(err error) {
	p.respMu.Lock()
	defer p.respMu.Unlock()
	for _, ch := range p.waiters {
		select {
		case ch <- responseResult{err: err.Error()}:
		default:
		}
	}
}

func (p *process) handleLine(line []byte) {
	var env wireEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		p.log.Warn("claudeagent: undecodable line", "line", string(line))
		return
	}
	switch env.Type {
	case "control_request":
		p.handleControlRequest(&env)
	case "control_response":
		p.handleControlResponse(&env)
	default:
		if p.session != nil {
			p.session.handleEvent(p, &env, line)
		}
	}
}

func (p *process) handleControlResponse(env *wireEnvelope) {
	var resp struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Error     string          `json:"error"`
		Response  json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(env.Response, &resp); err != nil {
		return
	}
	p.respMu.Lock()
	ch := p.waiters[resp.RequestID]
	p.respMu.Unlock()
	if ch == nil {
		return
	}
	result := responseResult{subtype: resp.Subtype, err: resp.Error, raw: resp.Response}
	if resp.Subtype == "success" {
		result.err = ""
	}
	select {
	case ch <- result:
	default:
	}
}

func (p *process) handleControlRequest(env *wireEnvelope) {
	var req struct {
		Subtype    string          `json:"subtype"`
		ServerName string          `json:"server_name"`
		Message    json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(env.Request, &req); err != nil {
		p.respondControlError(env.RequestID, "malformed control request")
		return
	}
	if req.Subtype == "mcp_message" {
		p.handleMCPMessage(env.RequestID, req.ServerName, req.Message)
		return
	}
	p.respondControlError(env.RequestID, fmt.Sprintf("unsupported control request %q", req.Subtype))
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func rpcHasID(id json.RawMessage) bool {
	trimmed := bytes.TrimSpace(id)
	return len(trimmed) > 0 && string(trimmed) != "null"
}

func (p *process) handleMCPMessage(requestID, serverName string, raw json.RawMessage) {
	var msg rpcMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		p.respondControlError(requestID, "malformed MCP message")
		return
	}
	switch msg.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		version := params.ProtocolVersion
		if version == "" {
			version = "2025-11-25"
		}
		p.respondMCPResult(requestID, msg.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "poo", "version": "1"},
		})
	case "notifications/initialized":
		p.respondMCPNotification(requestID)
	case "tools/list":
		tools := p.tools
		if tools == nil {
			tools = []mcpTool{}
		}
		p.respondMCPResult(requestID, msg.ID, map[string]any{"tools": tools})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Meta      struct {
				ToolUseID string `json:"claudecode/toolUseId"`
			} `json:"_meta"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			p.respondMCPJSONError(requestID, msg.ID, -32602, "malformed tool call")
			return
		}
		if !rpcHasID(msg.ID) {
			p.respondMCPNotification(requestID)
			return
		}
		call := pendingCall{
			requestID:   requestID,
			mcpID:       msg.ID,
			toolUseID:   params.Meta.ToolUseID,
			exposedName: params.Name,
			arguments:   params.Arguments,
		}
		if p.session == nil {
			p.respondMCPJSONError(requestID, msg.ID, -32601, "no tool session")
			return
		}
		p.session.handleToolCall(p, call)
	case "ping":
		p.respondMCPResult(requestID, msg.ID, map[string]any{})
	default:
		if rpcHasID(msg.ID) {
			p.respondMCPJSONError(requestID, msg.ID, -32601, "method not found: "+msg.Method)
			return
		}
		p.respondMCPNotification(requestID)
	}
}

func (p *process) respondControlError(requestID, message string) {
	_ = p.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "error",
			"request_id": requestID,
			"error":      message,
		},
	})
}

func (p *process) respondMCPResult(requestID string, id json.RawMessage, result any) {
	_ = p.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response": map[string]any{
				"mcp_response": map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  result,
				},
			},
		},
	})
}

func (p *process) respondMCPJSONError(requestID string, id json.RawMessage, code int, message string) {
	_ = p.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response": map[string]any{
				"mcp_response": map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   map[string]any{"code": code, "message": message},
				},
			},
		},
	})
}

func (p *process) respondMCPNotification(requestID string) {
	_ = p.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response": map[string]any{
				"mcp_response": map[string]any{
					"jsonrpc": "2.0",
					"id":      0,
					"result":  map[string]any{},
				},
			},
		},
	})
}

func (p *process) respondToolResult(call pendingCall, result toolResult) error {
	return p.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": call.requestID,
			"response": map[string]any{
				"mcp_response": map[string]any{
					"jsonrpc": "2.0",
					"id":      call.mcpID,
					"result":  result,
				},
			},
		},
	})
}

func (p *process) writeJSON(v any) error {
	return p.writeJSONContext(context.Background(), v)
}

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

func (p *process) writeJSONContext(ctx context.Context, v any) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.stdinMu.Lock()
	stdin := p.stdin
	p.stdinMu.Unlock()
	if stdin == nil {
		return errors.New("stdin is closed")
	}
	deadline := time.Now().Add(writeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if setter, ok := stdin.(writeDeadliner); ok {
		_ = setter.SetWriteDeadline(deadline)
		stop := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = setter.SetWriteDeadline(time.Now())
			case <-p.done:
				_ = setter.SetWriteDeadline(time.Now())
			case <-stop:
			}
		}()
		defer close(stop)
	}
	_, err = stdin.Write(encoded)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case <-p.done:
		return p.exitFailure("the Claude CLI exited")
	default:
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("claudeagent: writing to the Claude CLI timed out after %s", writeTimeout)
	}
	return err
}

func (p *process) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *process) cancelProcess() {
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *process) close() error {
	var err error
	p.closeOnce.Do(func() {
		p.cancelProcess()
		p.stdinMu.Lock()
		stdin := p.stdin
		p.stdin = nil
		p.stdinMu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		select {
		case <-p.done:
			return
		case <-time.After(stopTimeout):
			err = fmt.Errorf("claudeagent: the Claude CLI did not exit")
		}
	})
	return err
}

func (p *process) exitFailure(prefix string) error {
	detail := strings.TrimSpace(p.stderr.String())
	if len(detail) > 2000 {
		detail = "…" + detail[len(detail)-2000:]
	}
	if detail != "" {
		return fmt.Errorf("%s: %s", prefix, detail)
	}
	return errors.New(prefix)
}

func checkVersion(version string) error {
	if version == "" {
		return fmt.Errorf("claudeagent: the Claude CLI did not report its version; Claude Code %s or later is required", minVersion)
	}
	if !versionAtLeast(version, minVersion) {
		return fmt.Errorf("claudeagent: Claude Code %s is too old; %s or later is required", version, minVersion)
	}
	return nil
}

func versionAtLeast(got, want string) bool {
	parse := func(v string) ([]int, bool) {
		core := strings.SplitN(strings.TrimSpace(v), "-", 2)[0]
		core = strings.SplitN(core, "+", 2)[0]
		parts := strings.Split(core, ".")
		if len(parts) < 2 {
			return nil, false
		}
		out := make([]int, len(parts))
		for i, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, false
			}
			out[i] = n
		}
		return out, true
	}
	g, ok := parse(got)
	if !ok {
		return false
	}
	w, ok := parse(want)
	if !ok {
		return false
	}
	for i := 0; i < len(g) || i < len(w); i++ {
		var gv, wv int
		if i < len(g) {
			gv = g[i]
		}
		if i < len(w) {
			wv = w[i]
		}
		if gv != wv {
			return gv > wv
		}
	}
	return true
}
