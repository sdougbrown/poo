package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire/protocol"
)

// maxAnswerMessage is the longest message an answer may carry for the
// model. The note reaches the refused call's tool result and the
// session's log, so a longer one is cut at a rune boundary.
const maxAnswerMessage = 2000

// wireClient is the connected client.
//
// It is the perm.Client the asker chain asks: the client answered the
// handshake, and it answers the asks. A client that did not declare
// the permission_answers capability is never asked, because it may not
// answer.
//
// On a hub server the client is a fanout: the ask goes to every
// attachment of the session that negotiated permission_answers, and the
// first answer wins. On a private-hub server it is the one connection,
// exactly as before.
type wireClient struct {
	// srv is the server the client is connected to.
	srv *server
}

// Connected reports that a client is connected.
func (c *wireClient) Connected() bool { return true }

// PermissionAnswers reports that the client declared the capability.
func (c *wireClient) PermissionAnswers() bool {
	c.srv.mu.Lock()
	defer c.srv.mu.Unlock()
	return c.srv.clientInfo.Capabilities.PermissionAnswers
}

// askerFor returns the client the asker chain asks for one session: the
// hub's fanout for a hub session, the connection itself otherwise.
//
// The ask carries the session id, so a fanout reaches the connections
// attached to the session the ask is about and no other. A session the
// hub does not know — one a non-wire asker asked about — falls back to
// the connection's own client, the way it always did.
func (c *wireClient) askerFor(sessionID string) perm.Client {
	if c.srv.hub == nil {
		return c
	}
	if entry, ok := c.srv.hub.sessionByID(sessionID); ok && entry.ask != nil {
		return &fanoutClient{srv: c.srv, entry: entry}
	}
	return c
}

// sessionSlot is the session one sessionClient serves. The wire fills
// it once the opening is registered; before then, the only attachment
// the session could hold is the opening connection's own, and the
// probe the session's start makes falls back to that connection's own
// capability.
type sessionSlot struct {
	mu    sync.Mutex
	entry *session
}

// load returns the session the slot holds, nil before the opening is
// registered. A nil slot has none, the way a private opening has none.
func (s *sessionSlot) load() *session {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entry
}

// store fills the slot with the opening it serves. A nil slot has
// nothing to fill, the way a private opening holds no slot.
func (s *sessionSlot) store(entry *session) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.entry = entry
	s.mu.Unlock()
}

// sessionClient is the perm.Client a hub server hands the factory: it
// routes an ask to the fanout of the session the ask names, so the
// chain's one client per session reaches every attachment.
//
// The ask's session id is read before the ask is sent, and a session the
// hub does not know — an ask a hook or a decision model makes that
// names no wire session — falls back to the connection's own client.
type sessionClient struct {
	// srv is the server the factory builds sessions for.
	srv *server
	// slot is the session the client serves. It is the session the
	// probe answers for, the session the fanout re-checks, and the
	// session the warning describes: one question, asked three ways,
	// answered once.
	slot *sessionSlot
}

// Connected reports that a client is connected.
func (c *sessionClient) Connected() bool { return true }

// PermissionAnswers reports that a client that can answer the asks of
// the session this client serves exists: the opening connection
// declared the capability, or one of the session's attachments did. A
// session with no answerable attachment must not stall its asks, so
// the probe falls back the way a client that declared nothing does.
func (c *sessionClient) PermissionAnswers() bool {
	if entry := c.slot.load(); entry != nil && entry.ask != nil {
		return len(entry.ask.answerable(entry)) > 0
	}
	// The opening is not registered yet — the probe the session's start
	// makes — and the session's only possible attachment is the opening
	// connection's own.
	return (&wireClient{srv: c.srv}).PermissionAnswers()
}

// Ask routes the ask by its session and waits for the answer.
func (c *sessionClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	answer, err := c.AskWithMessage(ctx, ask)
	return answer.Decision, err
}

// AskWithMessage routes the ask by its session and waits for the
// answer, with the message the answer carries.
func (c *sessionClient) AskWithMessage(ctx context.Context, ask perm.Ask) (perm.Answer, error) {
	client := (&wireClient{srv: c.srv}).askerFor(ask.SessionID)
	if messenger, ok := client.(perm.MessageClient); ok {
		return messenger.AskWithMessage(ctx, ask)
	}
	decision, err := client.Ask(ctx, ask)
	return perm.Answer{Decision: decision}, err
}

// fanoutClient is the perm.Client of one hub session's ask fanout.
//
// The asker chain holds one client per session, so the ask it makes for
// a call of that session reaches every attachment that can answer.
type fanoutClient struct {
	// srv is the connection whose factory built the session; the asks
	// fan out from it to the other connections serving the hub.
	srv *server
	// entry is the session the fanout belongs to.
	entry *session
}

