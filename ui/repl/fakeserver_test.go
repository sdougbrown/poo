package repl

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// fakeServer is a poo server for tests: it speaks the protocol over
// pipes and runs one scripted run. The decisions it received, and the
// requests it answered, are fields the test reads back.
type fakeServer struct {
	shared, busy, gone, failClose bool
	exits                         []string
	// t is the test the server runs in.
	t *testing.T

	// mu guards the fields below.
	mu sync.Mutex
	// decisions are the answers the client sent, in order.
	decisions []string
	// answerIDs are the request IDs the answers echoed, beside decisions.
	answerIDs []string
	// prompts are the prompts the client sent.
	prompts []string
	// switches are the model names the client configured, in order.
	switches []string
	// levels are the reasoning levels the client configured, in order.
	levels []string
	// closed says the client closed the session.
	closed bool
	// noNewState makes the session's live-state pulls answer nothing
	// newer, the way a connection that already holds the revision sees.
	noNewState bool
	// settleGate is the pull handshake: armSettleGate creates it, the
	// first live-state pull after the arm closes it, and the run holds
	// its settle on it — so the footer's fill is drawn before the
	// settle can redraw the frame under a reading test.
	settleGate chan struct{}
	// holdSettle makes the run's settle wait for the handshake, so a
	// test reads the pull-drawn fill before the settle repaints.
	holdSettle bool
	// beforeClose runs before the server answers session/close.
	beforeClose func()
	// methods are the request methods the client sent, in order.
	methods []string
	// handshake is the params the client's poo/initialize carried.
	handshake protocol.InitializeParams
	// history is what session/history pages, oldest first.
	history           []protocol.HistoryItem
	toolInput         string
	toolInputRequests []protocol.ToolInputParams
	refuseToolInput   bool
	// historyPageSize is the page size session/history answers with,
	// ignoring the limit the request named: the server does not honor
	// the request. Zero honors it.
	historyPageSize        int
	historyRejectsThinking bool
	// recoveredTail and interrupted are what session/load reports it
	// recovered.
	recoveredTail bool
	interrupted   []string
	// cancels are the run ids the client's cancels named, in order.
	cancels []string
	// cancelBase is how many cancels had arrived when the server
	// accepted the run. The client cancels a run only after the reply
	// that names it, so this run's cancel is the first one past this
	// count, whenever the run's goroutine reaches its hold.
	cancelBase int
	// refusePrompt makes run/prompt refuse, for the refusal tests.
	refusePrompt bool
	// dropOnPrompt makes the server hang up on run/prompt without
	// answering, the way a server that died mid-call would.
	dropOnPrompt bool
	// refuseHistory makes session/history refuse, for the refusal tests.
	refuseHistory bool
	// refuseLoad makes session/load refuse, for the refusal tests.
	refuseLoad bool
	// messages are the run/message texts the client sent, in order.
	messages []string
	// refuseMessage makes run/message refuse, for the refusal tests.
	refuseMessage bool
	// askSummary is the ask's summary the last tool.call named.
	askSummary string
	// sig is the server's signal: each record a wait reads — a prompt,
	// a message, a cancel, a decision — closes it when it lands, so
	// the wait ends on the record instead of a poll.
	sig changedSignal
	// holdRun keeps the run open until the client cancels it, so a
	// test has a run to stop.
	holdRun bool
	// beforeHold, when set, runs in the held run before it takes its
	// count of cancels, so a test can land a cancel ahead of the hold
	// instead of racing the run's goroutine.
	beforeHold func()
	// staleSettle sends a settle for a run that is not the session's
	// before the real one, so a test can watch the guard that ignores
	// it. staleSettled closes once it has gone out.
	staleSettle  bool
	staleSettled chan struct{}
	// askWhen holds the ask back until the test closes it, so the
	// test can type ahead of the ask.
	askWhen chan struct{}
	// sessionName is the name create and load report for the session.
	sessionName string
	// sessionMode is the persistence mode create and load report; empty
	// uses logged.
	sessionMode string
	// warnings are the session warnings create reports.
	warnings []string
	// chat is the model the session talks to.
	chat string
	// decider is the model the session's decider role answers to, empty
	// when the session holds none. deciderSwitches collects every model
	// a configure moved the role to, the way switches does for chat.
	decider         string
	deciderSwitches []string
	// liveDecider, when set, is the decider the configure handler
	// answers with: a decider another connection moved after this
	// session's open, which only a fresh ask can see.
	liveDecider string
	// state is the live state the server holds, and rev its revision;
	// opening is the registration number the session answers with.
	state   protocol.LiveState
	rev     int64
	opening int64
	// level is the reasoning level the session runs at.
	level string
	// refreshes counts the model lists the client asked the server to reprobe
	// for, so a test can tell `/models` from `/model`.
	refreshes int
	// refuseRefresh makes a models/list that asks for a reprobe refuse, for the
	// tests of a refresh that fails: the session's opening list still answers.
	refuseRefresh bool
	// changedAtStartup, when set, is the catalog the server's own startup
	// probe replaced the one it cached with: the handshake answer is followed
	// at once by a models/changed, as the wire sends it.
	changedAtStartup []fakeModel
	// modelsAsks counts every models/list the client made, refresh or not,
	// so a test can tell a reread from the opening's one read.
	modelsAsks int
	// models is the catalog the server lists. A test sets it before
	// pipeUp to put more names in front of the client; a nil catalog is
	// the shared one, fakeModels.
	models []fakeModel
	// replyAs answers a switch with this model name instead of the one
	// asked for, the way a server that normalises or aliases a name
	// would: the client's catalog may hold no entry for the answer.
	replyAs string
	// script is the run the server plays for a prompt. A test sets it
	// before pipeUp; a nil script plays run, the script the shared
	// cases read.
	script        func(*fakeServer)
	compacts      []protocol.CompactParams
	compactResult protocol.CompactResult
	compactErr    string

	in *bufio.Reader
	// w writes to the client.
	w io.Writer
	// writeMu guards w.
	writeMu sync.Mutex
}

