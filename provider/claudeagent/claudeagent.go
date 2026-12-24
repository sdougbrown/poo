// Package claudeagent implements a chat transport over the Claude Code CLI.
//
// Poo owns the session: history, tools, permissions, hooks and compaction.
// The CLI is the model backend. Each model request is one CLI turn. Tool calls
// return to poo through an in-process Model Context Protocol server, and poo
// answers them on the next request.
package claudeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// Provider is the endpoint name that serves cli_agent models through this
// transport.
const Provider = "claude-agent"

const neutralSystemPrompt = "You are an assistant."

// Options configures the transport.
type Options struct {
	// Executable is the Claude Code CLI's path or command name. Empty runs
	// "claude" from PATH.
	Executable string
	// Dir is the CLI's working directory. Empty inherits the caller's.
	Dir string
	// Env is the CLI's base environment. Empty inherits os.Environ.
	Env []string
	// Logger receives the transport's notes. Nil discards them.
	Logger *slog.Logger
}

// Transport is a core.ChatTransport over the Claude Code CLI.
type Transport struct {
	opts     Options
	log      *slog.Logger
	mu       sync.Mutex
	sessions map[string]*session
	closed   bool
}

// New returns a transport.
func New(opts Options) *Transport {
	if opts.Executable == "" {
		opts.Executable = "claude"
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Transport{
		opts:     opts,
		log:      log,
		sessions: map[string]*session{},
	}
}

// Stream sends one request to the CLI and returns its response stream.
func (t *Transport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	if req.ModelInfo.API != "" && req.ModelInfo.API != core.APICLIAgent {
		return nil, core.Rendered{}, &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: fmt.Sprintf("claudeagent: a %s request cannot be served by the claude-agent transport", req.ModelInfo.API),
		}
	}
	rendered := core.Rendered{
		API:       core.APICLIAgent,
		Messages:  len(req.Messages),
		SessionID: req.SessionID,
	}
	policy := support.DefaultPolicy().With(req.ModelInfo.Retry)
	open := func(ctx context.Context) (support.Reader, error) {
		s, err := t.session(req.SessionID)
		if err != nil {
			return nil, err
		}
		s.opMu.Lock()
		defer s.opMu.Unlock()
		return s.stream(ctx, req)
	}
	reader, attempt, err := support.OpenWithRetry(ctx, policy, open, req.OnAttempt)
	if err != nil {
		return nil, rendered, err
	}
	return support.NewRetrying(ctx, policy, open, req.OnAttempt, reader, attempt), rendered, nil
}

// Fork refuses: the CLI holds the conversation, so a request snapshot cannot be
// replayed with appended messages.
func (t *Transport) Fork(context.Context, core.Rendered, []core.Message, int, core.ForkOptions) (core.StreamReader, error) {
	return nil, &core.ProviderError{
		Kind:    core.ProviderKindInvalidRequest,
		Message: "the claude-agent transport cannot fork a request",
	}
}

