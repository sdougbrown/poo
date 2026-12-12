package wire

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// DefaultInspectTimeout is how long an inspect waits when the client
// names no timeout.
const DefaultInspectTimeout = 30 * time.Second

// dispatch runs the method a request names.
//
// Every method decodes its params strictly: a params object that holds
// a field the method does not know is refused with unknown_field, and
// a params object that is null is refused with invalid_params.
func (s *server) dispatch(req protocol.Request) (any, *protocol.Error) {
	switch req.Method {
	case protocol.MethodSessionCreate:
		return s.sessionCreate(req)
	case protocol.MethodSessionLoad:
		return s.sessionLoad(req)
	case protocol.MethodSessionFork:
		return s.sessionFork(req)
	case protocol.MethodSessionResumeRun:
		return s.sessionResumeRun(req.Params)
	case protocol.MethodSessionGet:
		return s.sessionGet(req.Params)
	case protocol.MethodSessionRename:
		return s.sessionRename(req.Params)
	case protocol.MethodSessionList:
		return s.sessionList(req.Params)
	case protocol.MethodSessionConfigure:
		return s.sessionConfigure(req.Params)
	case protocol.MethodSessionFocus:
		return s.sessionFocus(req.Params)
	case protocol.MethodSessionClose:
		return s.sessionClose(req.Params)
	case protocol.MethodSessionAttach:
		return s.sessionAttach(req)
	case protocol.MethodSessionDetach:
		return s.sessionDetach(req.Params)
	case protocol.MethodSessionHistory:
		return s.sessionHistory(req.Params)
	case protocol.MethodSessionToolInput:
		return s.sessionToolInput(req)
	case protocol.MethodSessionLiveState:
		return s.sessionLiveState(req)
	case protocol.MethodModelsList:
		return s.modelsList(req.Params)
	case protocol.MethodRunPrompt:
		return s.agentPrompt(req.Params)
	case protocol.MethodRunMessage:
		return s.agentMessage(req.Params)
	case protocol.MethodRunInspect:
		return s.agentInspect(req.Params)
	case protocol.MethodRunCancel:
		return s.agentCancel(req.Params)
	case protocol.MethodRunBackground:
		return s.agentBackground(req.Params)
	case protocol.MethodJobCancel:
		return s.jobCancel(req.Params)
	case protocol.MethodSettingsGet:
		return s.configGet(req.Params)
	}
	if isViewMethod(req.Method) {
		return s.viewCall(req)
	}
	if s.extensionServes(req.Method) {
		// The extension's methods are dispatched off the reader goroutine,
		// the way the built-in ones are.
		return s.extension.Dispatch(req.Method, req.Params, notifier{srv: s})
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
		"there is no method %q", req.Method)
}

// initialize is the handshake.
//
// The result tells the client what this binary can do, which matters
// because custom binaries differ.
func (s *server) initialize(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.InitializeParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	version, ok := negotiate(params.ProtocolVersions)
	if !ok {
		return nil, protocol.Errorf(protocol.CodeVersionUnsupported, protocol.DataProtocolVersionUnsupported,
			"the client speaks %v and this server speaks %d", params.ProtocolVersions, protocol.Version)
	}
	factoryCapabilities := s.factory.Capabilities()
	s.mu.Lock()
	if !s.initialized {
		// Freeze only the negotiated live_state capability at the first
		// successful handshake so a later initialize cannot change live-state
		// negotiation for already-open sessions, while clientInfo still
		// updates on every successful initialize.
		s.initialized = true
		s.liveState = params.Client.Capabilities.LiveState && factoryCapabilities.LiveState
		// The view surface renders from live state, so a client that
		// declares it without live_state is not refused: it is simply
		// announced no view.
		view := params.Client.Capabilities.View
		s.view = s.host != nil && s.liveState && view != nil && view.Version == protocol.ViewVersion
	}
	s.clientInfo = params.Client
	s.mu.Unlock()
	return s.baseInitializeResult(version), nil
}

// negotiate picks the highest version the client and the server share.
//
// The server speaks one version in v1, and the client may name any
// number of them.
func negotiate(versions []int) (int, bool) {
	best := 0
	for _, version := range versions {
		if version == protocol.Version && version > best {
			best = version
		}
	}
	return best, best > 0
}

// responseQueued is what a method that answers itself returns: the
// response is in the output queue already, and the caller adds no
// second one.
type responseQueued struct{}

