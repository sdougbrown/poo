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

// sessionClient is the client of one hub session opening.
type sessionClient struct {
	srv  *server
	slot *sessionSlot
}

// client uses the opening's fanout once the factory returns the session.
func (c *sessionClient) client() perm.MessageClient {
	if entry := c.slot.load(); entry != nil {
		return &fanoutClient{srv: c.srv, entry: entry}
	}
	return &wireClient{srv: c.srv}
}

// Connected reports that a client is connected.
func (c *sessionClient) Connected() bool { return c.client().Connected() }

// PermissionAnswers reports that this opening can receive an answer.
func (c *sessionClient) PermissionAnswers() bool {
	return c.client().PermissionAnswers()
}

// Ask routes the ask by its session and waits for the answer.
func (c *sessionClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	answer, err := c.AskWithMessage(ctx, ask)
	return answer.Decision, err
}

// AskWithMessage routes the ask by its session and waits for the
// answer, with the message the answer carries.
func (c *sessionClient) AskWithMessage(ctx context.Context, ask perm.Ask) (perm.Answer, error) {
	return c.client().AskWithMessage(ctx, ask)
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
	if c.entry.ask == nil || c.entry.isClosed() {
		return nil
	}
	return c.entry.ask.answerable(c.entry)
}

// Ask sends the ask to every answerable attachment and waits for the
// first valid answer.
func (c *fanoutClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	answer, err := c.AskWithMessage(ctx, ask)
	return answer.Decision, err
}

// AskWithMessage sends the ask to every answerable attachment of the
// session and waits for the first valid answer.
//
// The first valid answer wins. The connections whose answers lose — and any
// that answered after the ask expired — are told with the
// permission/resolved notification, so their prompts retire. A client
// that answered and lost hears the resolution as well, so the answer it
// is waiting to be acknowledged with the ask's own result never arrives
// twice.
func (c *fanoutClient) AskWithMessage(ctx context.Context, ask perm.Ask) (perm.Answer, error) {
	if ask.SessionID != c.entry.id || !c.PermissionAnswers() {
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
		if _, err := srv.deliverAsk(c.entry, pending); err == nil {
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
	c.resolve(ask.AskID, winner.att, winner.result.Decision)
	return winner.answer(), nil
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
		if att.srv.retireRequest(protocol.MethodPermissionAsk, pending.key, att) && att != winner {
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
		Action:    ask.Action,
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
	att    *attachment
	result protocol.AskResult
}

func (a *serverAnswer) answer() perm.Answer {
	return perm.Answer{Decision: permDecisionOf(a.result.Decision), Message: boundMessage(a.result.Message)}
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
// An invalid response leaves the ask pending until a valid answer or the
// deadline.
func (c *wireClient) AskWithMessage(ctx context.Context, ask perm.Ask) (perm.Answer, error) {
	if !c.PermissionAnswers() {
		return perm.Answer{Decision: perm.DecisionDefer}, nil
	}
	pending, err := newPendingAsk(ask)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	id, err := c.srv.deliverAsk(nil, pending)
	if err != nil {
		return perm.Answer{Decision: perm.DecisionDefer}, err
	}
	defer c.srv.forgetRequest(id)
	budget := c.srv.bounds.AskBudget
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case answer := <-pending.winner:
		return answer.answer(), nil
	case <-ctx.Done():
		return perm.Answer{Decision: perm.DecisionDefer}, ctx.Err()
	case <-timer.C:
		return perm.Answer{Decision: perm.DecisionDefer}, fmt.Errorf("wire: the client did not answer the ask within %s", budget)
	}
}

// decodeAnswer accepts only a result that makes an allow or deny decision.
func decodeAnswer(resp *protocol.Response) (protocol.AskResult, bool) {
	var result protocol.AskResult
	if resp.Error != nil || json.Unmarshal(resp.Result, &result) != nil {
		return protocol.AskResult{}, false
	}
	switch result.Decision {
	case protocol.DecisionAllow, protocol.DecisionDeny:
		return result, true
	}
	return protocol.AskResult{}, false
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
	return &pendingAsk{
		request: protocol.Request{Method: protocol.MethodPermissionAsk, Params: params},
		key:     requestKey{sessionID: ask.SessionID, id: ask.AskID},
		winner:  make(chan *serverAnswer, 1),
	}, nil
}

// deliverAsk reserves the connection's response route before sending.
// Hub deliveries hold the fanout lock through the queue push, not the wait.
func (s *server) deliverAsk(entry *session, ask *pendingAsk) (string, error) {
	s.mu.Lock()
	var att *attachment
	if entry != nil {
		att = s.attachments[entry.id]
		if s.detaching || att == nil || att.entry != entry || !s.clientInfo.Capabilities.PermissionAnswers {
			s.mu.Unlock()
			return "", errors.New("wire: no eligible attachment")
		}
	}
	// A private server can resume a crashed run on the same connection.
	// Its re-ask replaces the old delivery for the same logical ask.
	req := ask.request
	if current := s.requestIDLocked(req.Method, ask.key, att); current != "" {
		if att != nil {
			s.mu.Unlock()
			return current, nil
		}
		s.forgetRequestLocked(current)
	}
	id, err := s.reserveRequestLocked(&req, ask.key, att, func(resp *protocol.Response) bool {
		result, ok := decodeAnswer(resp)
		if !ok {
			return false
		}
		ask.first.Do(func() { ask.winner <- &serverAnswer{att: att, result: result} })
		return true
	})
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if err := s.send(req); err != nil {
		s.forgetRequest(id)
		return "", err
	}
	return id, nil
}

// permissionAnswersEnabled reports that this connection can answer asks.
func (s *server) permissionAnswersEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.detaching && s.clientInfo.Capabilities.PermissionAnswers
}

// factoryClient returns the perm.Client the factory builds a session's
// policy with, and the slot the opening fills once it is registered: the
// routing client on a hub server, the connection's own client otherwise.
func (s *server) factoryClient() (perm.Client, *sessionSlot) {
	if s.hub == nil {
		return s.client, nil
	}
	slot := &sessionSlot{}
	return &sessionClient{srv: s, slot: slot}, slot
}
