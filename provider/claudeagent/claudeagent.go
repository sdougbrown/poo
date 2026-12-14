// Package claudeagent implements a chat transport that drives the Claude
// Code CLI as a subprocess.
//
// This is a spike of the "Claude Agent" provider shape OpenCode ships:
// the CLI owns the model call, the credential and the agent loop, and the
// harness above owns the tools, the permissions and the record. The CLI
// is found on PATH (or named by Options.Executable); whatever it is
// logged in as — a subscription, an API key, Bedrock, Vertex — is what
// the session bills.
//
// The design's honest seams, all of which a real version has to settle:
//
// History ownership. poo's transports are stateless — every request
// carries the whole history. The Claude CLI is stateful: its stream-json
// input accepts user messages only, so poo's history cannot be replayed
// into it. This transport therefore keys a Claude session by poo's
// session id and resumes it (`--resume`), sending only the messages that
// are new since the last request, rendered as one user turn. The
// authoritative history lives on the CLI's side; poo's store mirrors it.
// That bends poo's transparent-history invariant, and it is the single
// biggest architectural cost of the whole approach.
//
// Delegated tool calls. The CLI's internal loop — its tool calls, their
// MCP round trips, its retries — happens inside one Stream call. poo's
// FSM sees one model turn, not fifteen. This transport surfaces the CLI's
// tool calls as thinking-kind deltas, so the delegation stays visible in
// the transcript without asking poo to execute anything. Tool execution
// itself is the CLI's, through whatever MCP servers the config names
// (Options.MCPConfig; the cli-registry's stdio MCP server is the intended
// filler). poo's sandbox and permission rules do not apply to them.
//
// Compaction. Because the CLI owns the history, the CLI's own auto
// compaction is left enabled (unlike OpenCode, which strangles it and
// compacts itself), and the transport refuses Fork: a model that cannot
// replay its history cannot serve a compaction fork. poo's compaction
// strategies cannot take part in a claude-agent session. What the
// strategies would have done — keep recovery possible after a summary —
// the transport does instead: a standing paragraph teaches the model to
// read the summarized detail back from the session store through its
// history tools, and the CLI's tool results are asked to echo
// (--replay-user-messages) so the store's record holds them.
//
// Isolation. The CLI's own CLAUDE.md loading, auto memory and settings
// sources are disabled, so the CLI brings no instructions of its own:
// the system prompt rides the request (--append-system-prompt), and
// everything else — skills, hooks — is left to the CLI's defaults. The
// entrypoint label names poo, matching what OpenCode does for the same
// reason: the SDK's default sdk-* label is metered against a
// subscription's 5-hour window noticeably faster than named surfaces
// (anthropics/claude-code#97074).
//
// Process lifetime. The session keying and the sent-message counts live
// in the transport's memory. After a process restart the next request
// starts a fresh CLI conversation and re-renders the whole history as
// one turn; the CLI-side transcript the restart orphaned stays in the
// CLI's own store.
package claudeagent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/clidriver"
)

// Options configures the transport.
type Options struct {
	// Executable is the CLI's path. Empty finds "claude" on PATH.
	Executable string
	// Model is the CLI's model identifier, e.g. "opus".
	Model string
	// Effort is the reasoning effort, e.g. "high". Empty sends none.
	Effort string
	// Dir is the working directory the CLI runs in. Empty inherits the
	// caller's.
	Dir string
	// MCPConfig is the path of an MCP servers JSON file the CLI is
	// handed with --mcp-config. Empty hands over none.
	MCPConfig string
	// CompactionGuidance adds a standing paragraph to the system
	// prompt teaching the CLI to recover context its compaction
	// summarized through the session-history tools its MCP servers
	// provide. It is meaningful only when the MCP config names a
	// server that serves one — the cli-registry manifest wrapping
	// poo's history reader is the intended one.
	CompactionGuidance bool
	// ReplayToolResults passes --replay-user-messages, so the CLI
	// echoes its tool results back on stdout and the transport records
	// them in the transcript. Without it, the CLI's own tool outputs
	// never reach poo, and a history lookup cannot recover them.
	ReplayToolResults bool
	// Env is the base environment. Empty inherits os.Environ.
	Env []string
	// EntryPoint is the CLAUDE_CODE_ENTRYPOINT label. Empty sets "poo".
	EntryPoint string
	// MaxTurns caps the CLI's internal turns. Zero sends no cap.
	MaxTurns int
}