// answerNewSession answers a request that built or opened a session.
//
// The response names the session: it is queued before the session is
// attached, so the client never reads an event of a session the
// response has not named. The returned sentinel tells the dispatch the
// response is queued already, and the caller adds no second one.
func (s *server) answerNewSession(req protocol.Request, entry *session, obs *observer) (any, *protocol.Error) {
	// The session is registered before its response is queued: requests
	// are dispatched concurrently, so a client that names the session the
	// moment it reads the response must find it.
	if !s.register(entry) {
		// The hub closed while the factory built the session. Nothing was
		// registered, so the opening is released at once and the client
		// hears that the session is gone.
		_ = entry.hubClose(s.hub.sourceOfClose())
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionNotFound,
			"the hub has closed: the process is ending")
	}
	info := s.sessionInfoOf(entry)
	// The host hears of the session before the client does, so a view/open
	// sent the moment the client reads the answer finds it.
	if s.viewEnabled() {
		s.host.SessionOpened(entry.id, entry.sess, info)
	}
	if rerr := s.respondResult(req, info); rerr != nil {
		// The session stays registered, so closing the server still
		// closes it and releases its store.
		return nil, rerr
	}
	s.bootHubSession(entry)
	obs.attach(entry)
	return responseQueued{}, nil
}

// sessionCreate starts a session.
//
// The response is queued before the session is attached, so the client
// never reads an event of a session the response has not named.
func (s *server) sessionCreate(req protocol.Request) (any, *protocol.Error) {
	var params protocol.CreateParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.WorkingDir == "" {
		return nil, invalidParams("the working directory is required")
	}
	// The modes this process can serve are the ones the handshake
	// announced. A mode outside them is refused.
	modes := s.factory.Capabilities().Persistence
	if params.Mode != "" && !contains(modes, params.Mode) {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataUnsupportedMode,
			"this process does not serve the %q mode", params.Mode)
	}
	// A closed hub serves no more sessions: the process is ending, and a
	// session built now would never be released.
	if s.hub != nil && s.hub.isClosed() {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionNotFound,
			"the hub has closed: the process is ending")
	}
	obs := &observer{srv: s}
	client, slot := s.factoryClient()
	sess, info, err := s.factory.Create(context.Background(), params, FactoryEnv{Observer: obs, Client: client, LiveState: s.liveStateEnabled()})
	if err != nil {
		return nil, failure(err)
	}
	if sess == nil || info == nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
			"the factory built no session")
	}
	entry := s.newEntry(sess, info)
	slot.store(entry)
	out, rerr := s.answerNewSession(req, entry, obs)
	return out, rerr
}

// sessionLoad opens a recorded session.
//
// Like the create, the response is queued before the session is
// attached, so the client never reads an event of a session the
// response has not named.
func (s *server) sessionLoad(req protocol.Request) (any, *protocol.Error) {
	var params protocol.LoadParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" {
		return nil, invalidParams("the session id is required")
	}
	// A load of a session the hub already holds is an attach: the
	// session is built once per opening, its store lease is held by the
	// opening, and a second build could not take it. The load's contract
	// — the recovered tail, the warnings, the history boundary —
	// describes the opening the client is attaching to, so the
	// answer the attach returns carries the fields the load would.
	if s.hub != nil {
		if s.hub.isClosed() {
			return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionNotFound,
				"the hub has closed: the process is ending")
		}
		if entry, ok := s.hub.sessionByID(params.SessionID); ok && !entry.isClosed() {
			return s.loadAttach(req, entry, params)
		}
	}
	obs := &observer{srv: s}
	client, slot := s.factoryClient()
	sess, info, err := s.factory.Load(context.Background(), params, FactoryEnv{Observer: obs, Client: client, LiveState: s.liveStateEnabled()})
	if err != nil {
		return nil, failure(err)
	}
	return s.answerOpened(req, sess, info, obs, "loaded", slot)
}

// sessionFork copies a session up to a cut into a new session.
//
// The fork is served like a loaded session. The response is queued before
// the session is attached, so the client never reads an event of a session
// the response has not named.
func (s *server) sessionFork(req protocol.Request) (any, *protocol.Error) {
	var params protocol.ForkParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" {
		return nil, invalidParams("the session id is required")
	}
	forker, ok := s.factory.(Forker)
	if !ok {
		// The server serves the method only for a factory that can
		// fork, and it checked before dispatching.
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
			"there is no method %q", protocol.MethodSessionFork)
	}
	obs := &observer{srv: s}
	client, slot := s.factoryClient()
	sess, info, err := forker.Fork(context.Background(), params, FactoryEnv{Observer: obs, Client: client, LiveState: s.liveStateEnabled()})
	if err != nil {
		return nil, failure(err)
	}
	return s.answerOpened(req, sess, info, obs, "forked", slot)
}

