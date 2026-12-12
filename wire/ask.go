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
	pending, err := newPendingAsk(ask)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	f := c.entry.ask
	f.mu.Lock()
	if f.asks[ask.AskID] != nil {
		f.mu.Unlock()
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	// Late joins and resolution use this same lock. No forwarder can
	// reorder answers, and a join cannot deliver the same ask twice.
	f.asks[ask.AskID] = pending
	delivered := false
	for _, srv := range c.answerableConns() {
		if srv.deliverAsk(c.entry, pending) == nil {
			delivered = true
		}
	}
	if !delivered {
		delete(f.asks, ask.AskID)
		f.mu.Unlock()
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	f.mu.Unlock()
	budget := c.srv.bounds.AskBudget
	timer := time.NewTimer(budget)
	defer timer.Stop()
	var winner *serverAnswer
	select {
	case winner = <-pending.winner:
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
	if rerr != nil || decision == "" {
		c.resolve(ask.AskID, nil, protocol.DecisionDefer)
		return perm.Answer{Decision: perm.DecisionDefer}, rerr
	}
	c.resolve(ask.AskID, winner.att, decision)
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
func (c *fanoutClient) resolve(askID string, winner *attachment, decision string) {
	f := c.entry.ask
	f.mu.Lock()
	pending, ok := f.asks[askID]
	delete(f.asks, askID)
	if !ok {
		f.mu.Unlock()
		return
	}
	resolved := protocol.ResolvedParams{
		SessionID: c.entry.id,
		AskID:     askID,
		Decision:  decision,
	}
	if decision == protocol.DecisionAllow || decision == protocol.DecisionDeny {
		resolved.Answered = "wire"
	}
	for _, att := range c.entry.hub.attachmentsFor(c.entry) {
		if delivered := att.srv.retireAsk(pending); delivered != nil && delivered != winner {
			_ = att.srv.sendNotification(protocol.MethodPermissionResolved, resolved)
		}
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
	// att is the attachment that answered, nil for a private connection.
	att *attachment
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
	attachments := entry.hub.attachmentsFor(entry)
	out := make([]*server, 0, len(attachments))
	for _, att := range attachments {
		if att.srv.permissionAnswersEnabled() {
			out = append(out, att.srv)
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
	pending, err := newPendingAsk(ask)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	if err := c.srv.deliverAsk(nil, pending); err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	defer c.srv.retireAsk(pending)
	budget := c.srv.bounds.AskBudget
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case answer := <-pending.winner:
		return decisionOf(answer.resp)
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

func newPendingAsk(ask perm.Ask) (*pendingAsk, error) {
	params, err := json.Marshal(buildAskParams(ask))
	if err != nil {
		return nil, fmt.Errorf("wire: encoding the ask: %w", err)
	}
	id, err := json.Marshal(ask.AskID)
	if err != nil {
		return nil, fmt.Errorf("wire: encoding the ask id: %w", err)
	}
	return &pendingAsk{
		request: protocol.Request{JSONRPC: "2.0", ID: id, Method: protocol.MethodPermissionAsk, Params: params},
		key:     idKey(id),
		winner:  make(chan *serverAnswer, 1),
	}, nil
}

// deliverAsk reserves the connection's response route before sending.
// Hub deliveries hold the fanout lock through the queue push, not the wait.
func (s *server) deliverAsk(entry *session, ask *pendingAsk) error {
	s.mu.Lock()
	var att *attachment
	if entry != nil {
		att = s.attachments[entry.id]
		if s.detaching || att == nil || att.entry != entry || !s.clientInfo.Capabilities.PermissionAnswers {
			s.mu.Unlock()
			return errors.New("wire: no eligible attachment")
		}
	}
	// A private server can resume a crashed run on the same connection.
	// Its re-ask replaces the old route under the recorded ask ID.
	if current, ok := s.pending[ask.key]; ok && s.hub != nil {
		s.mu.Unlock()
		if current.ask == ask && current.att == att {
			return nil
		}
		return errors.New("wire: permission request id already in use")
	}
	s.pending[ask.key] = askDelivery{ask: ask, att: att}
	s.mu.Unlock()
	if err := s.send(ask.request); err != nil {
		s.retireAsk(ask)
		return err
	}
	return nil
}

// An answer does not retire its delivery: even an answering client must
// hear the resolution if another attachment won.
func (s *server) retireAsk(ask *pendingAsk) *attachment {
	s.mu.Lock()
	defer s.mu.Unlock()
	delivery := s.pending[ask.key]
	if delivery.ask != ask {
		return nil
	}
	delete(s.pending, ask.key)
	return delivery.att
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