// pipeUp starts a fake server over a pipe pair and returns the ends
// the client holds.
func pipeUp(t *testing.T, server *fakeServer) (stdin io.WriteCloser, stdout io.ReadCloser) {
	t.Helper()
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	server.in = bufio.NewReader(serverRead)
	server.w = serverWrite
	if server.chat == "" {
		server.chat = "gemma4"
	}
	go server.serve()
	t.Cleanup(func() {
		serverWrite.Close()
		serverRead.Close()
	})
	return clientWrite, clientRead
}

// serve reads the client's lines until the pipe closes.
func (s *fakeServer) serve() {
	for {
		line, err := s.in.ReadString('\n')
		if err != nil {
			return
		}
		s.line([]byte(strings.TrimSpace(line)))
	}
}

// line answers one client message.
func (s *fakeServer) line(line []byte) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return
	}
	// A message with an id and no method is the client's answer to
	// the ask the server sent.
	if req.Method == "" && len(req.ID) > 0 {
		s.answer(line)
		return
	}
	s.mu.Lock()
	s.methods = append(s.methods, req.Method)
	s.mu.Unlock()
	switch req.Method {
	case protocol.MethodInitialize:
		s.mu.Lock()
		_ = json.Unmarshal(req.Params, &s.handshake)
		s.mu.Unlock()
		s.reply(req.ID, map[string]any{
			"protocol_version": 1,
			"build":            map[string]any{"name": "poo-test"},
			"profiles":         []any{},
			"models":           map[string]any{},
			"capabilities":     map[string]any{"live_state": true, "attach": s.shared},
		})
		if s.changedAtStartup != nil {
			// Queued right behind the handshake's answer, the way the
			// server's own startup discovery sends it: the client has not
			// read its cached listing yet.
			s.mu.Lock()
			s.models = s.changedAtStartup
			s.mu.Unlock()
			s.notify(protocol.MethodModelsChanged, protocol.ModelsChangedParams{})
		}
	case protocol.MethodSessionCreate:
		s.mu.Lock()
		s.closed = false
		chat := s.chat
		s.publishLocked(func(state *protocol.LiveState) {
			state.Session.ID = "s1"
			state.Session.Name = s.sessionName
			state.Session.WorkingDir = "/sessions/workdir"
			state.Model.Chat = chat
			state.Model.Reasoning = s.level
			state.Model.ContextLimit = s.windowOf(chat)
			state.Model.InputLimit = s.inputOf(chat)
			state.Context.Limit = core.PromptLimitOf(state.Model.ContextLimit, state.Model.InputLimit)
		})
		s.mu.Unlock()
		response := map[string]any{
			"session_id": "s1",
			"mode":       "logged",
			"tools":      []any{},
			"models":     map[string]any{"chat": chat, "decider": s.decider},
			"opening":    s.openingNum(),
		}
		if s.sessionName != "" {
			response["name"] = s.sessionName
		}
		if s.sessionMode != "" {
			response["mode"] = s.sessionMode
		}
		if len(s.warnings) > 0 {
			response["warnings"] = s.warnings
		}
		s.reply(req.ID, response)
	case protocol.MethodSessionLoad:
		if s.refuseLoad {
			s.fail(req.ID, "no_load", "the session's load is not readable")
			return
		}
		var params protocol.LoadParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.closed = false
		s.publishLocked(func(state *protocol.LiveState) {
			state.Session.ID = params.SessionID
			state.Session.Name = s.sessionName
			state.Session.WorkingDir = "/sessions/workdir"
			state.Model.Chat = s.chat
			state.Model.Reasoning = s.level
			state.Model.ContextLimit = s.windowOf(s.chat)
			state.Model.InputLimit = s.inputOf(s.chat)
			state.Context.Limit = core.PromptLimitOf(state.Model.ContextLimit, state.Model.InputLimit)
		})
		response := map[string]any{
			"session_id": params.SessionID,
			"mode":       "logged",
			"tools":      []any{},
			"models":     s.rolesAnswer(),
			"opening":    s.openingNum(),
		}
		if s.sessionName != "" {
			response["name"] = s.sessionName
		}
		if s.sessionMode != "" {
			response["mode"] = s.sessionMode
		}
		if len(s.warnings) > 0 {
			response["warnings"] = s.warnings
		}
		if s.recoveredTail {
			response["recovered_tail"] = true
		}
		if len(s.interrupted) > 0 {
			response["interrupted_runs"] = s.interrupted
		}
		s.mu.Unlock()
		s.reply(req.ID, response)
	case protocol.MethodSessionToolInput:
		var params protocol.ToolInputParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.toolInputRequests = append(s.toolInputRequests, params)
		refuse, arguments := s.refuseToolInput, s.toolInput
		s.mu.Unlock()
		if refuse {
			s.fail(req.ID, "unavailable", "input unavailable")
		} else {
			s.reply(req.ID, protocol.ToolInputResult{Arguments: arguments})
		}
	case protocol.MethodSessionHistory:
		if s.refuseHistory {
			s.fail(req.ID, "no_history", "the session's history is not readable")
			return
		}
		var params protocol.HistoryParams
		json.Unmarshal(req.Params, &params)
		if params.IncludeThinking && s.historyRejectsThinking {
			s.write(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": protocol.Errorf(protocol.CodeInvalidParams, protocol.DataUnknownField, `json: unknown field "include_thinking"`),
			})
			return
		}
		s.mu.Lock()
		known := append([]protocol.HistoryItem(nil), s.history...)
		pageSize := s.historyPageSize
		s.mu.Unlock()
		limit := params.Limit
		if pageSize > 0 {
			limit = pageSize
		}
		if limit <= 0 {
			limit = 100
		}
		var page []protocol.HistoryItem
		for _, item := range known {
			if params.BeforeSeq > 0 && item.Seq >= params.BeforeSeq {
				continue
			}
			if !params.IncludeThinking {
				item.Thinking = ""
			}
			page = append(page, item)
		}
		hasMore := len(page) > limit
		if hasMore {
			page = page[len(page)-limit:]
		}
		s.reply(req.ID, map[string]any{"items": page, "has_more": hasMore})
	case protocol.MethodSessionGet:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reply(req.ID, map[string]any{
			"state":     "idle",
			"jobs":      []any{},
			"prompt":    map[string]any{},
			"reasoning": s.level,
			"broken":    false,
		})
	case protocol.MethodModelsList:
		var params protocol.ModelsParams
		_ = json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		if params.Refresh {
			s.refreshes++
		}
		s.modelsAsks++
		refuse := s.refuseRefresh && params.Refresh
		listed := s.catalog()
		s.mu.Unlock()
		// The wait ends on the request's arrival instead of a poll.
		s.signal()
		if refuse {
			s.fail(req.ID, "no_models", "the model list is not readable")
			return
		}
		models := make([]map[string]any, 0, len(listed))
		for _, model := range listed {
			models = append(models, map[string]any{
				"name":             model.name,
				"model_id":         model.modelID,
				"context_limit":    model.window,
				"input_limit":      model.input,
				"reasoning_levels": model.levels,
				"reasoning_mode":   model.mode,
				"ops":              model.ops,
			})
		}
		s.reply(req.ID, map[string]any{"models": models})
	case protocol.MethodSessionConfigure:
		var params protocol.ConfigureParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		defer s.mu.Unlock()
		if params.Models != nil && params.Models.Chat != "" {
			if _, ok := s.modelLevels(params.Models.Chat); !ok {
				s.fail(req.ID, "unknown_model", "poo: the session's model is unknown")
				return
			}
			s.chat = params.Models.Chat
			s.switches = append(s.switches, params.Models.Chat)
			// The server the repl talks to takes the level back to off,
			// which every model takes: asked for in the words the model's
			// control has, or carried as a level the wire says nothing
			// about.
			if !s.acceptsLocked(s.level) {
				s.level = "off"
			}
		}
		if params.Reasoning != "" {
			// The session lowercases the level, and the result says what it
			// runs at, so a client that typed High reads high back.
			level := strings.ToLower(strings.TrimSpace(params.Reasoning))
			if !s.acceptsLocked(level) {
				levels, _ := s.modelLevels(s.chat)
				s.fail(req.ID, "invalid_params", "the model \""+s.chat+"\" takes the levels "+strings.Join(levels, ", "))
				return
			}
			s.level = level
			s.levels = append(s.levels, level)
		}
		decider := s.decider
		if s.liveDecider != "" {
			decider = s.liveDecider
		}
		if params.Models != nil && params.Models.Decider != "" {
			servesDecision := false
			for _, model := range s.catalog() {
				if model.name != params.Models.Decider {
					continue
				}
				// A model the test gave no ops serves chat alone, the
				// catalog's own default.
				for _, op := range model.ops {
					if op == "systemone" || op == "decisions" {
						servesDecision = true
					}
				}
				break
			}
			if !servesDecision {
				s.fail(req.ID, "invalid_params", "the model \""+params.Models.Decider+"\" does not serve a decision operation")
				return
			}
			s.decider = params.Models.Decider
			s.deciderSwitches = append(s.deciderSwitches, params.Models.Decider)
			decider = s.decider
		}
		chat := s.chat
		if s.replyAs != "" {
			chat = s.replyAs
		}
		// The state's model row follows the configure, the way the
		// server's does: the repl renders from the pulls, so a state
		// the configure left behind would show the old model and level.
		s.publishLocked(func(state *protocol.LiveState) {
			state.Model.Chat = chat
			state.Model.Reasoning = s.level
			// A name the catalog describes takes its own limits; one it
			// does not keeps the last model's, the way a client that
			// cannot describe the answer invents nothing.
			if window := s.windowOf(chat); window > 0 {
				state.Model.ContextLimit = window
				state.Model.InputLimit = s.inputOf(chat)
				state.Context.Limit = core.PromptLimitOf(window, state.Model.InputLimit)
			}
		})
		s.reply(req.ID, map[string]any{
			"models":    map[string]any{"chat": chat, "decider": decider},
			"reasoning": s.level,
		})
	case protocol.MethodSessionLiveState:
		s.mu.Lock()
		if s.noNewState {
			s.mu.Unlock()
			s.fail(req.ID, "", client.ErrNoNewState.Error())
			return
		}
		state := s.state
		state.Rev = s.rev
		opening := s.openingNum()
		gate := s.settleGate
		s.settleGate = nil
		s.mu.Unlock()
		s.reply(req.ID, map[string]any{"opening": opening, "state": state})
		// The gate closes after the reply is on the wire: the settle
		// it releases must not pass the fill's reply.
		if gate != nil {
			close(gate)
		}
	case protocol.MethodRunPrompt:
		var params protocol.PromptParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.prompts = append(s.prompts, params.Text)
		s.cancelBase = len(s.cancels)
		s.mu.Unlock()
		s.signal()
		if s.refusePrompt {
			s.fail(req.ID, "busy", "the session is busy")
			return
		}
		// The run the server plays is the test's own when it named one,
		// and the shared script otherwise. It reads script before the
		// goroutine starts, which the test's write precedes.
		script := s.script
		if script == nil {
			script = (*fakeServer).run
		}
		if s.dropOnPrompt {
			s.hangUp()
			return
		}
		s.reply(req.ID, map[string]any{"run_id": "r1"})
		go script(s)
	case protocol.MethodRunMessage:
		var params protocol.MessageParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.messages = append(s.messages, params.Text)
		refuse := s.refuseMessage
		s.mu.Unlock()
		s.signal()
		if refuse {
			s.fail(req.ID, "not_running", "the session is not running")
			return
		}
		s.reply(req.ID, map[string]any{"input_id": "i1"})
	case protocol.MethodRunCancel:
		var params protocol.CancelParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.cancels = append(s.cancels, params.RunID)
		s.mu.Unlock()
		s.signal()
		s.reply(req.ID, map[string]any{})
	case protocol.MethodSessionCompact:
		var params protocol.CompactParams
		json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.compacts = append(s.compacts, params)
		result := s.compactResult
		compactErr := s.compactErr
		s.mu.Unlock()
		s.signal()
		if compactErr != "" {
			s.fail(req.ID, protocol.DataCompactionUnavailable, compactErr)
			return
		}
		s.reply(req.ID, result)
	case protocol.MethodSessionDetach:
		s.mu.Lock()
		s.exits = append(s.exits, "detach")
		s.mu.Unlock()
		if s.failClose {
			s.fail(req.ID, "detach_failed", "detach refused")
			return
		}
		s.reply(req.ID, map[string]any{})
	case protocol.MethodSessionClose:
		var closeParams protocol.CloseParams
		if err := json.Unmarshal(req.Params, &closeParams); err != nil {
			s.t.Error(err)
		}
		action := "close"
		if closeParams.IfIdle {
			action = "conditional"
		}
		s.mu.Lock()
		s.exits = append(s.exits, action)
		s.mu.Unlock()
		if s.gone {
			s.write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "session not found", "data": map[string]any{"code": protocol.DataSessionNotFound}}})
			return
		}
		if s.failClose {
			s.fail(req.ID, "close_failed", "close refused")
			return
		}
		if closeParams.IfIdle && s.busy {
			s.write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "busy", "data": map[string]any{"code": protocol.DataSessionBusy, "attachments": 2, "running": true, "active_jobs": 3, "active_feeds": 4}}})
			return
		}
		if s.beforeClose != nil {
			s.beforeClose()
		}
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.reply(req.ID, map[string]any{})
	default:
		s.fail(req.ID, "no_method", "there is no method "+req.Method)
	}
}