// Connected reports that a client is connected: a hub session has a
// client as long as its opening is live, whichever connections come and
// go.
func (c *fanoutClient) Connected() bool { return !c.entry.isClosed() }

// PermissionAnswers reports that at least one attached connection
// declared the capability: an ask with no one to answer it must not
// stall, and the chain falls back at once the way it does for a client
// that declared nothing.
func (c *fanoutClient) PermissionAnswers() bool {
	return len(c.answerableConns()) > 0
}

// answerableConns returns the connections attached to the session that
// negotiated permission_answers.
func (c *fanoutClient) answerableConns() []*server {
	if c.entry.ask == nil {
		return nil
	}
	return c.entry.ask.answerable(c.entry)
}

// Ask sends the ask to every answerable attachment and waits for the
// first answer.
func (c *fanoutClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	answer, err := c.AskWithMessage(ctx, ask)
	return answer.Decision, err
}

// AskWithMessage sends the ask to every answerable attachment of the
// session and waits for the first answer.
//
// The first answer wins. The connections whose answers lose — and any
// that answered after the ask expired — are told with the
// permission/resolved notification, so their prompts retire. A client
// that answered and lost hears the resolution as well, so the answer it
// is waiting to be acknowledged with the ask's own result never arrives
// twice.
func (c *fanoutClient) AskWithMessage(ctx context.Context, ask perm.Ask) (perm.Answer, error) {
	if !c.PermissionAnswers() {
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	params := buildAskParams(ask)
	pending := &pendingAsk{params: params}
	created := false
	f := c.entry.ask
	f.mu.Lock()
	if _, already := f.asks[ask.AskID]; already {
		// The chain re-asks with the recorded id of a durable
		// continuation: the ask the opening already holds is the one the
		// clients are answering.
		pending = f.asks[ask.AskID]
		f.mu.Unlock()
	} else {
		pending.answers = make(map[*server]chan *protocol.Response, c.entry.hub.connsOf())
		pending.winners = make(chan *serverAnswer, c.entry.hub.connsOf())
		pending.done = make(chan struct{})
		f.asks[ask.AskID] = pending
		created = true
		f.mu.Unlock()
	}
	// The answerable set is snapshotted after the ask is registered, so a
	// connection that attaches while the ask is made is on one side of
	// the race or the other: its attach delivers the pending ask, or its
	// attachment is in the set the ask reaches. No connection is left
	// holding neither.
	conns := c.answerableConns()
	if len(conns) == 0 {
		// Nobody can answer now. A new ask is withdrawn the way a defer
		// withdraws it: the chain moves on at once, and a client that
		// attaches later is too late for this ask.
		if created {
			f.mu.Lock()
			delete(f.asks, ask.AskID)
			f.mu.Unlock()
		}
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	answers := pending.winners
	for _, srv := range conns {
		pending.join(srv, c.entry, answers, ctx)
	}
	budget := c.srv.bounds.AskBudget
	timer := time.NewTimer(budget)
	defer timer.Stop()
	var winner *serverAnswer
	select {
	case winner = <-answers:
	case <-ctx.Done():
		c.resolve(ask.AskID, nil, protocol.DecisionDefer)
		return perm.Answer{Decision: perm.DecisionDefer}, ctx.Err()
	case <-timer.C:
		c.resolve(ask.AskID, nil, protocol.DecisionFallback)
		return perm.Answer{Decision: perm.DecisionDefer}, fmt.Errorf("wire: no client answered the ask within %s", budget)
	}
	// The ask is done. The losing attachments are told, and the ask's
	// own answer goes to the chain.
	decision, message, rerr := decodeAnswer(winner.resp)
	if rerr != nil {
		c.resolve(ask.AskID, nil, protocol.DecisionDefer)
		return perm.Answer{Decision: perm.DecisionDefer}, rerr
	}
	c.resolve(ask.AskID, winner.srv, decision)
	return perm.Answer{Decision: permDecisionOf(decision), Message: boundMessage(message)}, nil
}

// resolve ends the ask for every attachment that holds it: the ones
// that did not answer retire their prompt, and the one that did reads
// the decision it already gave.
//
// The resolution holds the fanout's lock, the deliveries' lock: an
// attach that delivers a pending ask under it either delivers before
// this resolution runs — and hears the resolution — or never sees the
// ask. No prompt is left on a connection that was never told.
func (c *fanoutClient) resolve(askID string, winner *server, decision string) {
	f := c.entry.ask
	f.mu.Lock()
	pending, ok := f.asks[askID]
	delete(f.asks, askID)
	if !ok {
		f.mu.Unlock()
		return
	}
	// The waiters the ask still holds — a late attach's among them —
	// end here instead of waiting on a channel nothing will send to.
	pending.closeOnce.Do(func() { close(pending.done) })
	resolved := protocol.ResolvedParams{
		SessionID: c.entry.id,
		AskID:     askID,
		Decision:  decision,
	}
	if decision == protocol.DecisionAllow || decision == protocol.DecisionDeny {
		resolved.Answered = "wire"
	}
	for _, srv := range c.entry.hub.serversFor(c.entry) {
		if srv == winner {
			// The winner's own answer is acknowledged by the ask's
			// result, which the deliverResponse path has already
			// routed; a second notification would tell it its own
			// answer is the resolution.
			_ = srv.pendingAskAnswered(askID, decision)
			continue
		}
		srv.notifyResolved(resolved, pending, askID)
	}
	f.mu.Unlock()
}

// buildAskParams renders the params the wire carries for an ask: one
// form for the single-connection path and the fanout, so the two
// cannot drift apart on the wire.
func buildAskParams(ask perm.Ask) protocol.AskParams {
	params := protocol.AskParams{
		SessionID: ask.SessionID,
		RunID:     ask.RunID,
		AskID:     ask.AskID,
		Tool:      ask.Tool,
		Summary:   ask.Summary,
		Class:     string(ask.Class),
		Reason:    string(ask.Reason),
	}
	if ask.RepeatCount != nil {
		params.RepeatCount = &protocol.RepeatCount{
			Exact: ask.RepeatCount.Exact,
			Near:  ask.RepeatCount.Near,
		}
	}
	return params
}

// serverAnswer is one connection's answer to an ask the fanout sent.
type serverAnswer struct {
	// srv is the connection that answered.
	srv *server
	// resp is the answer's response.
	resp *protocol.Response
}

// permDecisionOf converts the wire's decision to the perm package's.
func permDecisionOf(decision string) perm.Decision {
	switch decision {
	case protocol.DecisionAllow:
		return perm.DecisionAllow
	case protocol.DecisionDeny:
		return perm.DecisionDeny
	}
	return perm.DecisionDefer
}

// answerable returns the connections attached to the session that
// negotiated permission_answers.
func (f *askFanout) answerable(entry *session) []*server {
	if entry.hub == nil {
		return nil
	}
	servers := entry.hub.serversFor(entry)
	out := make([]*server, 0, len(servers))
	for _, srv := range servers {
		if srv.permissionAnswersEnabled() {
			out = append(out, srv)
		}
	}
	return out
}

// Ask sends the ask to the client and waits for its answer.
func (c *wireClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	answer, err := c.AskWithMessage(ctx, ask)
	return answer.Decision, err
}

// AskWithMessage sends the ask to the client and waits for its answer,
// with the message the answer carries.
//
// The request's id is the ask's id, so the client answers it without
// keeping a mapping of its own. A client that answers with an error, a
// client that answers with something that is not a decision, and a
// client that does not answer at all are all deferrals: the chain
// moves on to the next asker.
func (c *wireClient) AskWithMessage(ctx context.Context, ask perm.Ask) (perm.Answer, error) {
	if !c.PermissionAnswers() {
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	params := buildAskParams(ask)
	encoded, err := json.Marshal(params)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, fmt.Errorf("wire: encoding the ask: %w", err)
	}
	id, err := json.Marshal(ask.AskID)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, fmt.Errorf("wire: encoding the ask id: %w", err)
	}
	answers := make(chan *protocol.Response, 1)
	key := idKey(id)
	c.srv.mu.Lock()
	c.srv.pending[key] = answers
	c.srv.mu.Unlock()
	defer func() {
		c.srv.mu.Lock()
		delete(c.srv.pending, key)
		c.srv.mu.Unlock()
	}()
	if err := c.srv.send(protocol.Request{
		JSONRPC: "2.0",
		ID:      id,
		Method:  protocol.MethodPermissionAsk,
		Params:  encoded,
	}); err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	budget := c.srv.bounds.AskBudget
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case answer := <-answers:
		return decisionOf(answer)
	case <-ctx.Done():
		return perm.Answer{Decision: perm.DecisionDefer}, ctx.Err()
	case <-timer.C:
		return perm.Answer{Decision: perm.DecisionDefer}, fmt.Errorf("wire: the client did not answer the ask within %s", budget)
	}
}