// CloseSession stops the CLI processes a session started, including its
// compaction side session.
func (t *Transport) CloseSession(sessionID string) error {
	t.mu.Lock()
	var closing []*session
	for id, s := range t.sessions {
		if id == sessionID || id == core.SideSessionID(sessionID) {
			closing = append(closing, s)
			delete(t.sessions, id)
		}
	}
	t.mu.Unlock()
	var errs []error
	for _, s := range closing {
		if err := s.close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close stops every CLI process the transport started.
func (t *Transport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	sessions := make([]*session, 0, len(t.sessions))
	for _, s := range t.sessions {
		sessions = append(sessions, s)
	}
	t.sessions = map[string]*session{}
	t.mu.Unlock()
	var errs []error
	for _, s := range sessions {
		if err := s.close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (t *Transport) session(id string) (*session, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, &core.ProviderError{Kind: core.ProviderKindInvalidRequest, Message: "claudeagent: the transport is closed"}
	}
	s := t.sessions[id]
	if s == nil {
		s = &session{
			tr:      t,
			pending: map[string]pendingCall{},
			results: map[string]toolResult{},
		}
		t.sessions[id] = s
	}
	return s, nil
}

type session struct {
	tr   *Transport
	opMu sync.Mutex

	mu             sync.Mutex
	closed         bool
	opCancel       context.CancelFunc
	proc           *process
	active         *stream
	seen           []string
	system         string
	model          string
	effort         string
	toolsHash      string
	awaiting       bool
	waiting        []string
	waitingMatches map[string]toolMatch
	results        map[string]toolResult
	pending        map[string]pendingCall
}

func (s *session) stream(ctx context.Context, req core.ChatRequest) (_ *streamReader, err error) {
	opCtx, opCancel := context.WithCancel(ctx)
	defer func() {
		if err != nil {
			opCancel()
		}
	}()
	system, conv := splitSystem(req.Messages)
	if strings.TrimSpace(system) == "" {
		system = neutralSystemPrompt
	}
	model := req.Model
	if model == "" {
		model = req.ModelInfo.ModelID
	}
	effort, err := effortArg(req.Reasoning)
	if err != nil {
		return nil, err
	}
	var specs []core.ToolSpec
	if req.ModelInfo.Tools.Mode != core.ToolsNone {
		specs = req.Tools
	}
	tools, nameMap, toolsHash := buildTools(specs)
	fps := fingerprints(conv)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, &core.ProviderError{Kind: core.ProviderKindInvalidRequest, Message: "claudeagent: the session is closed"}
	}
	if s.active != nil {
		s.mu.Unlock()
		return nil, &core.ProviderError{Kind: core.ProviderKindInvalidRequest, Message: "claudeagent: a request is already active on this session"}
	}
	if s.opCancel != nil {
		s.opCancel()
	}
	s.opCancel = opCancel
	ctx = opCtx
	proc := s.proc
	seen := append([]string(nil), s.seen...)
	compatible := proc != nil && proc.alive() &&
		s.system == system && s.model == model && s.effort == effort && s.toolsHash == toolsHash &&
		len(fps) >= len(seen) && equalStrings(seen, fps[:len(seen)])
	awaiting := s.awaiting
	waiting := append([]string(nil), s.waiting...)
	s.mu.Unlock()

	mode := "reset"
	var newMsgs []core.Message
	var results map[string]toolResult
	if compatible {
		rest := conv[len(seen):]
		if awaiting {
			if len(rest) > 0 && rest[0].Role == core.RoleAssistant {
				rest = rest[1:]
			}
			if len(rest) > 0 && allRole(rest, core.RoleTool) {
				if r, err := toolResultsFromMessages(rest); err == nil && allWaitingResults(waiting, r) {
					mode = "continue"
					results = r
				}
			}
		} else {
			if len(rest) > 0 && rest[0].Role == core.RoleAssistant {
				rest = rest[1:]
			}
			if len(rest) > 0 && allRole(rest, core.RoleUser) {
				mode = "new-user"
				newMsgs = rest
			}
		}
	}

	var resetBlocks []wireBlock
	var userBlocks []wireBlock
	switch mode {
	case "reset":
		resetBlocks, err = renderResetBlocks(conv)
		if err != nil {
			return nil, err
		}
	case "new-user":
		userBlocks, err = renderUserBlocks(newMsgs)
		if err != nil {
			return nil, err
		}
	}

	if mode == "reset" {
		if err := s.killProcess(nil); err != nil {
			s.tr.log.Warn("claudeagent: stopping the old CLI", "err", err)
		}
		proc, err = startProcess(ctx, processConfig{
			executable:   s.tr.opts.Executable,
			dir:          s.tr.opts.Dir,
			env:          s.tr.opts.Env,
			model:        model,
			effort:       effort,
			systemPrompt: system,
			tools:        tools,
			log:          s.tr.log,
		}, s)
		if err != nil {
			return nil, err
		}
		st := newStream(ctx, s, proc, nameMap)
		s.mu.Lock()
		s.proc = proc
		s.active = st
		s.system = system
		s.model = model
		s.effort = effort
		s.toolsHash = toolsHash
		s.seen = fps
		s.awaiting = false
		s.waiting = nil
		s.waitingMatches = nil
		s.results = map[string]toolResult{}
		s.pending = map[string]pendingCall{}
		s.mu.Unlock()
		s.startWatchdog(st)
		if err := proc.writeJSONContext(ctx, userEvent{Type: "user", Message: wireUserTurn{Role: "user", Content: resetBlocks}}); err != nil {
			s.failSetup(st, proc, err)
			return nil, fmt.Errorf("claudeagent: send turn: %w", asProviderError(err, core.ProviderKindNetwork))
		}
		return newReader(st), nil
	}

	if mode == "new-user" {
		if proc == nil || !proc.alive() {
			return nil, &core.ProviderError{Kind: core.ProviderKindServer, Message: "claudeagent: the CLI exited before the turn"}
		}
		st := newStream(ctx, s, proc, nameMap)
		s.mu.Lock()
		s.active = st
		s.seen = fps
		s.awaiting = false
		s.waiting = nil
		s.waitingMatches = nil
		s.results = map[string]toolResult{}
		s.pending = map[string]pendingCall{}
		s.mu.Unlock()
		s.startWatchdog(st)
		if err := proc.writeJSONContext(ctx, userEvent{Type: "user", Message: wireUserTurn{Role: "user", Content: userBlocks}}); err != nil {
			s.failSetup(st, proc, err)
			return nil, fmt.Errorf("claudeagent: send turn: %w", asProviderError(err, core.ProviderKindNetwork))
		}
		return newReader(st), nil
	}

	st := newStream(ctx, s, proc, nameMap)
	s.mu.Lock()
	s.active = st
	s.seen = fps
	s.awaiting = false
	s.results = results
	if s.pending == nil {
		s.pending = map[string]pendingCall{}
	}
	s.mu.Unlock()
	s.startWatchdog(st)
	if err := s.flushToolResults(proc); err != nil {
		s.failSetup(st, proc, err)
		return nil, fmt.Errorf("claudeagent: return tool results: %w", asProviderError(err, core.ProviderKindNetwork))
	}
	return newReader(st), nil
}

func effortArg(reasoning string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(reasoning))
	switch v {
	case "", "default", "off", "none":
		return "", nil
	case "low", "medium", "high", "xhigh", "max":
		return v, nil
	default:
		return "", &core.ProviderError{
			Kind:    core.ProviderKindInvalidRequest,
			Message: fmt.Sprintf("claudeagent: the CLI does not take reasoning %q; use low, medium, high, xhigh or max", reasoning),
		}
	}
}

func allRole(messages []core.Message, role core.Role) bool {
	for _, m := range messages {
		if m.Role != role {
			return false
		}
	}
	return len(messages) > 0
}

type toolMatch struct {
	name      string
	arguments json.RawMessage
}

func canonicalJSON(raw json.RawMessage) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return strings.TrimSpace(string(raw))
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return strings.TrimSpace(string(raw))
	}
	return string(encoded)
}