// answerOpened queues the answer of a session the factory opened.
//
// The load and the fork share it: both open a recorded session and serve it
// the same way. what names the call in the failure of a factory that opened
// nothing.
func (s *server) answerOpened(req protocol.Request, sess *core.Session, info *Info, obs *observer, what string, slot *sessionSlot) (any, *protocol.Error) {
	if sess == nil || info == nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
			"the factory %s no session", what)
	}
	entry := s.newEntry(sess, info)
	slot.store(entry)
	return s.answerNewSession(req, entry, obs)
}

// loadAttach answers a load of a session the hub already holds.
//
// The client reads the load's own result — the session it named, its
// opening and its tools — and the connection is attached from sequence
// zero, the whole opening's replay. A client that wants only what it
// missed calls session/attach with its cursor instead.
func (s *server) loadAttach(req protocol.Request, entry *session, params protocol.LoadParams) (any, *protocol.Error) {
	// The whole opening's replay, registered atomically with the
	// attachment the way an attach is. The cursor is the buffer's floor:
	// a cursor of zero would be a reset once the buffer has evicted its
	// head, and the load has no reset path — the replay starts at the
	// retained tail, and the load's answer still carries the boundary.
	if _, rerr := entry.attachAndReplay(s, entry.buffer.oldest()); rerr != nil {
		return nil, rerr
	}
	info := s.sessionInfoOf(entry)
	if s.viewEnabled() {
		s.host.SessionOpened(entry.id, entry.sess, info)
	}
	if rerr := s.respondResult(req, info); rerr != nil {
		return nil, rerr
	}
	s.bootHubSession(entry)
	return responseQueued{}, nil
}

// newEntry returns the wire's entry for a session the factory built: a
// hub session with a replay buffer and an ask fanout, a private
// opening's plain entry otherwise.
func (s *server) newEntry(sess *core.Session, info *Info) *session {
	if s.hub == nil {
		return newSession(sess, info)
	}
	return newHubSession(sess, info, s.hub, replayBudget{
		Messages: s.bounds.ReplayMessages,
		Bytes:    s.bounds.ReplayBytes,
	}, s.bounds.SettleWait)
}

// sessionInfoOf returns what the client learns about a session.
//
// The opening and the history boundary are part of the live-state contract,
// so a client that did not declare the capability reads the result it read
// before the contract existed.
func (s *server) sessionInfoOf(entry *session) protocol.SessionInfo {
	info := protocol.SessionInfo{
		SessionID: entry.id,
		Name:      entry.info.Name,
		Mode:      entry.info.Mode,
		Tools:     entry.info.Tools,
		Skills:    entry.info.Skills,
		Models:    entry.info.Models,
	}
	if s.liveStateEnabled() {
		info.Opening = entry.opening
		info.HistoryBeforeSeq = entry.info.HistoryBeforeSeq
	}
	if entry.info.SessionDir != "" {
		info.SessionDir = entry.info.SessionDir
	}
	if entry.info.RecoveredTail {
		info.RecoveredTail = true
	}
	if len(entry.info.InterruptedRuns) > 0 {
		info.InterruptedRuns = entry.info.InterruptedRuns
	}
	if len(entry.info.Warnings) > 0 {
		info.Warnings = entry.info.Warnings
	}
	if pending := pendingRunOf(entry.sess); pending != nil {
		info.PendingRun = pending
	}
	info.Lineage = lineageOf(entry.info.Lineage)
	return info
}

// lineageOf returns the wire's lineage for a session's header lineage.
//
// The header's lineage is the core's record field, and the wire's is the
// contract's. The conversion happens here, and the client reads the
// protocol's type.
func lineageOf(lineage *core.SessionLineage) *protocol.SessionLineage {
	if lineage == nil {
		return nil
	}
	return &protocol.SessionLineage{SessionID: lineage.SessionID, Seq: lineage.Seq}
}

// sessionResumeRun resumes the run a durable session holds.
//
// The run goes on in the background, the way a prompt's does: the
// call returns at once, and the client watches it through the events.
// A session with nothing to continue answers with no_pending_run, and
// a session that is already running answers with busy.
func (s *server) sessionResumeRun(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.ResumeRunParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	runID, err := entry.sess.ResumeRun(context.Background())
	if err != nil {
		switch {
		case errors.Is(err, core.ErrNoPendingRun):
			return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataNoPendingRun,
				"the session %q has no run to continue", entry.id)
		case errors.Is(err, core.ErrBusy):
			return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataBusy,
				"the session %q is running", entry.id)
		}
		return nil, failure(err)
	}
	return protocol.ResumeRunResult{RunID: runID}, nil
}

