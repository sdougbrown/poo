package tui

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// fakeServer is a poo server for tests: it speaks the protocol over pipes and
// keeps what the client asked it, so a test reads the request back instead of
// watching what was drawn.
type fakeServer struct {
	shared, busy, gone, failClose, noAttachCap bool
	exits                                      []string
	// t is the test the server runs in.
	t *testing.T
	// host says the server links a view host, so it announces the capability
	// and answers view/*.
	host bool
	// refuse names the message an initialize is refused with, for the older
	// servers a client has to refuse.
	refuse string
	// sessionID is the id create and load answer with.
	sessionID string
	// sessionMode is the persistence mode create and load answer with;
	// empty reports logged.
	sessionMode string
	// chat is the model the session talks to.
	chat string
	// decider is the model the session's decider role answers to, empty
	// when the session holds none.
	decider string
	// compaction is the model the session's compaction role answers to.
	compaction string
	// roles are the roles the session's create and load answer with, and
	// what a configure's answer echoes. A test sets it before pipeUp; a
	// nil roles answers with the chat model alone.
	roles *protocol.ModelRoles
	// refuseDecider names a model a configure may not move the decider
	// role to: the server refuses the configure with the decision-op
	// failure, the way one that cannot build the decider would.
	refuseDecider string
	// skills are the skills create answers with.
	skills []protocol.SkillInfo
	// models is the catalog the server lists.
	models          []protocol.ModelInfo
	refreshedModels []protocol.ModelInfo
	// changedAtStartup, when set, is the catalog the server's own startup
	// probe replaced the one it cached with: the handshake answer is
	// followed at once by a models/changed, as the wire sends it.
	changedAtStartup []protocol.ModelInfo
	// focuses are the session/focus requests the client made, in order.
	focuses []protocol.FocusParams
	// focusRoots are the roots the session has written to, as its focus
	// tracker reports them: what a bare /cd lists.
	focusRoots []string
	// compacts records session/compact requests.
	compacts      []protocol.CompactParams
	compactResult protocol.CompactResult
	compactErr    string
	// history is what session/history pages, oldest first.
	history []protocol.HistoryItem
	// historyBeforeSeq is the bound a load reports.
	historyBeforeSeq int64
	// historyFails makes every session/history call refuse, the way a
	// store hiccup does.
	historyFails bool
	// historyRejectsThinking refuses include_thinking like an older server.
	historyRejectsThinking bool
	toolInput              string
	toolInputFails         bool
	toolInputAsks          []protocol.ToolInputParams
	feedInput              string
	feedInputFails         bool
	feedInputAsks          []protocol.FeedInputParams
	// refuseRefresh makes every models/list refresh refuse, the way an
	// unreachable endpoint registry does.
	refuseRefresh bool
	// defaultProfile names the profile the handshake answers with.
	defaultProfile string
	// build names the binary the handshake answers with. When unset, the
	// handshake carries an empty protocol.Build and names no build.
	build protocol.Build
	// snapshot is the view/open answer, when the server has a host.
	snapshot protocol.ViewSnapshot
	// form is what a form.open intent answers with.
	form protocol.FormSnapshot
	// intentAnswer, when set, is what every view/intent answers with,
	// instead of an empty object.
	intentAnswer json.RawMessage
	// submitRefusal, when set, is the form_invalid reason every form
	// submit is refused with.
	submitRefusal string
	// state is the live state the server holds, and rev its revision.
	state protocol.LiveState
	rev   int64
	// opening is the registration number the session answers with.
	opening int64

	mu          sync.Mutex
	handshake   protocol.InitializeParams
	methods     []string
	prompts     []string
	steers      []string
	cancels     []string
	backgrounds []protocol.BackgroundParams
	jobs        []string
	configures  []protocol.ConfigureParams
	// liveAsks counts the session/live_state pulls the client made.
	liveAsks int
	// modelAsks counts every models/list the client made, and
	// modelRefreshes the ones that asked for a reprobe.
	modelAsks      int
	modelRefreshes int
	intents        []recordedIntent
	resizes        []protocol.ViewResizeParams
	historyAsks    []protocol.HistoryParams
	// answers are the client's answers to permission asks, in order.
	answers []recordedAnswer
	// submits are the forms the client submitted.
	submits []protocol.FormSubmitParams
	opened  bool
	closed  bool
	// sig wakes a wait on a record landing.
	sig *signal

	in  *bufio.Reader
	w   io.Writer
	wMu sync.Mutex
}