func allWaitingResults(waiting []string, results map[string]toolResult) bool {
	if len(waiting) == 0 {
		return false
	}
	for _, id := range waiting {
		if _, ok := results[id]; !ok {
			return false
		}
	}
	return true
}

func (s *session) startWatchdog(st *stream) {
	go func() {
		select {
		case <-st.ctx.Done():
			s.abandonStream(st, st.ctx.Err())
		case <-st.localDone:
		}
	}()
}

func (s *session) failSetup(st *stream, proc *process, err error) {
	s.mu.Lock()
	if s.active == st {
		s.active = nil
	}
	if s.proc == proc {
		s.proc = nil
	}
	s.seen = nil
	s.awaiting = false
	s.waiting = nil
	s.waitingMatches = nil
	s.results = nil
	s.pending = map[string]pendingCall{}
	s.mu.Unlock()
	st.abort(err)
	_ = proc.close()
}

func (s *session) handleEvent(p *process, env *wireEnvelope, raw []byte) {
	s.mu.Lock()
	st := s.active
	if s.proc != p {
		st = nil
	}
	s.mu.Unlock()
	if st == nil {
		return
	}
	st.handle(env, raw)
}

func (s *session) handleToolCall(p *process, call pendingCall) {
	s.mu.Lock()
	if s.proc != p {
		s.mu.Unlock()
		p.respondMCPJSONError(call.requestID, call.mcpID, -32603, "the tool session is gone")
		return
	}
	if call.toolUseID == "" {
		var candidates []string
		for _, id := range s.waiting {
			if _, ok := s.pending[id]; ok {
				continue
			}
			match, ok := s.waitingMatches[id]
			if !ok {
				continue
			}
			if match.name == call.exposedName && canonicalJSON(match.arguments) == canonicalJSON(call.arguments) {
				candidates = append(candidates, id)
			}
		}
		if len(candidates) == 1 {
			call.toolUseID = candidates[0]
		} else if len(candidates) > 1 {
			s.mu.Unlock()
			p.respondMCPJSONError(call.requestID, call.mcpID, -32602, "the tool call matched more than one tool use")
			return
		}
	}
	if call.toolUseID == "" {
		s.mu.Unlock()
		p.respondMCPJSONError(call.requestID, call.mcpID, -32602, "the tool call carried no tool use id")
		return
	}
	if result, ok := s.results[call.toolUseID]; ok {
		delete(s.results, call.toolUseID)
		s.mu.Unlock()
		if err := p.respondToolResult(call, result); err != nil {
			p.cancelProcess()
		}
		return
	}
	if s.pending == nil {
		s.pending = map[string]pendingCall{}
	}
	s.pending[call.toolUseID] = call
	s.mu.Unlock()
}