// fakeModel is one entry of the catalog the fake server lists.
type fakeModel struct {
	// name is the name the client switches by.
	name string
	// modelID is the name the provider answers to.
	modelID string
	// window is the model's context limit in tokens.
	window int
	// input is the largest prompt the model's endpoint takes, in tokens.
	// Zero says the endpoint takes the whole window.
	input int
	// levels are the reasoning levels the model takes, lowest first.
	levels []string
	// mode is how the model's reasoning is controlled, empty when the
	// model takes named levels.
	mode string
	// ops are the operations the model serves, empty for the chat
	// operation alone.
	ops []string
}

// fakeModels is the catalog the shared cases read: gemma4 takes three
// levels, and qwen takes two it does not share, so a switch is where the
// two disagree.
var fakeModels = []fakeModel{
	{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
	{name: "qwen", modelID: "qwen", window: 131072, levels: []string{"off", "medium"}},
	{name: "mystery", modelID: "mystery", window: 8192, levels: []string{"low", "high"}},
}

// catalog returns the models the server lists.
func (s *fakeServer) catalog() []fakeModel {
	if s.models != nil {
		return s.models
	}
	return fakeModels
}

// modelLevels returns the levels the named model takes.
//
// The caller holds the server's lock, or is the only goroutine reading the
// catalog, which a test is before pipeUp.
func (s *fakeServer) modelLevels(name string) ([]string, bool) {
	for _, model := range s.catalog() {
		if model.name == name {
			return model.levels, true
		}
	}
	return nil, false
}

// acceptsLocked reports whether the session's model takes a level.
//
// Off and the default are beside the declared list, as CheckReasoning
// takes them: every model accepts both, whatever its list holds.
//
// The caller holds the server's lock.
func (s *fakeServer) acceptsLocked(level string) bool {
	if level == "" || level == "off" || level == "default" {
		return true
	}
	levels, _ := s.modelLevels(s.chat)
	for _, accepted := range levels {
		if accepted == level {
			return true
		}
	}
	return false
}

// run plays the scripted run: a reply that streams, a tool call whose
// permission the client must answer, and the settle.
func (s *fakeServer) run() {
	s.event("turn.started", map[string]any{"run_id": "r1", "turn": 1})
	s.event("message.delta", map[string]any{
		"run_id": "r1", "message_id": "m1", "kind": "text", "text": "Hello, ",
	})
	s.event("message.delta", map[string]any{
		"run_id": "r1", "message_id": "m1", "kind": "thinking", "text": "hmm",
	})
	s.event("message.delta", map[string]any{
		"run_id": "r1", "message_id": "m1", "kind": "text", "text": "world.",
	})
	// The first request's accounting, the way the wire reports it: a
	// usage event per request, and the settle carries the run's sum.
	s.event("usage", map[string]any{
		"run_id": "r1", "turn": 1, "request": 1,
		"input_tokens": 8000, "output_tokens": 500,
	})
	s.event("turn.ended", map[string]any{"run_id": "r1", "turn": 1})
	s.event("turn.started", map[string]any{"run_id": "r1", "turn": 2})
	if s.staleSettle {
		s.event("run.settled", map[string]any{"run_id": "r0", "reason": "cancelled", "turns": 1})
		if s.staleSettled != nil {
			close(s.staleSettled)
		}
	}
	if s.holdRun {
		if s.beforeHold != nil {
			s.beforeHold()
		}
		// The run waits for a cancel of its own: a cancel from a run
		// before it is not an answer.
		s.mu.Lock()
		wantCancels := s.cancelBase + 1
		s.mu.Unlock()
		s.waitCancel(wantCancels)
		s.event("run.settled", map[string]any{"run_id": "r1", "reason": "cancelled", "turns": 1})
		return
	}
	s.event("tool.call", map[string]any{
		"run_id": "r1", "handle": "h1", "tool": "bash", "summary": "ls -la",
	})
	// The ask goes out as a request, and the run waits for it.
	if s.askWhen != nil {
		select {
		case <-s.askWhen:
		case <-time.After(10 * time.Second):
			return
		}
	}
	summary := s.askSummary
	if summary == "" {
		summary = "ls -la"
	}
	askID := s.request(protocol.MethodPermissionAsk, protocol.AskParams{
		SessionID: "s1",
		RunID:     "r1",
		AskID:     "a1",
		Tool:      "bash",
		Summary:   summary,
		Class:     "side_effecting",
		Reason:    "policy",
	})
	s.waitDecision(askID)
	s.event("tool.result", map[string]any{
		"run_id": "r1", "handle": "h1", "tool": "bash", "outcome": "ok",
		"text": "file one\nfile two\n",
	})
	s.event("turn.ended", map[string]any{"run_id": "r1", "turn": 2})
	// The second request's accounting, and the settle's run total: the
	// sum of both requests. A statusline that read the sum for the
	// snapshot would end the run at 20.3k when the last request's
	// window held 12.3k.
	//
	// The gate arms before the usage: the usage's publish wakes the
	// client's live-state pull, the pull's reply closes the gate, and
	// only then does the settle go out — so the settle's repaint draws
	// the pulled fill, never a stale one.
	gate := s.armSettleGate()
	s.event("usage", map[string]any{
		"run_id": "r1", "turn": 2, "request": 2,
		"input_tokens": 12300, "output_tokens": 600,
	})
	if gate != nil {
		select {
		case <-gate:
		case <-time.After(10 * time.Second):
			s.t.Error("the settle waited 10s with no live-state pull")
		}
	}
	s.event("run.settled", map[string]any{
		"run_id": "r1", "reason": "end_turn", "turns": 2,
		"detail": map[string]any{
			"usage": map[string]any{"input_tokens": 20300, "output_tokens": 1100},
		},
	})
}

// quietRun plays a run with no permission ask: a reply that streams, a
// tool call and its result, the two requests' accounting, and a settle
// the test can hold back. The hold keeps the run working, so a line
// the test types lands while the run is still active. The tool's
// result is what a non-streaming test waits for: it renders at once,
// where the reply waits for the flush the settle brings.
func quietRun(hold chan struct{}) func(*fakeServer) {
	return func(s *fakeServer) {
		s.event("turn.started", map[string]any{"run_id": "r1", "turn": 1})
		s.event("message.delta", map[string]any{
			"run_id": "r1", "message_id": "m1", "kind": "text", "text": "Hello, world.",
		})
		s.event("tool.call", map[string]any{
			"run_id": "r1", "handle": "h1", "tool": "grep", "summary": "needle",
		})
		s.event("tool.result", map[string]any{
			"run_id": "r1", "handle": "h1", "tool": "grep", "outcome": "ok",
			"text": "a find\n",
		})
		s.event("usage", map[string]any{
			"run_id": "r1", "turn": 1, "request": 1,
			"input_tokens": 8000, "output_tokens": 500,
		})
		s.event("turn.ended", map[string]any{"run_id": "r1", "turn": 1})
		s.event("turn.started", map[string]any{"run_id": "r1", "turn": 2})
		if hold != nil {
			select {
			case <-hold:
			case <-time.After(10 * time.Second):
				return
			}
		}
		// The session drains a steer it accepted at the turn boundary, as
		// the real one does before its next request.
		s.mu.Lock()
		accepted := len(s.messages) > 0 && !s.refuseMessage
		s.mu.Unlock()
		if accepted {
			s.event("input.delivered", map[string]any{"run_id": "r1", "input_id": "i1", "mode": "steer"})
		}
		s.event("usage", map[string]any{
			"run_id": "r1", "turn": 2, "request": 2,
			"input_tokens": 12300, "output_tokens": 600,
		})
		gate := s.armSettleGate()
		if gate != nil {
			select {
			case <-gate:
			case <-time.After(10 * time.Second):
				s.t.Error("the settle waited 10s with no live-state pull")
			}
		}
		s.event("run.settled", map[string]any{
			"run_id": "r1", "reason": "end_turn", "turns": 2,
			"detail": map[string]any{
				"usage": map[string]any{"input_tokens": 20300, "output_tokens": 1100},
			},
		})
	}
}

// notifyModelsChanged replaces the catalog and tells the client, the way the
// server does when a probe it ran itself finds a different one.
func (s *fakeServer) notifyModelsChanged(models []fakeModel) {
	s.mu.Lock()
	s.models = models
	s.mu.Unlock()
	s.notify(protocol.MethodModelsChanged, protocol.ModelsChangedParams{})
}

// notify writes one server notification.
func (s *fakeServer) notify(method string, params any) {
	s.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// changed hands out the server's signal.
func (s *fakeServer) changed() chan struct{} { return s.sig.changed() }

// signal closes the server's signal.
func (s *fakeServer) signal() { s.sig.signal() }

// cancelCount is how many cancels the client has sent.
func (s *fakeServer) cancelCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cancels)
}