// sessionGet reports a session's state.
func (s *server) sessionGet(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.GetParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	result := protocol.GetResult{
		State:     string(entry.sess.State()),
		Name:      entry.sess.Name(),
		Jobs:      jobsOf(entry.sess),
		Prompt:    promptOf(entry.sess),
		Reasoning: entry.sess.ReasoningLevel(),
		Broken:    entry.sess.Broken(),
	}
	if runID := entry.sess.ActiveRunID(); runID != "" {
		result.RunID = runID
	}
	if pending := pendingRunOf(entry.sess); pending != nil {
		result.PendingRun = pending
	}
	if awaiting := awaitingStatusOf(entry.sess); awaiting != nil {
		result.Awaiting = awaiting
	}
	result.Lineage = lineageOf(entry.info.Lineage)
	return result, nil
}

// sessionRename sets or clears a session's name.
//
// The rename is not gated on the session's run: the name is not part of
// the model's context, so a running session takes one. The name is a
// record, so the write is what decides, and a store that refuses it leaves
// the session's name as it was.
func (s *server) sessionRename(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.RenameParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if err := entry.sess.SetName(context.Background(), params.Name); err != nil {
		return nil, failure(err)
	}
	return map[string]any{}, nil
}

// sessionList pages the sessions a store holds.
//
// The page contract is the wire's: a negative limit is refused, zero takes
// the default, and a limit above the maximum is clamped. The lister is then
// asked for exactly that page, so every SessionLister implementation serves
// the same bounds.
//
// Listing is a factory's to serve: a binary whose factory implements
// SessionLister answers, and one whose factory does not answers
// method_not_found, as a binary without the method would.
func (s *server) sessionList(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.ListParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.Limit < 0 {
		return nil, invalidParams("the limit must not be negative")
	}
	if params.Limit == 0 {
		params.Limit = protocol.DefaultSessionListLimit
	}
	if params.Limit > protocol.MaxSessionListLimit {
		params.Limit = protocol.MaxSessionListLimit
	}
	lister, ok := s.factory.(SessionLister)
	if !ok {
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
			"this binary does not list sessions")
	}
	result, err := lister.ListSessions(context.Background(), params)
	if err != nil {
		return nil, failure(err)
	}
	if result.Sessions == nil {
		result.Sessions = []protocol.SessionRow{}
	}
	return result, nil
}

// sessionConfigure changes a session between its runs.
func (s *server) sessionConfigure(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.ConfigureParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	// The change takes effect at the next run: a session that is
	// running refuses it.
	if entry.sess.Running() {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataBusy,
			"the session %q is running", entry.id)
	}
	configured, err := s.factory.Configure(context.Background(), entry.sess, params)
	if err != nil {
		return nil, failure(err)
	}
	if s.viewEnabled() {
		s.host.Configured(entry.id, configured)
	}
	return configured, nil
}

// sessionFocus sets the repository the session works in, or clears the
// pin.
//
// The session's working directory does not move: the focus is what the
// footer draws, and a session that works in a worktree still resolves its
// relative paths, its permission boundary and its resume from where it
// was opened.
func (s *server) sessionFocus(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.FocusParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	focus := entry.sess.CurrentFocus()
	if params.Clear {
		focus = entry.sess.ClearFocus()
	} else if params.Dir != "" {
		pinned, ok := entry.sess.SetFocus(params.Dir)
		if !ok {
			return nil, invalidParams("no repository at or above %s", params.Dir)
		}
		focus = pinned
	}
	result := protocol.FocusResult{}
	if focus.Root != "" {
		result.Focus = &protocol.LiveFocus{Root: focus.Root, Linked: focus.Linked}
	}
	result.Roots = entry.sess.FocusRoots()
	return result, nil
}

// sessionClose closes a session.
func (s *server) sessionClose(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.CloseParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if err := s.closeSession(entry, sourceCancelClose); err != nil {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataStoreError,
			"the close failed: %v", err)
	}
	return map[string]any{}, nil
}