func (s *session) flushToolResults(p *process) error {
	type response struct {
		call   pendingCall
		result toolResult
	}
	var responses []response
	s.mu.Lock()
	for id, call := range s.pending {
		if result, ok := s.results[id]; ok {
			responses = append(responses, response{call: call, result: result})
			delete(s.pending, id)
			delete(s.results, id)
		}
	}
	s.mu.Unlock()
	for _, r := range responses {
		if err := p.respondToolResult(r.call, r.result); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) completeTools(st *stream, ids []string) {
	s.mu.Lock()
	if s.active == st {
		s.active = nil
		s.awaiting = true
		s.waiting = ids
		s.waitingMatches = make(map[string]toolMatch, len(ids))
		for _, id := range ids {
			if match, ok := st.toolMatches[id]; ok {
				s.waitingMatches[id] = match
			}
		}
		if s.results == nil {
			s.results = map[string]toolResult{}
		}
	}
	s.mu.Unlock()
	st.finish(nil)
}

func (s *session) completeStream(st *stream) {
	s.mu.Lock()
	if s.active == st {
		s.active = nil
	}
	s.mu.Unlock()
	st.finish(nil)
}

func (s *session) failStream(st *stream, err error) {
	s.mu.Lock()
	if s.active == st {
		s.active = nil
	}
	p := s.proc
	s.proc = nil
	s.seen = nil
	s.awaiting = false
	s.waiting = nil
	s.waitingMatches = nil
	s.results = nil
	s.pending = map[string]pendingCall{}
	s.mu.Unlock()
	st.finish(err)
	if p != nil {
		p.cancelProcess()
	}
}

func (s *session) abandonStream(st *stream, cause error) {
	s.mu.Lock()
	if s.active != st {
		s.mu.Unlock()
		return
	}
	p := s.proc
	s.active = nil
	s.proc = nil
	s.seen = nil
	s.awaiting = false
	s.waiting = nil
	s.waitingMatches = nil
	s.results = nil
	s.pending = map[string]pendingCall{}
	s.mu.Unlock()
	st.abort(cause)
	if p != nil {
		_ = p.close()
	}
}

func (s *session) processExited(p *process, err error) {
	s.mu.Lock()
	if s.proc != p {
		s.mu.Unlock()
		return
	}
	st := s.active
	s.proc = nil
	s.active = nil
	s.seen = nil
	s.awaiting = false
	s.waiting = nil
	s.waitingMatches = nil
	s.results = nil
	s.pending = map[string]pendingCall{}
	s.mu.Unlock()
	if st == nil {
		return
	}
	prefix := "the Claude CLI exited"
	if err != nil {
		prefix += ": " + err.Error()
	}
	message := prefix
	if detail := strings.TrimSpace(p.stderr.String()); detail != "" {
		if len(detail) > 2000 {
			detail = "…" + detail[len(detail)-2000:]
		}
		message += ": " + detail
	}
	st.finish(cliError(0, "cli_exit", "", "", message, core.ProviderKindServer))
}

func (s *session) close() error {
	s.mu.Lock()
	s.closed = true
	cancel := s.opCancel
	s.opCancel = nil
	p := s.proc
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if p != nil {
		p.cancelProcess()
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	err := s.killProcess(errors.New("claudeagent: the session closed"))
	if err != nil {
		s.tr.log.Warn("claudeagent: closing the session", "err", err)
	}
	return err
}

func (s *session) killProcess(cause error) error {
	s.mu.Lock()
	p := s.proc
	st := s.active
	s.proc = nil
	s.active = nil
	s.seen = nil
	s.awaiting = false
	s.waiting = nil
	s.waitingMatches = nil
	s.results = nil
	s.pending = map[string]pendingCall{}
	s.mu.Unlock()
	if st != nil && cause != nil {
		st.abort(cause)
	}
	if p != nil {
		return p.close()
	}
	return nil
}

type streamReader struct {
	st        *stream
	closeOnce sync.Once
}

func newReader(st *stream) *streamReader { return &streamReader{st: st} }

func (r *streamReader) Next() (core.StreamItem, error) {
	st := r.st
	for {
		select {
		case item, ok := <-st.items:
			if !ok {
				return core.StreamItem{}, st.end()
			}
			return item, nil
		case <-st.abortCh:
			return core.StreamItem{}, st.abortError()
		case <-st.ctx.Done():
			return core.StreamItem{}, st.ctx.Err()
		}
	}
}

func (r *streamReader) Close() error {
	r.closeOnce.Do(func() {
		st := r.st
		st.stopWatchdog()
		if !st.isTerminal() {
			st.session.abandonStream(st, errors.New("claudeagent: the stream was closed"))
		}
	})
	return nil
}

func (r *streamReader) ReportUsage() *core.UsageReport { return r.st.reportedUsageReport() }

type stream struct {
	// rateLimit is the last limit the CLI reported during this turn.
	rateLimit *wireRateLimit

	session *session
	proc    *process
	ctx     context.Context
	names   map[string]string
	started time.Time

	items     chan core.StreamItem
	stop      chan struct{}
	abortCh   chan struct{}
	localDone chan struct{}
	stopOnce  sync.Once
	abortOnce sync.Once
	doneOnce  sync.Once

	mu            sync.Mutex
	terminal      bool
	endErr        error
	abortErrV     error
	reportedUsage *core.UsageReport

	// Parse state is owned by the process mux goroutine.
	msgID            string
	streamActive     bool
	streamedText     bool
	streamedThinking bool
	fallbackText     bool
	fallbackThinking bool
	stopReason       string
	toolUses         []core.ToolCallDelta
	toolIndex        map[string]int
	toolMatches      map[string]toolMatch
	exposed          map[string]string
	usage            *wireUsage
	usageEmitted     bool
	firstDelta       time.Time
}

func newStream(ctx context.Context, s *session, p *process, names map[string]string) *stream {
	copied := make(map[string]string, len(names))
	exposed := make(map[string]string, len(names))
	for k, v := range names {
		copied[k] = v
		exposed[v] = k
	}
	return &stream{
		session:     s,
		proc:        p,
		ctx:         ctx,
		names:       copied,
		exposed:     exposed,
		started:     time.Now(),
		items:       make(chan core.StreamItem, 64),
		stop:        make(chan struct{}),
		abortCh:     make(chan struct{}),
		localDone:   make(chan struct{}),
		toolIndex:   map[string]int{},
		toolMatches: map[string]toolMatch{},
	}
}

func (s *stream) send(item core.StreamItem) bool {
	select {
	case s.items <- item:
		return true
	case <-s.stop:
		return false
	}
}

func (s *stream) sendDelta(kind, text string) bool {
	if text == "" {
		return true
	}
	if s.firstDelta.IsZero() {
		s.firstDelta = time.Now()
	}
	return s.send(core.StreamItem{Kind: "delta", Delta: &core.Delta{Kind: kind, Text: text}})
}

func (s *stream) finish(err error) {
	s.mu.Lock()
	if s.terminal {
		s.mu.Unlock()
		return
	}
	s.terminal = true
	s.endErr = err
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stop) })
	s.stopWatchdog()
	close(s.items)
}