// recordedIntent is one view/intent the client sent.
type recordedIntent struct {
	// intent is the intent's name.
	intent string
	// args is what the client sent with it.
	args json.RawMessage
}

// recordedAnswer is one answer the client sent to a permission ask.
type recordedAnswer struct {
	// id is the transport ID the answer echoes.
	id string
	// decision is what the client decided.
	decision string
}

// signal is a broadcast a test waits on: each signal closes the channel the
// next wait reads, so a wait never misses the record behind it.
type signal struct {
	mu sync.Mutex
	ch chan struct{}
}

// newSignal returns a signal nothing has fired.
func newSignal() *signal { return &signal{ch: make(chan struct{})} }

// signal closes the channel the current waits read, and opens the next one.
func (s *signal) signal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.ch)
	s.ch = make(chan struct{})
}

// changed hands out the channel a wait reads.
func (s *signal) changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ch
}

// mode returns the persistence mode create and load report.
func (s *fakeServer) mode() string {
	if s.sessionMode != "" {
		return s.sessionMode
	}
	return "logged"
}

// pipeUp starts the server over a pipe pair and returns the ends the client
// holds.
func (s *fakeServer) pipeUp() (io.WriteCloser, io.ReadCloser) {
	if s.sessionID == "" {
		s.sessionID = "s1"
	}
	if s.chat == "" {
		s.chat = "gemma4"
	}
	// The roles the session's open answers with are the ones the session
	// runs with: the held fields seed from them, so a configure's echo
	// reads the same roles the create or load carried.
	if s.roles != nil {
		if s.chat == "" {
			s.chat = s.roles.Chat
		}
		s.decider = s.roles.Decider
		s.compaction = s.roles.Compaction
	}
	if s.opening == 0 {
		s.opening = 1
	}
	if s.sig == nil {
		s.sig = newSignal()
	}
	if s.rev == 0 {
		s.rev = 1
	}
	if s.state.Session.ID == "" {
		s.state.Session.ID = s.sessionID
		s.state.Admission = "open"
	}
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	s.in = bufio.NewReader(serverRead)
	s.w = serverWrite
	go s.serve()
	s.t.Cleanup(func() {
		serverWrite.Close()
		serverRead.Close()
	})
	return clientWrite, clientRead
}

// serve answers the client's lines until the pipe closes.
func (s *fakeServer) serve() {
	for {
		line, err := s.in.ReadString('\n')
		if err != nil {
			return
		}
		s.line(strings.TrimSpace(line))
	}
}