// decodeAnswer reads one connection's answer: the wire decision and
// the message, with the empty decision that says the response was no
// decision at all. One form for the single-connection path and the
// fanout, so the two cannot drift apart on the wire.
func decodeAnswer(resp *protocol.Response) (string, string, error) {
	if resp == nil {
		return "", "", errors.New("wire: the client sent no answer")
	}
	if resp.Error != nil {
		return "", "", errors.New(resp.Error.Message)
	}
	var result protocol.AskResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return "", "", fmt.Errorf("wire: decoding the answer: %w", err)
	}
	switch result.Decision {
	case protocol.DecisionAllow, protocol.DecisionDeny:
		return result.Decision, result.Message, nil
	}
	return "", "", nil
}

// decisionOf reads the answer out of a client's response.
//
// An error answer and an answer that is not a decision are deferrals.
func decisionOf(answer *protocol.Response) (perm.Answer, error) {
	decision, message, err := decodeAnswer(answer)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	if decision == "" {
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	return perm.Answer{Decision: permDecisionOf(decision), Message: boundMessage(message)}, nil
}

// boundMessage cuts a message longer than the bound at a rune
// boundary.
func boundMessage(message string) string {
	runes := []rune(message)
	if len(runes) <= maxAnswerMessage {
		return message
	}
	return string(runes[:maxAnswerMessage])
}

// deliverAsk sends one pending ask to this connection's client and
// returns the channel its answer will arrive on, nil when the client
// cannot answer or the ask is already resolved.
//
// The ask's request id is the ask's id, so a client answers without
// keeping a mapping of its own. The server files the answer channel
// under the ask id, and the fanout's resolve tells the other
// connections when the ask is over.
func (s *server) deliverAsk(entry *session, pending *pendingAsk) chan *protocol.Response {
	if !s.permissionAnswersEnabled() {
		return nil
	}
	params := pending.params
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil
	}
	id, err := json.Marshal(params.AskID)
	if err != nil {
		return nil
	}
	answers := make(chan *protocol.Response, 1)
	key := idKey(id)
	s.mu.Lock()
	if s.pending[key] != nil {
		// The ask reached this connection already — an attach during a
		// pending ask delivers it once — so the channel the first
		// delivery made is the one the answer arrives on.
		ch := s.pending[key]
		s.mu.Unlock()
		return ch
	}
	s.pending[key] = answers
	s.mu.Unlock()
	if err := s.send(protocol.Request{
		JSONRPC: "2.0",
		ID:      id,
		Method:  protocol.MethodPermissionAsk,
		Params:  encoded,
	}); err != nil {
		s.mu.Lock()
		delete(s.pending, key)
		s.mu.Unlock()
		return nil
	}
	return answers
}