func (s *stream) abort(err error) {
	s.mu.Lock()
	s.abortErrV = err
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stop) })
	s.stopWatchdog()
	s.abortOnce.Do(func() { close(s.abortCh) })
}

func (s *stream) stopWatchdog() {
	s.doneOnce.Do(func() { close(s.localDone) })
}

func (s *stream) isTerminal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminal
}

func (s *stream) end() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endErr != nil {
		return s.endErr
	}
	return io.EOF
}

func (s *stream) abortError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.abortErrV != nil {
		return s.abortErrV
	}
	return errors.New("claudeagent: the stream was aborted")
}

func (s *stream) handle(env *wireEnvelope, raw []byte) {
	switch env.Type {
	case "rate_limit_event":
		s.rateLimit = env.RateLimit
	case "stream_event":
		s.handleStreamEvent(env.Event)
	case "assistant":
		s.handleAssistant(env)
	case "result":
		s.handleResult(env)
	}
}

type streamEvent struct {
	Type         string            `json:"type"`
	Index        int               `json:"index"`
	ContentBlock *assistantBlock   `json:"content_block"`
	Delta        *streamDelta      `json:"delta"`
	Message      *assistantMessage `json:"message"`
	Usage        *wireUsage        `json:"usage"`
}

type streamDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}