// waitCancel waits for want cancels. A run nobody cancels ends the wait
// quietly: the test that wanted it fails on its own assertions, and a
// late t.Error would land after the test. The wait blocks on the
// server's own signal, so the wait ends on the cancel's arrival
// instead of a poll.
func (s *fakeServer) waitCancel(want int) {
	deadline := time.After(10 * time.Second)
	for {
		changed := s.changed()
		if s.cancelCount() >= want {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			return
		}
	}
}

// hangUp drops the client's end of the wire, the way a server that died
// would.
func (s *fakeServer) hangUp() {
	if closer, ok := s.w.(io.Closer); ok {
		closer.Close()
	}
}

// waitDecision blocks until the client answers the ask, or gives up
// after a wait no test could need: a goroutine that spins forever is a
// leaked one, and the test that wanted the decision fails on its own
// assertions anyway. The wait blocks on the server's own signal, so
// the wait ends on the decision's arrival instead of a poll.
func (s *fakeServer) waitDecision(askID json.RawMessage) {
	deadline := time.After(10 * time.Second)
	for {
		changed := s.changed()
		s.mu.Lock()
		n := len(s.decisions)
		var echoed string
		if n > 0 {
			echoed = s.answerIDs[n-1]
		}
		s.mu.Unlock()
		if n > 0 {
			// The real server routes an answer only by the request ID it
			// sent, so an answer echoing anything else would never land.
			if echoed != string(askID) {
				s.t.Errorf("the answer echoed id %s, want the request's id %s", echoed, askID)
			}
			return
		}
		select {
		case <-changed:
		case <-deadline:
			s.t.Error("the ask waited 10s with no decision")
			return
		}
	}
}