// isolationEnv is the CLI behavior the harness replaces or does not
// want. Auto compaction is deliberately absent: the CLI owns the
// history in this posture, so its compaction is the only compaction the
// session has.
func isolationEnv() map[string]string {
	return map[string]string{
		"CLAUDE_CODE_DISABLE_CLAUDE_MDS":  "1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1",
	}
}

// Transport is a core.ChatTransport over the Claude Code CLI.
type Transport struct {
	opts Options
	log  *slog.Logger

	mu       sync.Mutex
	sessions map[string]string // poo session id -> claude session id
	sent     map[string]int    // poo session id -> messages already conveyed
}

// New builds a transport.
func New(opts Options, log *slog.Logger) *Transport {
	if opts.EntryPoint == "" {
		opts.EntryPoint = "poo"
	}
	if opts.Executable == "" {
		opts.Executable = "claude"
	}
	if log == nil {
		log = slog.Default()
	}
	return &Transport{
		opts:     opts,
		log:      log,
		sessions: map[string]string{},
		sent:     map[string]int{},
	}
}

// Stream runs one delegated turn: it renders the request's new messages
// as a single user turn, hands them to a CLI process (resuming the
// session's CLI conversation when one exists), and translates the CLI's
// events into poo's stream items.
func (t *Transport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	if req.ModelInfo.API != "" && req.ModelInfo.API != core.APICLIAgent {
		return nil, core.Rendered{}, fmt.Errorf("claudeagent: a %s request cannot be served by the claude-agent transport", req.ModelInfo.API)
	}

	// The turn: every message the session has gained since the last
	// request, rendered as text. With a resumed CLI conversation this
	// is normally just the newest prompt.
	//
	// The system message does not ride here: core prepends one to every
	// request, and it travels as --append-system-prompt instead.
	//
	// A history shorter than the one the bookkeeping remembers cannot
	// be sliced, and the counts would be wrong afterwards anyway, so
	// the session resets: the next launch starts a fresh CLI
	// conversation over the whole history.
	t.mu.Lock()
	sent := t.sent[req.SessionID]
	if sent > len(req.Messages) {
		delete(t.sessions, req.SessionID)
		delete(t.sent, req.SessionID)
		sent = 0
	}
	newMessages := req.Messages[sent:]
	t.mu.Unlock()
	turn, err := renderTurn(newMessages)
	if err != nil {
		return nil, core.Rendered{}, err
	}
	if turn == "" {
		return nil, core.Rendered{}, fmt.Errorf("claudeagent: the request carries no new messages to send")
	}
	systemPrompt := systemText(req.Messages)

	args, err := t.args(req.SessionID, systemPrompt)
	if err != nil {
		return nil, core.Rendered{}, err
	}
	env := t.env()
	spec := clidriver.Spec{
		Path: t.opts.Executable,
		Args: args,
		Env:  env,
		Dir:  t.opts.Dir,
	}
	proc, err := clidriver.Start(ctx, spec)
	if err != nil {
		return nil, core.Rendered{}, err
	}

	payload := userTurn{Type: "user", Message: userMessage{Role: "user", Content: []contentBlock{{Type: "text", Text: turn}}}}
	if err := proc.Send(payload); err != nil {
		proc.Cancel()
		return nil, core.Rendered{}, failWithStderr(proc, err)
	}
	if err := proc.CloseStdin(); err != nil {
		proc.Cancel()
		return nil, core.Rendered{}, failWithStderr(proc, err)
	}

	rendered := core.Rendered{
		API:       core.APICLIAgent,
		Messages:  len(req.Messages),
		SessionID: req.SessionID,
	}
	body, err := json.Marshal(payload)
	if err == nil {
		rendered.Body = body
	}

	reader := &reader{
		proc:     proc,
		tr:       t,
		session:  req.SessionID,
		request:  len(req.Messages),
		log:      t.log,
		shutdown: make(chan struct{}),
	}
	return reader, rendered, nil
}

// remember records the CLI session a poo session resumed.
func (t *Transport) remember(pooSession, claudeSession string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sessions[pooSession] = claudeSession
}

// markSent records that the session's history through n messages has
// been conveyed to the CLI, so the next request sends only what is new.
func (t *Transport) markSent(pooSession string, n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n > t.sent[pooSession] {
		t.sent[pooSession] = n
	}
}