// line answers one message.
func (s *fakeServer) line(line string) {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &request); err != nil {
		return
	}
	// A line with no method is the client answering a request the server
	// sent: a permission ask.
	if request.Method == "" {
		var id string
		var result protocol.AskResult
		_ = json.Unmarshal(request.ID, &id)
		_ = json.Unmarshal(request.Result, &result)
		s.mu.Lock()
		s.answers = append(s.answers, recordedAnswer{id: id, decision: result.Decision})
		s.mu.Unlock()
		s.signal()
		return
	}
	s.mu.Lock()
	s.methods = append(s.methods, request.Method)
	s.mu.Unlock()
	// Every request wakes a wait, so a test that reads a record after an
	// earlier one needs no poll between them.
	defer s.signal()
	switch request.Method {
	case protocol.MethodInitialize:
		if s.refuse != "" {
			s.fail(request.ID, "unknown_field", s.refuse)
			return
		}
		s.mu.Lock()
		_ = json.Unmarshal(request.Params, &s.handshake)
		s.mu.Unlock()
		capabilities := map[string]any{"attach": s.shared && !s.noAttachCap}
		if s.host {
			capabilities["view"] = map[string]any{"version": protocol.ViewVersion}
		}
		s.reply(request.ID, map[string]any{
			"protocol_version": protocol.Version,
			"profiles":         []any{},
			"default_profile":  s.defaultProfile,
			"build":            s.build,
			"models":           map[string]any{},
			"capabilities":     capabilities,
		})
		if s.changedAtStartup != nil {
			// Queued right behind the handshake's answer, the way the
			// server's own startup discovery sends it.
			s.setModels(s.changedAtStartup)
			s.notifyModelsChanged()
		}
	case protocol.MethodSessionCreate:
		s.mu.Lock()
		s.closed = false
		s.mu.Unlock()
		s.reply(request.ID, map[string]any{
			"session_id": s.sessionID,
			"mode":       s.mode(),
			"tools":      []any{},
			"models":     s.rolesAnswer(),
			"skills":     s.skills,
			"opening":    s.opening,
		})
	case protocol.MethodSessionLoad:
		var params protocol.LoadParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.closed = false
		s.sessionID = params.SessionID
		s.mu.Unlock()
		s.reply(request.ID, map[string]any{
			"session_id":         params.SessionID,
			"mode":               s.mode(),
			"tools":              []any{},
			"models":             s.rolesAnswer(),
			"opening":            s.opening,
			"history_before_seq": s.historyBeforeSeq,
		})
	case protocol.MethodSessionHistory:
		var params protocol.HistoryParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.historyAsks = append(s.historyAsks, params)
		if s.historyFails {
			s.mu.Unlock()
			s.fail(request.ID, "store_unavailable", "the store is not answering")
			return
		}
		if params.IncludeThinking && s.historyRejectsThinking {
			s.mu.Unlock()
			s.fail(request.ID, "unknown_field", `json: unknown field "include_thinking"`)
			return
		}
		s.mu.Unlock()
		var page []protocol.HistoryItem
		for _, item := range s.history {
			if params.BeforeSeq > 0 && item.Seq >= params.BeforeSeq {
				continue
			}
			page = append(page, item)
		}
		limit := params.Limit
		if limit <= 0 {
			limit = protocol.DefaultHistoryLimit
		}
		hasMore := len(page) > limit
		if hasMore {
			page = page[len(page)-limit:]
		}
		s.reply(request.ID, map[string]any{"items": page, "has_more": hasMore})
	case protocol.MethodSessionToolInput:
		var params protocol.ToolInputParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.toolInputAsks = append(s.toolInputAsks, params)
		failed, arguments := s.toolInputFails, s.toolInput
		s.mu.Unlock()
		if failed {
			s.fail(request.ID, "input_unavailable", "input unavailable")
			return
		}
		s.reply(request.ID, protocol.ToolInputResult{Arguments: arguments})
	case protocol.MethodSessionFeedInput:
		var params protocol.FeedInputParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.feedInputAsks = append(s.feedInputAsks, params)
		failed, text := s.feedInputFails, s.feedInput
		s.mu.Unlock()
		if failed {
			s.fail(request.ID, "input_unavailable", "input unavailable")
			return
		}
		s.reply(request.ID, protocol.FeedInputResult{Text: text})
	case protocol.MethodModelsList:
		var params protocol.ModelsParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.modelAsks++
		if params.Refresh {
			s.modelRefreshes++
		}
		refuse := params.Refresh && s.refuseRefresh
		if params.Refresh && s.refreshedModels != nil {
			s.models = s.refreshedModels
		}
		models := s.models
		s.mu.Unlock()
		if refuse {
			s.fail(request.ID, "endpoints_unavailable", "the endpoints are not answering")
			return
		}
		s.reply(request.ID, protocol.ModelsResult{Models: models})
	case protocol.MethodSessionLiveState:
		s.mu.Lock()
		s.liveAsks++
		state := s.state
		state.Rev = s.rev
		opening := s.opening
		s.mu.Unlock()
		s.reply(request.ID, map[string]any{"opening": opening, "state": state})
	case protocol.MethodViewOpen:
		var params protocol.ViewOpenParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.opened = true
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, s.snapshot)
	case protocol.MethodViewResize:
		var params protocol.ViewResizeParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.resizes = append(s.resizes, params)
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, map[string]any{"rev": 1})
	case protocol.MethodViewIntent:
		var params protocol.ViewIntentParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.intents = append(s.intents, recordedIntent{intent: params.Intent, args: params.Args})
		s.mu.Unlock()
		s.signal()
		if len(s.intentAnswer) > 0 {
			s.reply(request.ID, s.intentAnswer)
			return
		}
		switch params.Intent {
		case "form.open":
			s.reply(request.ID, s.form)
			return
		case "run.steer":
			s.reply(request.ID, protocol.MessageResult{InputID: "i1"})
			return
		}
		s.reply(request.ID, map[string]any{})
	case protocol.MethodViewFormSubmit:
		var params protocol.FormSubmitParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.submits = append(s.submits, params)
		s.mu.Unlock()
		if s.submitRefusal != "" {
			s.fail(request.ID, protocol.DataFormInvalid, s.submitRefusal)
			return
		}
		s.reply(request.ID, map[string]any{})
	case protocol.MethodRunPrompt:
		var params protocol.PromptParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.prompts = append(s.prompts, params.Text)
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, map[string]any{"run_id": "r1"})
	case protocol.MethodRunMessage:
		var params protocol.MessageParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.steers = append(s.steers, params.Text)
		id := fmt.Sprintf("i%d", len(s.steers))
		s.mu.Unlock()
		s.reply(request.ID, protocol.MessageResult{InputID: id})
	case protocol.MethodRunCancel:
		var params protocol.CancelParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.cancels = append(s.cancels, params.RunID)
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, map[string]any{})
	case protocol.MethodRunBackground:
		var params protocol.BackgroundParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.backgrounds = append(s.backgrounds, params)
		s.mu.Unlock()
		s.reply(request.ID, protocol.BackgroundResult{})
	case protocol.MethodJobCancel:
		var params protocol.JobCancelParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.jobs = append(s.jobs, params.JobID)
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, map[string]any{})
	case protocol.MethodSessionConfigure:
		var params protocol.ConfigureParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.configures = append(s.configures, params)
		moved := params.Reasoning != "" && params.Reasoning != s.state.Model.Reasoning
		moved = moved || (params.Models != nil && params.Models.Chat != "" && params.Models.Chat != s.chat)
		moved = moved || (params.Models != nil && params.Models.Decider != "" && params.Models.Decider != s.decider)
		moved = moved || (params.Models != nil && params.Models.Compaction != "" && params.Models.Compaction != s.compaction)
		if params.Models != nil && params.Models.Decider != "" {
			servesDecision := false
			for _, model := range s.models {
				if model.Name != params.Models.Decider {
					continue
				}
				for _, op := range model.Ops {
					if op == "systemone" || op == "decisions" {
						servesDecision = true
					}
				}
				break
			}
			if !servesDecision || params.Models.Decider == s.refuseDecider {
				s.mu.Unlock()
				s.fail(request.ID, "invalid_params", "the model \""+params.Models.Decider+"\" does not serve a decision operation")
				return
			}
		}
		s.mu.Unlock()
		// The server publishes a level that moved before it answers, as
		// session/configure does, so a pull after the answer reads it; a
		// configure that changes nothing publishes nothing.
		if moved {
			s.publish(func(state *protocol.LiveState) {
				if params.Models != nil && params.Models.Chat != "" {
					s.chat, state.Model.Chat = params.Models.Chat, params.Models.Chat
				}
				if params.Models != nil && params.Models.Decider != "" {
					s.decider = params.Models.Decider
				}
				if params.Models != nil && params.Models.Compaction != "" {
					s.compaction = params.Models.Compaction
				}
				if params.Reasoning != "" {
					state.Model.Reasoning = params.Reasoning
				}
			})
		}
		s.mu.Lock()
		chat, decider, compaction := s.chat, s.decider, s.compaction
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, map[string]any{
			"models":    map[string]any{"chat": chat, "decider": decider, "compaction": compaction},
			"reasoning": params.Reasoning,
		})
	case protocol.MethodSessionFocus:
		var params protocol.FocusParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.focuses = append(s.focuses, params)
		s.mu.Unlock()
		// A focus that moved is published before the answer, as the session
		// does, so a pull after the answer reads it.
		if params.Dir != "" {
			s.publish(func(state *protocol.LiveState) {
				state.Focus = &protocol.LiveFocus{Root: params.Dir, Linked: true}
			})
		}
		if params.Clear {
			s.publish(func(state *protocol.LiveState) { state.Focus = nil })
		}
		s.signal()
		// The answer is the shape the session sends: the roots the session
		// has written to, and the focus it publishes now. A bare command
		// reads both, so the fake answers from its own state rather than
		// from the request. A session with no work of its own answers no
		// roots and no focus, which is the case the notice exists for.
		s.mu.Lock()
		result := protocol.FocusResult{Roots: append([]string(nil), s.focusRoots...)}
		result.Focus = s.state.Focus
		s.mu.Unlock()
		if params.Dir != "" {
			result.Focus = &protocol.LiveFocus{Root: params.Dir, Linked: true}
			result.Roots = []string{params.Dir}
		}
		s.reply(request.ID, result)
	case protocol.MethodSessionCompact:
		var params protocol.CompactParams
		_ = json.Unmarshal(request.Params, &params)
		s.mu.Lock()
		s.compacts = append(s.compacts, params)
		result := s.compactResult
		compactErr := s.compactErr
		s.mu.Unlock()
		s.signal()
		if compactErr != "" {
			s.fail(request.ID, protocol.DataCompactionUnavailable, compactErr)
			return
		}
		s.reply(request.ID, result)
	case protocol.MethodSessionDetach:
		s.mu.Lock()
		s.exits = append(s.exits, "detach")
		s.mu.Unlock()
		if s.gone {
			s.write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32000, "message": "session not found", "data": map[string]any{"code": protocol.DataSessionNotFound}}})
			return
		}
		if s.failClose {
			s.fail(request.ID, "detach_failed", "detach refused")
			return
		}
		s.reply(request.ID, map[string]any{})
	case protocol.MethodSessionClose:
		var closeParams protocol.CloseParams
		if err := json.Unmarshal(request.Params, &closeParams); err != nil {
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
			s.write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32000, "message": "session not found", "data": map[string]any{"code": protocol.DataSessionNotFound}}})
			return
		}
		if s.failClose {
			s.fail(request.ID, "close_failed", "close refused")
			return
		}
		if closeParams.IfIdle && s.busy {
			s.write(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32000, "message": "busy", "data": map[string]any{"code": protocol.DataSessionBusy, "attachments": 2, "running": true, "active_jobs": 3, "active_feeds": 4}}})
			return
		}
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.signal()
		s.reply(request.ID, map[string]any{})
	default:
		s.fail(request.ID, "method_not_found", "there is no method "+request.Method)
	}
}