type assistantMessage struct {
	ID         string           `json:"id"`
	Model      string           `json:"model"`
	Content    []assistantBlock `json:"content"`
	Usage      *wireUsage       `json:"usage"`
	StopReason string           `json:"stop_reason"`
}

type assistantBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
}

func (s *stream) startMessage(id string) {
	s.msgID = id
	s.streamActive = true
	s.streamedText = false
	s.streamedThinking = false
	s.fallbackText = false
	s.fallbackThinking = false
	s.stopReason = ""
	s.toolUses = nil
	s.toolIndex = map[string]int{}
	s.toolMatches = map[string]toolMatch{}
	s.usage = nil
	s.usageEmitted = false
}

func (s *stream) handleStreamEvent(raw json.RawMessage) {
	var ev streamEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		if ev.Message != nil {
			s.startMessage(ev.Message.ID)
			s.mergeUsage(ev.Message.Usage)
		}
	case "content_block_start":
		if ev.ContentBlock != nil {
			switch ev.ContentBlock.Type {
			case "text":
				if ev.ContentBlock.Text != "" {
					s.streamedText = true
					if !s.sendDelta("text", ev.ContentBlock.Text) {
						return
					}
				}
			case "thinking":
				if ev.ContentBlock.Thinking != "" {
					s.streamedThinking = true
					if !s.sendDelta("thinking", ev.ContentBlock.Thinking) {
						return
					}
				}
			}
		}
	case "content_block_delta":
		if ev.Delta == nil {
			return
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				s.streamedText = true
				s.sendDelta("text", ev.Delta.Text)
			}
		case "thinking_delta":
			if ev.Delta.Thinking != "" {
				s.streamedThinking = true
				s.sendDelta("thinking", ev.Delta.Thinking)
			}
		}
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			s.stopReason = ev.Delta.StopReason
		}
		s.mergeUsage(ev.Usage)
	case "message_stop":
		s.handleMessageStop()
	}
}

func (s *stream) handleAssistant(env *wireEnvelope) {
	if env.ParentToolUseID != nil {
		return
	}
	var msg assistantMessage
	if err := json.Unmarshal(env.Message, &msg); err != nil {
		return
	}
	if msg.Model == "<synthetic>" {
		return
	}
	if s.msgID == "" {
		s.startMessage(msg.ID)
	} else if msg.ID != "" && msg.ID != s.msgID {
		if s.streamActive {
			s.startMessage(msg.ID)
		} else {
			s.msgID = msg.ID
		}
	}
	if s.stopReason == "" && msg.StopReason != "" {
		s.stopReason = msg.StopReason
	}
	s.mergeUsage(msg.Usage)
	sawToolUse := false
	for _, block := range msg.Content {
		switch block.Type {
		case "text":
			if !s.streamedText && !s.fallbackText && block.Text != "" {
				s.fallbackText = true
				if !s.sendDelta("text", block.Text) {
					return
				}
			}
		case "thinking":
			if !s.streamedThinking && !s.fallbackThinking && block.Thinking != "" {
				s.fallbackThinking = true
				if !s.sendDelta("thinking", block.Thinking) {
					return
				}
			}
		case "tool_use":
			if block.ID == "" {
				continue
			}
			if _, ok := s.toolIndex[block.ID]; ok {
				continue
			}
			args := bytes.TrimSpace(block.Input)
			if len(args) == 0 {
				args = []byte("{}")
			}
			s.toolIndex[block.ID] = len(s.toolUses)
			s.toolUses = append(s.toolUses, core.ToolCallDelta{
				Index:     len(s.toolUses),
				ID:        block.ID,
				Name:      s.originalName(block.Name),
				Arguments: append(json.RawMessage(nil), args...),
				Complete:  true,
				Origin:    core.CallOriginWire,
			})
			s.toolMatches[block.ID] = toolMatch{
				name:      s.exposedName(block.Name),
				arguments: append(json.RawMessage(nil), args...),
			}
			sawToolUse = true
		}
	}
	if sawToolUse && !s.streamActive && (s.stopReason == "" || s.stopReason == "tool_use") {
		s.emitUsage()
		s.finishToolCalls()
	}
}