func (s *fakeServer) armSettleGate() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holdSettle {
		gate := make(chan struct{})
		s.settleGate = gate
		return gate
	}
	return nil
}

// reply writes one response.
func (s *fakeServer) reply(id json.RawMessage, result any) {
	payload, _ := json.Marshal(result)
	s.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  json.RawMessage(payload),
	})
}

// fail writes one refusal.
func (s *fakeServer) fail(id json.RawMessage, code, message string) {
	s.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32000, "message": message, "data": map[string]any{"code": code}},
	})
}

// request writes one request to the client and returns its id.
func (s *fakeServer) request(method string, params any) json.RawMessage {
	payload, _ := json.Marshal(params)
	s.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      "srv-1",
		"method":  method,
		"params":  json.RawMessage(payload),
	})
	return json.RawMessage(`"srv-1"`)
}

// event writes one event notification.
func (s *fakeServer) event(name string, payload map[string]any) {
	payload["type"] = name
	payload["session_id"] = "s1"
	if name == "usage" {
		if input, ok := payload["input_tokens"].(int); ok && payload["run_id"] == "r1" {
			s.mu.Lock()
			tokens := input
			s.publishLocked(func(state *protocol.LiveState) {
				state.Context.InputTokens = &tokens
				state.Context.Limit = core.PromptLimitOf(state.Model.ContextLimit, state.Model.InputLimit)
			})
			s.mu.Unlock()
		}
	}
	s.write(map[string]any{
		"jsonrpc": "2.0",
		"method":  protocol.MethodEvent,
		"params":  payload,
	})
}