// publish sets the live state and tells the client its revision moved.
func (s *fakeServer) publish(mutate func(*protocol.LiveState)) {
	s.mu.Lock()
	s.rev++
	if mutate != nil {
		mutate(&s.state)
	}
	rev, opening := s.rev, s.opening
	s.mu.Unlock()
	s.notify(protocol.MethodSessionLiveStateChanged, map[string]any{
		"session_id": s.sessionID,
		"opening":    opening,
		"rev":        rev,
	})
}

// pushEvent sends one session event.
func (s *fakeServer) pushEvent(event protocol.Event) {
	s.notify(protocol.MethodEvent, event)
}

// ask sends one permission ask with an independent transport ID.
func (s *fakeServer) ask(id string, params protocol.AskParams) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": protocol.MethodPermissionAsk, "params": params})
}

// pushView sends one view update.
func (s *fakeServer) pushView(update protocol.ViewUpdate) {
	s.notify(protocol.MethodViewUpdate, update)
}

// setModels replaces the catalog the server lists.
func (s *fakeServer) setModels(models []protocol.ModelInfo) {
	s.mu.Lock()
	s.models = models
	s.mu.Unlock()
}

// notifyModelsChanged sends the catalog change notification, the way the
// server does when a probe it ran itself finds a different catalog.
func (s *fakeServer) notifyModelsChanged() {
	s.notify(protocol.MethodModelsChanged, protocol.ModelsChangedParams{})
}