func (s *stream) originalName(exposed string) string {
	if name, ok := s.names[exposed]; ok {
		return name
	}
	return exposed
}

func (s *stream) exposedName(name string) string {
	if _, ok := s.names[name]; ok {
		return name
	}
	if exposed, ok := s.exposed[name]; ok {
		return exposed
	}
	return name
}

func (s *stream) mergeUsage(u *wireUsage) {
	if u == nil {
		return
	}
	if s.usage == nil {
		copied := *u
		s.usage = &copied
		return
	}
	if u.InputTokens > 0 {
		s.usage.InputTokens = u.InputTokens
	}
	if u.OutputTokens > 0 {
		s.usage.OutputTokens = u.OutputTokens
	}
	if u.CacheReadInputTokens > 0 {
		s.usage.CacheReadInputTokens = u.CacheReadInputTokens
	}
	if u.CacheCreationInputTokens > 0 {
		s.usage.CacheCreationInputTokens = u.CacheCreationInputTokens
	}
}

func (s *stream) emitUsage() {
	if s.usage == nil || s.usageEmitted {
		return
	}
	s.usageEmitted = true
	u := s.usage
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadInputTokens == 0 && u.CacheCreationInputTokens == 0 {
		return
	}
	report := &core.UsageReport{
		InputTokens:  u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens: u.OutputTokens,
	}
	if u.CacheReadInputTokens > 0 {
		read := u.CacheReadInputTokens
		report.CacheReadTokens = &read
	}
	if !s.firstDelta.IsZero() {
		report.TTFTMS = float64(s.firstDelta.Sub(s.started).Microseconds()) / 1000
	}
	s.recordUsage(report)
	s.send(core.StreamItem{Kind: "usage", Usage: report})
}

func (s *stream) recordUsage(report *core.UsageReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reportedUsage != nil {
		return
	}
	copied := *report
	if report.CacheReadTokens != nil {
		read := *report.CacheReadTokens
		copied.CacheReadTokens = &read
	}
	s.reportedUsage = &copied
}

func (s *stream) reportedUsageReport() *core.UsageReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reportedUsage == nil {
		return nil
	}
	copied := *s.reportedUsage
	if s.reportedUsage.CacheReadTokens != nil {
		read := *s.reportedUsage.CacheReadTokens
		copied.CacheReadTokens = &read
	}
	return &copied
}

func (s *stream) sendToolCalls() ([]string, bool) {
	ids := make([]string, 0, len(s.toolUses))
	for i := range s.toolUses {
		call := s.toolUses[i]
		if !s.send(core.StreamItem{Kind: "tool_call", ToolCall: &call}) {
			return nil, false
		}
		ids = append(ids, call.ID)
	}
	return ids, true
}

func (s *stream) finishToolCalls() {
	if s.terminal {
		return
	}
	ids, ok := s.sendToolCalls()
	if !ok {
		return
	}
	if !s.send(core.StreamItem{Kind: "finish", FinishReason: core.FinishToolCalls}) {
		return
	}
	if len(ids) > 0 {
		s.session.completeTools(s, ids)
	} else {
		s.session.completeStream(s)
	}
}

func (s *stream) handleMessageStop() {
	s.streamActive = false
	s.emitUsage()
	if s.terminal {
		return
	}
	if s.stopReason == "tool_use" || (s.stopReason == "" && len(s.toolUses) > 0) {
		if len(s.toolUses) == 0 {
			return
		}
		s.finishToolCalls()
	}
}