// pendingAskAnswered retires the ask's prompt on the connection that
// answered it: its own answer is the decision, so it needs no
// resolution notification — but the ask's pending entry goes, so a
// late duplicate answer finds nothing to answer.
func (s *server) pendingAskAnswered(askID string, decision string) bool {
	id, err := json.Marshal(askID)
	if err != nil {
		return false
	}
	key := idKey(id)
	s.mu.Lock()
	_, ok := s.pending[key]
	delete(s.pending, key)
	s.mu.Unlock()
	return ok
}

// notifyResolved tells this connection's client an ask is over.
//
// The notification is sent only for asks the connection received: a
// resolution of an ask the client never saw tells it nothing.
func (s *server) notifyResolved(resolved protocol.ResolvedParams, pending *pendingAsk, askID string) {
	id, err := json.Marshal(askID)
	if err != nil {
		return
	}
	key := idKey(id)
	s.mu.Lock()
	_, held := s.pending[key]
	delete(s.pending, key)
	s.mu.Unlock()
	if !held {
		return
	}
	_ = s.sendNotification(protocol.MethodPermissionResolved, resolved)
}

// permissionAnswersEnabled reports that this connection's client
// declared the permission_answers capability.
func (s *server) permissionAnswersEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientInfo.Capabilities.PermissionAnswers
}

// factoryClient returns the perm.Client the factory builds a session's
// policy with, and the slot the opening fills once it is registered: the
// routing client on a hub server, the connection's own client otherwise.
//
// The policy holds one client, and the chain asks through it, so the
// hub's client routes the ask to the fanout of the session the ask
// names — the sessions a hub serves have attachments on several
// connections, and the ask must reach them all.
func (s *server) factoryClient() (perm.Client, *sessionSlot) {
	if s.hub == nil {
		return s.client, nil
	}
	slot := &sessionSlot{}
	return &sessionClient{srv: s, slot: slot}, slot
}