// notify sends one server notification.
func (s *fakeServer) notify(method string, params any) {
	s.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// reply answers one request.
func (s *fakeServer) reply(id json.RawMessage, result any) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// fail refuses one request.
func (s *fakeServer) fail(id json.RawMessage, code, message string) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
		"code":    -32602,
		"message": message,
		"data":    map[string]any{"code": code, "detail": message},
	}})
}

// write sends one line to the client.
func (s *fakeServer) write(message map[string]any) {
	line, err := json.Marshal(message)
	if err != nil {
		return
	}
	s.wMu.Lock()
	defer s.wMu.Unlock()
	_, _ = s.w.Write(append(line, '\n'))
}

// signal wakes the test's wait.
func (s *fakeServer) signal() { s.sig.signal() }

// waitFor waits until cond holds, reading the server's signals between checks.
func (s *fakeServer) waitFor(what string, cond func() bool) {
	s.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		// The channel is taken before the condition is read: a signal that
		// lands between the two closes a channel this wait already holds, so
		// the wakeup is never lost.
		changed := s.sig.changed()
		if cond() {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			s.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// intentsSent returns the intents the client sent.
func (s *fakeServer) intentsSent() []recordedIntent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedIntent(nil), s.intents...)
}

// promptsSent returns the prompts the client sent.
func (s *fakeServer) promptsSent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prompts...)
}