// sessionAttach attaches the calling connection to a session the hub
// serves, replaying the opening's retained events after the cursor the
// client names.
//
// The replay goes out as event notifications, in sequence order, before
// the response: a client reads the attach's answer after the events it
// replayed, the way a create's answer follows none. The opening is the
// one the session's create or load registered: an attach reuses it, so
// the hints and snapshots a client holds from an earlier attachment stay
// current, and a live_state client keeps its revision tracking.
//
// An ask the session is waiting on follows the replay, as the ask's own
// request: a client that attaches while an ask is pending receives it.
func (s *server) sessionAttach(req protocol.Request) (any, *protocol.Error) {
	var params protocol.AttachParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" {
		return nil, invalidParams("the session id is required")
	}
	entry, ok := s.hub.sessionByID(params.SessionID)
	if !ok {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionNotFound,
			"there is no session %q", params.SessionID)
	}
	if entry.isClosed() {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed,
			"the session %q is closing", params.SessionID)
	}
	// The attachment registers and the replay sends under the session's
	// lock, so the client reads the retained events exactly once: an
	// event the replay holds was announced to a server set that did not
	// include this connection, and an event recorded after the snapshot
	// reaches it live, behind the replay in the queue's order. The
	// replay is the attach's answer: it is queued as event notifications
	// ahead of the response, so the client reads the events in order and
	// then learns the replay is done.
	replayed, rerr := entry.attachAndReplay(s, params.AfterSeq)
	if rerr != nil {
		return nil, rerr
	}
	info := protocol.AttachResult{
		SessionID: entry.id,
		Opening:   entry.opening,
		Replayed:  replayed,
	}
	if s.liveStateEnabled() {
		// The boundary is the opening's own: one past the records the
		// opening recovered, the value a load reports for the same
		// session, so a client that attaches pages history below a
		// boundary it already trusts.
		info.HistoryBeforeSeq = entry.info.HistoryBeforeSeq
	}
	if s.viewEnabled() {
		s.host.SessionOpened(entry.id, entry.sess, s.sessionInfoOf(entry))
	}
	if rerr := s.respondResult(req, info); rerr != nil {
		return nil, rerr
	}
	// A client that attached while an ask was pending receives it here,
	// after the replay and the response, the boot every joining path
	// gives its connection.
	s.bootHubSession(entry)
	return responseQueued{}, nil
}

// bootHubSession starts the opening's live pump and delivers the asks
// the opening still holds — the boot a newly attached connection gets,
// after the response names the session. Every path that joins a hub
// session boots it here, so the ordering of the response, the pump,
// and the pending asks is one helper's to keep.
func (s *server) bootHubSession(entry *session) {
	s.startLivePump(entry)
	if entry.ask != nil {
		entry.ask.deliverPending(s, entry)
	}
}

// sessionDetach ends the calling connection's attachment to a session.
//
// The session keeps running: only the registration this connection holds
// ends, and the client that wants the session gone calls session/close.
// A detach of a session the connection is not attached to is answered
// not_attached, so a client learns its own bookkeeping is wrong.
func (s *server) sessionDetach(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.DetachParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	if params.SessionID == "" {
		return nil, invalidParams("the session id is required")
	}
	s.mu.Lock()
	entry, ok := s.sessions[params.SessionID]
	s.mu.Unlock()
	if !ok || !s.servesAttachment(entry) {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataNotAttached,
			"the connection holds no attachment to the session %q", params.SessionID)
	}
	s.retireLivePump(entry)
	if s.viewEnabled() {
		s.host.SessionClosed(params.SessionID)
		s.out.retireHint(hintKey{entry: entry, kind: hintView, conn: s})
	}
	s.hub.detachSession(s, entry)
	return map[string]any{}, nil
}