// write writes one line to the client.
func (s *fakeServer) write(msg any) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.w.Write(append(payload, '\n'))
}

// recordDecision records an answer the client sent. The line reader
// hands the answer here, because an answer is a response: it has an
// id and no method.
func (s *fakeServer) answer(line []byte) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Decision string `json:"decision"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		return
	}
	s.mu.Lock()
	s.decisions = append(s.decisions, msg.Result.Decision)
	s.answerIDs = append(s.answerIDs, string(msg.ID))
	s.mu.Unlock()
	s.signal()
}

// windowOf returns the catalog's context window for a model name.
func (s *fakeServer) windowOf(name string) int {
	for _, model := range s.catalog() {
		if model.name == name {
			return model.window
		}
	}
	return 0
}

// inputOf returns the catalog's input cap for a model name.
func (s *fakeServer) inputOf(name string) int {
	for _, model := range s.catalog() {
		if model.name == name {
			return model.input
		}
	}
	return 0
}

// openingNum is the registration number the session answers with.
func (s *fakeServer) openingNum() int64 {
	if s.opening == 0 {
		s.opening = 1
	}
	return s.opening
}

// publishLocked mutates the live state under the held lock and tells
// the client its revision moved.
func (s *fakeServer) publishLocked(mutate func(*protocol.LiveState)) {
	s.rev++
	if mutate != nil {
		mutate(&s.state)
	}
	rev, opening := s.rev, s.openingNum()
	s.write(map[string]any{
		"jsonrpc": "2.0",
		"method":  protocol.MethodSessionLiveStateChanged,
		"params": map[string]any{
			"session_id": "s1",
			"opening":    opening,
			"rev":        rev,
		},
	})
}

// methodsSoFar returns the request methods the client has sent, in
// order.
func (s *fakeServer) methodsSoFar() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.methods...)
}

// rolesAnswer reads the roles the session's open answers with: the held
// decider beside the chat model.
func (s *fakeServer) rolesAnswer() map[string]any {
	return map[string]any{"chat": s.chat, "decider": s.decider}
}