// liveAsksSent returns the live-state pulls the client made.
func (s *fakeServer) liveAsksSent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveAsks
}

// configuresSent returns the reasoning levels and models the client
// configured, in order.
func (s *fakeServer) configuresSent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sent []string
	for _, params := range s.configures {
		sent = append(sent, params.Reasoning)
		if params.Models != nil {
			sent = append(sent, params.Models.Chat)
		}
	}
	return sent
}

// steersSent returns the steers the client sent.
func (s *fakeServer) steersSent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.steers...)
}

// handshakeSent returns the handshake the client's initialize carried.
func (s *fakeServer) handshakeSent() protocol.InitializeParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handshake
}

// historyPagesSent returns the history requests the client sent.
func (s *fakeServer) historyPagesSent() []protocol.HistoryParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.HistoryParams(nil), s.historyAsks...)
}

// answersSent returns the client's answers to permission asks.
func (s *fakeServer) answersSent() []recordedAnswer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedAnswer(nil), s.answers...)
}

// submitsSent returns the forms the client submitted.
func (s *fakeServer) submitsSent() []protocol.FormSubmitParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.FormSubmitParams(nil), s.submits...)
}

// methodsSent returns the methods the client called, in order.
func (s *fakeServer) methodsSent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.methods...)
}

// jobsSent returns the job ids the client cancelled.
func (s *fakeServer) jobsSent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.jobs...)
}

// rolesAnswer reads the roles the session's open answers with: the test's
// own when it set one, the chat model alone otherwise.
func (s *fakeServer) rolesAnswer() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := map[string]any{"chat": s.chat}
	// The held fields are the session's own truth — the roles the test
	// set are the open's, and a configure's move writes the held field —
	// so the answer reads them, falling back to the open's roles when a
	// field was never held.
	if s.roles != nil {
		if s.decider == "" && s.roles.Decider != "" {
			answer["decider"] = s.roles.Decider
		} else if s.decider != "" {
			answer["decider"] = s.decider
		}
		if s.compaction == "" && s.roles.Compaction != "" {
			answer["compaction"] = s.roles.Compaction
		} else if s.compaction != "" {
			answer["compaction"] = s.compaction
		}
	} else {
		if s.decider != "" {
			answer["decider"] = s.decider
		}
		if s.compaction != "" {
			answer["compaction"] = s.compaction
		}
	}
	return answer
}

// focusRequests returns the session/focus requests the client made.
func (s *fakeServer) focusRequests() []protocol.FocusParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.FocusParams(nil), s.focuses...)
}

// compactRequests returns the session/compact requests the client made.
func (s *fakeServer) compactRequests() []protocol.CompactParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.CompactParams(nil), s.compacts...)
}