// sessionHistory pages a session's history.
//
// The page comes back oldest first, and the paging goes backwards:
// has_more says that older items exist before the first returned one.
func (s *server) sessionHistory(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.HistoryParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if params.Limit < 0 {
		return nil, invalidParams("the limit must not be negative")
	}
	if params.Limit > core.MaxHistoryLimit {
		params.Limit = core.MaxHistoryLimit
	}
	var records []core.Record
	if entry.info != nil && entry.info.Records != nil {
		records = entry.info.Records()
	}
	// The ask id is how a client reconciles a re-ask with the ask it already
	// saw, so it is part of the live-state contract rather than the history
	// every client reads. Size each item as this client receives it so page
	// boundaries for non-negotiated clients match pre-live-state sizing.
	negotiated := s.liveStateEnabled()
	sizer := func(item core.HistoryItem) int {
		if !negotiated {
			item.AskID = ""
		}
		encoded, _ := json.Marshal(item)
		return len(encoded)
	}
	page := core.ProjectHistoryBudgetSized(records, params.BeforeSeq, params.Limit, pageBudget(s.bounds.HistoryPageBytes, s.bounds.QueueBytes), sizer)
	items := make([]protocol.HistoryItem, 0, len(page.Items))
	for _, item := range page.Items {
		entryItem := protocol.HistoryItem{
			Seq:         item.Seq,
			Type:        item.Type,
			RunID:       item.RunID,
			Turn:        item.Turn,
			Role:        string(item.Role),
			Origin:      string(item.Origin),
			Text:        item.Text,
			Handle:      item.Handle,
			Tool:        item.Tool,
			Summary:     item.Summary,
			Parent:      item.Parent,
			ElidedChars: item.ElidedChars,
			Outcome:     string(item.Outcome),
			Decision:    item.Decision,
			Reason:      string(item.Reason),
			At:          item.At,
		}
		for _, attachment := range item.Attachments {
			entryItem.Attachments = append(entryItem.Attachments, protocol.AttachmentMeta{
				Modality:  string(attachment.Modality),
				MediaType: attachment.MediaType,
				Size:      attachment.Size,
				Hash:      attachment.Hash,
			})
		}
		if negotiated {
			entryItem.AskID = item.AskID
		}
		items = append(items, entryItem)
	}
	return protocol.HistoryResult{Items: items, HasMore: page.HasMore}, nil
}

// sessionLiveState returns a session's live state snapshot.
//
// The snapshot is fitted to the response line's byte budget, so a client reads
// a state it can take, or hears that even the smallest form does not fit. The
// answer names the opening it came from, so a client that reloaded the session
// discards an answer that belongs to the registration it replaced.
func (s *server) sessionLiveState(req protocol.Request) (any, *protocol.Error) {
	var params protocol.LiveStateParams
	if err := protocol.DecodeParams(req.Params, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	state, ok := LiveStateOf(entry.sess.LiveState()).Fit(s.liveStateBudget(req.ID, entry.opening))
	if !ok {
		// The refusal does not name the session: an identifier is never cut,
		// and an error that echoed it would not fit the line either.
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataLiveStateTooLarge,
			"the live state does not fit one response line")
	}
	return protocol.LiveStateResult{Opening: entry.opening, State: state}, nil
}

// modelsList returns the effective model catalog.
func (s *server) modelsList(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.ModelsParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	models, err := s.factory.Models(context.Background(), params.Refresh)
	if err != nil {
		return nil, failure(err)
	}
	if models == nil {
		models = []protocol.ModelInfo{}
	}
	result := protocol.ModelsResult{Models: models}
	if params.Refresh && s.viewEnabled() {
		s.host.CatalogRefreshed(result)
	}
	return result, nil
}

// configGet returns the effective settings.
func (s *server) configGet(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.SettingsParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	settings, err := s.factory.Settings(context.Background())
	if err != nil {
		return nil, failure(err)
	}
	if settings == nil {
		settings = map[string]any{}
	}
	return settings, nil
}

// agentPrompt starts a run.
//
// The call returns at once: the run goes on in the background, and the
// client watches it through the events and run/inspect.
func (s *server) agentPrompt(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.PromptParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if params.Text == "" {
		return nil, invalidParams("the prompt text is required")
	}
	opts, rerr := s.inputOptions(entry.sess, params.Delivered, params.Attachments, false)
	if rerr != nil {
		return nil, rerr
	}
	runID, err := entry.sess.Prompt(context.Background(), params.Text, opts...)
	if err != nil {
		return nil, failure(err)
	}
	return protocol.PromptResult{RunID: runID}, nil
}

// agentMessage sends a message to the active run.
func (s *server) agentMessage(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.MessageParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if params.Text == "" {
		return nil, invalidParams("the message text is required")
	}
	mode, rerr := inputMode(params.Mode)
	if rerr != nil {
		return nil, rerr
	}
	opts, rerr := s.inputOptions(entry.sess, params.Delivered, params.Attachments, true)
	if rerr != nil {
		return nil, rerr
	}
	inputID, err := entry.sess.Send(params.Text, mode, opts...)
	if err != nil {
		return nil, failure(err)
	}
	return protocol.MessageResult{InputID: inputID}, nil
}

// inputMode returns the mode a message is delivered in.
func inputMode(name string) (core.InputMode, *protocol.Error) {
	switch name {
	case "", "steer":
		return core.Steer, nil
	case "interrupt":
		return core.Interrupt, nil
	case "follow_up":
		return core.FollowUp, nil
	}
	return "", invalidParams("the mode must be steer, interrupt or follow_up, not %q", name)
}