func (s *stream) handleResult(env *wireEnvelope) {
	if s.terminal {
		return
	}
	s.mergeUsage(env.Usage)
	s.emitUsage()
	if env.IsError || (env.Subtype != "" && env.Subtype != "success") {
		s.session.failStream(s, limitError(resultError(env), s.rateLimit))
		return
	}
	finish := finishReason(env.StopReason)
	if finish == "" {
		finish = finishReason(s.stopReason)
	}
	if finish == core.FinishToolCalls {
		s.finishToolCalls()
		return
	}
	if !s.send(core.StreamItem{Kind: "finish", FinishReason: finish}) {
		return
	}
	s.session.completeStream(s)
}

func finishReason(stop string) core.FinishReason {
	switch stop {
	case "max_tokens":
		return core.FinishLength
	case "refusal":
		return core.FinishRefusal
	case "tool_use":
		return core.FinishToolCalls
	case "":
		return ""
	default:
		return core.FinishStop
	}
}

func cliError(status int, code, errType, terminalReason, message string, fallback core.ProviderKind) *core.ProviderError {
	perr := support.NewProviderError(status, code, errType, message, fallback)
	if terminalReason == "usage_limit" {
		perr.Kind = core.ProviderKindUsageLimit
		perr.OutputLimit = 0
		perr.PromptTokens = 0
		return perr
	}
	lower := strings.ToLower(message)
	if strings.Contains(lower, "oauth session expired") {
		perr.Kind = core.ProviderKindAuthFailed
		perr.Code = "claude_oauth_expired"
		perr.Message = "Claude Code session expired; run claude auth login in another terminal, then retry here"
		return perr
	}
	if perr.Kind == fallback || perr.Kind == core.ProviderKindInvalidRequest {
		switch {
		case strings.Contains(lower, "usage limit") || strings.Contains(lower, "out of extra usage"):
			perr.Kind = core.ProviderKindUsageLimit
		case strings.Contains(lower, "not logged in") || strings.Contains(lower, "login") || strings.Contains(lower, "authentication"):
			perr.Kind = core.ProviderKindAuthFailed
		}
	}
	return perr
}

func asProviderError(err error, fallback core.ProviderKind) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var perr *core.ProviderError
	if errors.As(err, &perr) {
		return err
	}
	return cliError(0, "", "", "", err.Error(), fallback)
}

// limitError adds what the CLI's limit event says to a failed turn.
//
// The failure says whether the account is out of quota; the event alone does
// not, because a later failure of another sort can follow it. A refusal that
// reads as a rate limit is a usage limit when the event says the account's
// limit rejected it. The reset is the latest one among the limits the event
// shows as blocking.
func limitError(err error, limit *wireRateLimit) error {
	var perr *core.ProviderError
	if limit == nil || !errors.As(err, &perr) {
		return err
	}
	rejected := limit.Status == "rejected"
	switch {
	case perr.Kind == core.ProviderKindUsageLimit:
	case perr.Kind == core.ProviderKindRateLimited && rejected:
		perr.Kind = core.ProviderKindUsageLimit
	default:
		return err
	}
	var latest float64
	if rejected {
		latest = limit.ResetsAt
	}
	for _, window := range limit.UnifiedWindows {
		if window.Status == "rejected" || window.Utilization >= 1 {
			latest = max(latest, window.ResetsAt)
		}
	}
	if latest > 0 {
		perr.ResetsAt = time.Unix(int64(latest), 0)
	}
	return err
}

func resultError(env *wireEnvelope) error {
	message := strings.TrimSpace(env.Result)
	if message == "" && len(env.Errors) > 0 {
		message = strings.TrimSpace(strings.Join(env.Errors, "; "))
	}
	if message == "" {
		message = "the Claude CLI reported an error"
		if env.Subtype != "" && env.Subtype != "success" {
			message += " (" + env.Subtype + ")"
		}
	}
	code := env.APIErrorType
	if code == "" {
		code = env.Subtype
	}
	return cliError(env.APIErrorStatus, code, env.APIErrorType, env.TerminalReason, message, core.ProviderKindInvalidRequest)
}