// Fork is refused. A fork's body must be byte-identical to the snapshot
// apart from the appended messages, but the snapshot here is the
// serialized rendered turn, not a request messages could be appended to,
// so the contract cannot be met. No compaction strategy can take part
// in a cli_agent session.
func (t *Transport) Fork(context.Context, core.Rendered, []core.Message, int, core.ForkOptions) (core.StreamReader, error) {
	return nil, &core.ProviderError{
		Kind:    core.ProviderKindInvalidRequest,
		Message: "the claude-agent CLI owns the conversation, so a compaction fork cannot replay it",
	}
}

// args builds the CLI's invocation for a session. The system prompt
// rides --append-system-prompt: core prepends a system message to every
// request, and this is the one field the CLI takes for it.
func (t *Transport) args(sessionID, systemPrompt string) ([]string, error) {
	t.mu.Lock()
	claudeSession, resumed := t.sessions[sessionID]
	t.mu.Unlock()

	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--input-format", "stream-json",
		// No settings load from disk: the harness supplies every
		// instruction the CLI sees.
		"--setting-sources", "",
	}
	if t.opts.Model != "" {
		args = append(args, "--model", t.opts.Model)
	}
	if t.opts.Effort != "" {
		args = append(args, "--effort", t.opts.Effort)
	}
	if systemPrompt != "" {
		args = append(args, "--append-system-prompt", systemPrompt)
	}
	if t.opts.CompactionGuidance {
		args = append(args, "--append-system-prompt", compactionGuidance)
	}
	if t.opts.MCPConfig != "" {
		args = append(args, "--mcp-config", t.opts.MCPConfig)
	}
	if t.opts.ReplayToolResults {
		args = append(args, "--replay-user-messages")
	}
	if t.opts.MaxTurns > 0 {
		args = append(args, "--max-turns", fmt.Sprint(t.opts.MaxTurns))
	}
	switch {
	case resumed:
		args = append(args, "--resume", claudeSession)
	default:
		id, err := newUUID()
		if err != nil {
			return nil, err
		}
		args = append(args, "--session-id", id)
	}
	return args, nil
}

// env builds the process environment: the base, the entrypoint label,
// and the isolation settings.
func (t *Transport) env() []string {
	base := t.opts.Env
	if len(base) == 0 {
		base = os.Environ()
	}
	set := map[string]string{}
	for _, kv := range base {
		if i := strings.IndexByte(kv, '='); i > 0 {
			set[kv[:i]] = kv[i+1:]
		}
	}
	set["CLAUDE_CODE_ENTRYPOINT"] = t.opts.EntryPoint
	for k, v := range isolationEnv() {
		set[k] = v
	}
	env := make([]string, 0, len(set))
	for k, v := range set {
		env = append(env, k+"="+v)
	}
	return env
}