// inputOptions keeps references on the wire side. The session checks and
// snapshots the complete input at admission, just as it does for inline data.
func (s *server) inputOptions(sess *core.Session, delivered *protocol.Delivered, attachments []protocol.Attachment, message bool) ([]core.InputOption, *protocol.Error) {
	var opts []core.InputOption
	if delivered != nil {
		if delivered.UpToChars < 0 {
			return nil, invalidParams("upto_chars must not be negative")
		}
		if delivered.MessageID == "" {
			return nil, invalidParams("the message id is required")
		}
		opts = append(opts, core.WithDelivered(delivered.MessageID, delivered.UpToChars))
	}
	if len(attachments) == 0 {
		return opts, nil
	}
	images := make([]core.Attachment, len(attachments))
	var ids []string
	for i, a := range attachments {
		images[i] = core.Attachment{Modality: core.ModalityImage, MediaType: a.MediaType, Data: a.Data}
		if a.BlobID != "" {
			ids = append(ids, a.BlobID)
		}
	}
	if len(ids) != 0 {
		if rerr := s.checkAttachmentRefs(sess, images); rerr != nil {
			return nil, rerr
		}
		if message {
			runID := sess.ActiveRunID()
			if runID == "" {
				return nil, failure(core.ErrNotRunning)
			}
			opts = append(opts, core.WithTargetRun(runID))
		}
		if rerr := s.resolveAttachments(sess, ids, images); rerr != nil {
			return nil, rerr
		}
	}
	return append(opts, core.WithAttachments(images...)), nil
}

func (s *server) checkAttachmentRefs(sess *core.Session, images []core.Attachment) *protocol.Error {
	if s.opts.ResolveAttachments == nil {
		return protocol.Errorf(protocol.CodeInvalidParams, protocol.DataUnsupportedAttachment, "this binary does not resolve attachment references")
	}
	if !sess.ChatModel().Reads(core.ModalityImage) {
		return failure(&core.ErrUnsupportedAttachment{Message: "poo: the model does not read image input"})
	}
	if len(images) > core.MaxInputImages {
		return invalidParams("too many images in one input")
	}
	// Reject a bad inline neighbor or impossible declaration before asking
	// the binary to read anything. Only reference slots have nil data.
	remaining := core.MaxImageBytes
	for _, image := range images {
		if image.Data != nil {
			if _, err := core.CheckAttachment(image); err != nil {
				return invalidParams("%s", err)
			}
			remaining -= len(image.Data)
			if remaining <= 0 {
				return invalidParams("no room for the referenced images")
			}
		} else if image.MediaType != "" && !core.IsMediaType(core.ModalityImage, image.MediaType) {
			return invalidParams("the attachment does not declare an accepted image type")
		}
	}
	return nil
}

func (s *server) resolveAttachments(sess *core.Session, ids []string, images []core.Attachment) *protocol.Error {
	select {
	case s.lookupSlots <- struct{}{}:
		defer func() { <-s.lookupSlots }()
	default:
		return protocol.Errorf(protocol.CodeServerError, protocol.DataBusy, "too many concurrent attachment lookups")
	}
	if s.lookupCtx.Err() != nil {
		return invalidParams("could not resolve the attachments")
	}
	data, err := s.opts.ResolveAttachments(s.lookupCtx, sess.ID(), ids)
	if err != nil || s.lookupCtx.Err() != nil || len(data) != len(ids) {
		// A lookup failure can contain private IDs or storage credentials.
		return invalidParams("could not resolve the attachments")
	}
	for i := range images {
		if images[i].Data == nil {
			images[i].Data, data = data[0], data[1:]
		}
	}
	return nil
}