// renderTurn renders the request's new messages as one user turn's text.
//
// System messages do not ride here: core prepends one to every request,
// and systemText hands it to the CLI as its system prompt instead.
//
// User text rides verbatim. A tool result — a call poo's own tools
// answered, which the CLI conversation cannot receive as structured
// input — rides as text beside it. Prior assistant text rides as a
// quotation, since a resumed CLI conversation already holds its own
// answers and this text belongs to turns the CLI never saw. A block the
// text turn cannot represent — an image, audio, an opaque provider
// block — is an error, not a silent drop.
func renderTurn(messages []core.Message) (string, error) {
	var parts []string
	for _, m := range messages {
		switch m.Role {
		case "user":
			for _, b := range m.Content {
				switch b.Kind {
				case core.ContentText:
					parts = append(parts, b.Text)
				case core.ContentToolResult:
					parts = append(parts, fmt.Sprintf("[tool %s result]\n%s", b.ToolCallID, b.Text))
				default:
					return "", &core.ProviderError{
						Kind: core.ProviderKindInvalidRequest,
						Message: fmt.Sprintf(
							"a %s block cannot ride a cli_agent turn, which is text only",
							b.Kind,
						),
					}
				}
			}
		case "assistant":
			var said []string
			for _, b := range m.Content {
				if b.Kind == core.ContentText && b.Text != "" {
					said = append(said, b.Text)
				}
			}
			if len(said) > 0 {
				parts = append(parts, "[your previous answer, which your conversation may not hold]\n"+strings.Join(said, "\n"))
			}
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// systemText joins the request's system messages into the prompt the
// CLI takes with --append-system-prompt. The text turn's doc comment
// says why they do not ride beside the user text.
func systemText(messages []core.Message) string {
	var parts []string
	for _, m := range messages {
		if m.Role != "system" {
			continue
		}
		for _, b := range m.Content {
			if b.Kind == core.ContentText && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// toolResultText renders a replayed tool result's content as text. The
// CLI's content is a string or an array of blocks; the text blocks are
// what a reader wants. A result longer than the cap is cut, so one giant
// output cannot flood the transcript — the annotation is a record of
// what came back, not the output itself.
func toolResultText(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &blocks); err == nil {
			var parts []string
			for _, b := range blocks {
				if b.Type == "text" && b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			text = strings.Join(parts, "\n")
		}
	}
	const cap = 2000
	if len(text) > cap {
		return text[:cap] + "…"
	}
	return text
}

// failWithStderr reaps a process the transport is abandoning and folds
// whatever the CLI had said into the failure the caller sees.
func failWithStderr(proc *clidriver.Process, err error) error {
	_ = proc.Wait()
	message := strings.TrimSpace(proc.Stderr())
	if message == "" {
		return err
	}
	return fmt.Errorf("%w: the CLI said: %s", err, message)
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("claudeagent: session id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst), nil
}

// compactionGuidance is the standing instruction that outsources
// compaction recovery to the model: the CLI's own compaction decides
// when context is summarized, and the model reads what was lost back
// from the session store through the history tools its MCP servers
// serve. It plays the pointer strategy's role without pointer's fork
// plumbing: poo's store is the backing record, and this is the only
// prompt the model ever needs to know it.
const compactionGuidance = `Your conversation may be summarized by your host when it grows long; ` +
	`the summarized detail is not gone. This session's full retained transcript — ` +
	`the user's requests, your answers, and your tool calls with their results — ` +
	`is readable through the session-history tools your MCP servers provide. ` +
	`When you need a specific detail you remember only loosely, or a tool result ` +
	`that predates a summary, search the history for it before guessing.`

// wire shapes: the subset of the CLI's stream-json protocol the
// transport reads, and the user message it writes.

type userTurn struct {
	Type    string     `json:"type"`
	Message userMessage `json:"message"`
}

type userMessage struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// reader translates the CLI's events into poo's stream items.
type reader struct {
	proc    *clidriver.Process
	tr      *Transport
	session string // the poo session the request belongs to
	request int    // the message count the request carried
	log     *slog.Logger

	items    chan core.StreamItem
	done     chan struct{}
	shutdown chan struct{}
	once     sync.Once
	shutOnce sync.Once
}

// Next returns the next stream item, translating the CLI's lines as they
// arrive. It returns io.EOF after the CLI's result event.
func (r *reader) Next() (core.StreamItem, error) {
	r.once.Do(func() {
		r.items = make(chan core.StreamItem, 32)
		r.done = make(chan struct{})
		go r.pump()
	})
	item, ok := <-r.items
	if !ok {
		return core.StreamItem{}, io.EOF
	}
	return item, nil
}

// Close stops a reader the caller abandoned before its result event: the
// CLI is killed rather than left running, and the close reports the
// kill. A reader that ran to its result returns nil — the pump already
// waited for the exit and logged any failure.
func (r *reader) Close() error {
	select {
	case <-r.done:
		return nil
	default:
	}
	r.shutOnce.Do(func() { close(r.shutdown) })
	r.proc.Cancel()
	return r.proc.Wait()
}

// send offers one item to the reader's consumer. It reports whether the
// pump may go on: a consumer that closed the reader stops the pump, so
// an abandoned stream cannot park the pump on a full channel forever.
func (r *reader) send(item core.StreamItem) bool {
	select {
	case r.items <- item:
		return true
	case <-r.shutdown:
		return false
	}
}

func (r *reader) pump() {
	defer close(r.items)
	defer close(r.done)
	for line := range r.proc.Lines() {
		var event struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			Session string `json:"session_id"`
			Message *struct {
				Content []struct {
					Type      string          `json:"type"`
					Text      string          `json:"text"`
					Thinking  string          `json:"thinking"`
					ID        string          `json:"id"`
					Name      string          `json:"name"`
					Input     json.RawMessage `json:"input"`
					ToolUseID string          `json:"tool_use_id"`
					Content   json.RawMessage `json:"content"`
				} `json:"content"`
			} `json:"message"`
			Result  string `json:"result"`
			IsError bool   `json:"is_error"`
			Usage   *struct {
				InputTokens              int `json:"input_tokens"`
				OutputTokens             int `json:"output_tokens"`
				CacheReadInputTokens     int `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(line.Raw, &event); err != nil {
			r.log.Warn("claudeagent: undecodable line", "line", string(line.Raw))
			continue
		}
		switch event.Type {
		case "system":
			if event.Subtype == "init" && event.Session != "" {
				r.tr.remember(r.session, event.Session)
			}
		case "assistant":
			if event.Message == nil {
				continue
			}
			for _, block := range event.Message.Content {
				switch block.Type {
				case "text":
					if block.Text != "" {
						if !r.send(core.StreamItem{
							Kind:  "delta",
							Delta: &core.Delta{Kind: "text", Text: block.Text},
						}) {
							return
						}
					}
				case "thinking":
					if block.Thinking != "" {
						if !r.send(core.StreamItem{
							Kind:  "delta",
							Delta: &core.Delta{Kind: "thinking", Text: block.Thinking},
						}) {
							return
						}
					}
				case "tool_use":
					// The CLI runs the tool itself through MCP; the
					// call surfaces as a visible annotation so the
					// delegation stays in the transcript.
					input := strings.TrimSpace(string(block.Input))
					if !r.send(core.StreamItem{
						Kind: "delta",
						Delta: &core.Delta{
							Kind: "thinking",
							Text: fmt.Sprintf("[the Claude CLI is calling its tool %s(%s)]", block.Name, input),
						},
					}) {
						return
					}
				}
			}
		case "user":
			// A replayed message (--replay-user-messages): the CLI's
			// own tool results echoing back. They ride as annotations
			// so the store's record of the turn holds what the model
			// saw, and a history lookup can recover them after the
			// CLI's compaction summarized them away. A result the
			// store cannot hold would make the guidance lie.
			if event.Message == nil {
				continue
			}
			for _, block := range event.Message.Content {
				if block.Type != "tool_result" {
					continue
				}
				text := toolResultText(block.Content)
				if !r.send(core.StreamItem{
					Kind: "delta",
					Delta: &core.Delta{
						Kind: "thinking",
						Text: fmt.Sprintf("[tool %s returned] %s", block.ToolUseID, text),
					},
				}) {
					return
				}
			}
		case "result":
			usage := &core.UsageReport{}
			if event.Usage != nil {
				usage.InputTokens = event.Usage.InputTokens
				usage.OutputTokens = event.Usage.OutputTokens
				if event.Usage.CacheReadInputTokens > 0 {
					read := event.Usage.CacheReadInputTokens
					usage.CacheReadTokens = &read
				}
			}
			if !r.send(core.StreamItem{Kind: "usage", Usage: usage}) {
				return
			}
			reason := core.FinishStop
			switch {
			case strings.Contains(event.Subtype, "max_turns"):
				// A turn cap is a truncation, not a refusal — but an
				// is_error still means the run did no work, so the
				// failure rides beside the finish.
				reason = core.FinishLength
				if event.IsError {
					if !r.send(core.StreamItem{
						Kind:  "error",
						Error: &core.StreamError{Message: event.Result},
					}) {
						return
					}
				}
			case event.IsError || strings.HasPrefix(event.Subtype, "error"):
				reason = core.FinishRefusal
				if !r.send(core.StreamItem{
					Kind:  "error",
					Error: &core.StreamError{Message: event.Result},
				}) {
					return
				}
			}
			if !r.send(core.StreamItem{Kind: "finish", FinishReason: reason}) {
				return
			}
			r.tr.markSent(r.session, r.request)
			r.exitQuietly()
			return
		}
	}
	// The CLI's stdout closed without a result event: the run's stream
	// breaks with what the exit had to say.
	r.exitQuietly()
}

// exitQuietly waits for the CLI to exit after its stream is consumed.
func (r *reader) exitQuietly() {
	if err := r.proc.Wait(); err != nil {
		r.log.Warn("claudeagent: CLI exit", "err", err, "stderr", r.proc.Stderr())
	}
}