// agentInspect reports a session's state, its events, and the outcome
// of a run it waits for.
//
// The wait is not a failure: a wait that runs out answers with
// timed_out, and the client asks again.
func (s *server) agentInspect(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.InspectParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	var events []protocol.Event
	var next int64
	var more bool
	if entry.buffer != nil {
		// A hub session's log is the bounded buffer: a cursor below its
		// floor is answered with the reset, never a silent gap.
		var reset bool
		events, next, more, reset = entry.buffer.inspect(params.AfterSeq, pageBudget(s.bounds.EventPageBytes, s.bounds.QueueBytes))
		if reset {
			return nil, resetError(entry.id, entry.buffer.oldest())
		}
	} else {
		events, next, more = entry.eventsAfter(params.AfterSeq, pageBudget(s.bounds.EventPageBytes, s.bounds.QueueBytes))
	}
	result := protocol.InspectResult{
		Events:  events,
		NextSeq: next,
		HasMore: more,
		State:   string(entry.sess.State()),
	}
	if result.Events == nil {
		result.Events = []protocol.Event{}
	}
	if params.Wait == nil {
		return result, nil
	}
	if params.Wait.Until != "settled" {
		return nil, invalidParams("the wait must be for a settled run, not %q", params.Wait.Until)
	}
	if params.Wait.RunID == "" {
		return nil, invalidParams("the wait needs a run id")
	}
	timeout := time.Duration(params.Wait.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = DefaultInspectTimeout
	}
	settled, timedOut := entry.waitForSettle(params.Wait.RunID, timeout)
	if timedOut {
		result.TimedOut = true
		return result, nil
	}
	if settled.RunID == "" {
		// The session closed while the client waited, and the run did
		// not settle: the waiter is told the session is closed.
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed,
			"the session %q is closed", entry.id)
	}
	result.Settled = &settled
	return result, nil
}

// agentCancel ends the run the request names.
//
// The cancel is idempotent: a run that has already settled is not an
// error, and a run the session does not have is. Only the run the
// request names can end, so a cancel that arrives after that run
// settled leaves the next run running.
func (s *server) agentCancel(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.CancelParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if params.RunID == "" {
		return nil, invalidParams("the run id is required")
	}
	if entry.sess.CancelRun(params.RunID, sourceCancelClient) {
		return map[string]any{}, nil
	}
	if _, settled := entry.sess.Result(params.RunID); settled {
		// The run has settled already. The cancel is idempotent.
		return map[string]any{}, nil
	}
	return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataRunNotFound,
		"the session %q has no run %q", entry.id, params.RunID)
}

func (s *server) agentBackground(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.BackgroundParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if params.RunID == "" || params.Handle == "" {
		return nil, invalidParams("the run id and call handle are required")
	}
	id, err := entry.sess.BackgroundCall(params.RunID, params.Handle)
	if err != nil {
		return nil, failure(err)
	}
	return protocol.BackgroundResult{JobID: id}, nil
}

// jobCancel stops one background job.
//
// The cancel is idempotent: an unknown job and a job that has finished
// are both answered with an empty result.
func (s *server) jobCancel(raw json.RawMessage) (any, *protocol.Error) {
	var params protocol.JobCancelParams
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return nil, paramsFailure(err)
	}
	entry, rerr := s.lookup(params.SessionID)
	if rerr != nil {
		return nil, rerr
	}
	if params.JobID == "" {
		return nil, invalidParams("the job id is required")
	}
	err := entry.sess.CancelJob(params.JobID)
	if err != nil && !errors.Is(err, core.ErrUnknownJob) {
		return nil, failure(err)
	}
	return map[string]any{}, nil
}

// jobsOf returns the session's jobs.
func jobsOf(sess *core.Session) []protocol.JobInfo {
	jobs := sess.Jobs()
	out := make([]protocol.JobInfo, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, protocol.JobInfo{
			JobID:     job.JobID,
			Tool:      job.Tool,
			Handle:    job.Handle,
			RunID:     job.RunID,
			StartedAt: job.StartedAt,
			Status:    job.Status,
		})
	}
	return out
}

// promptOf returns the session's system prompt.
func promptOf(sess *core.Session) protocol.PromptStateInfo {
	state := sess.PromptState()
	return protocol.PromptStateInfo{
		Text:     state.Text,
		Hash:     state.Hash,
		Sections: state.Sections,
		Preview:  state.Preview,
	}
}

// pendingRunOf returns the wire's view of a session's pending run.
func pendingRunOf(sess *core.Session) *protocol.PendingRunInfo {
	info := sess.PendingRun()
	if info == nil {
		return nil
	}
	return &protocol.PendingRunInfo{
		RunID:       info.RunID,
		Turn:        info.Turn,
		Phase:       string(info.Phase),
		Resumptions: info.Resumptions,
	}
}

// awaitingStatusOf returns the wire's view of what a session's run
// waits on.
func awaitingStatusOf(sess *core.Session) *protocol.AwaitingStatus {
	info, ok := sess.Awaiting()
	if !ok {
		return nil
	}
	// A zero deadline is no deadline: the field is omitted, not the
	// zero time rendered.
	var deadline *time.Time
	if !info.Deadline.IsZero() {
		deadline = &info.Deadline
	}
	return &protocol.AwaitingStatus{
		Kind:     info.Kind,
		AskID:    info.AskID,
		Deadline: deadline,
	}
}

// contains reports that a list holds a value.
func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
