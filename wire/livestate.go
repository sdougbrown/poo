package wire

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// livePump is one session opening's live-state invalidation pump.
//
// The pump tells a client that a newer revision exists; it never carries the
// state itself. One pump runs per opening, so a reload of the same session is
// an opening of its own: its hints name its number, and a hint the queue
// evicted is offered again rather than lost.
type livePump struct {
	// started reports that the pump goroutine runs for this attachment.
	// The attachment's lock guards it, so the close and the registration
	// that starts the pump agree on whether there is one.
	started bool
	// retiring is closed when the opening closes, and ends the pump.
	retiring chan struct{}
	// retireOnce closes retiring once, however many closes race.
	retireOnce sync.Once
	// pumped is closed when the pump returns.
	pumped chan struct{}
	// dirty wakes the pump when the queue evicted its hint.
	dirty chan struct{}
	// evictions counts the hints the queue evicted. The pump offers at the
	// count it read before the offer, so an eviction after that read leaves a
	// count the pump has not offered at, and it offers again.
	evictions atomic.Int64
	// hinted is the revision the pump last queued. Only the pump writes it.
	hinted int64
	// acked is the eviction count the pump offered at. Only the pump writes
	// it.
	acked int64
	// cachedRev and cachedLine hold the encoded hint line for one revision so
	// retries after drain or eviction do not re-marshal JSON. Only the pump
	// accesses them.
	cachedRev  int64
	cachedLine []byte
}

// markDirty wakes the pump after an eviction.
//
// The wake is one token deep: the pump re-reads the revision it must offer,
// so a second eviction before it wakes adds nothing.
func (p *livePump) markDirty() {
	select {
	case p.dirty <- struct{}{}:
	default:
	}
}

// startLivePump starts the opening's invalidation pump when the client
// negotiated live state.
//
// The pump starts after the response that named the session is queued: a
// client that reads the response for a hint of a session it has not learned
// about never sees one. It starts with nothing offered, so a revision
// published before it ran is offered too.
func (s *server) startLivePump(entry *session) {
	if !s.liveStateEnabled() {
		return
	}
	// The start is exclusive with the attachment's removal: the session's
	// lock is held across the closing check and the started set, and the
	// server's lock across the lookup, so an attach that races a detach
	// either starts a pump the removal will retire, or starts none. The
	// lock order is the session's, then the server's, then the
	// attachment's — the order every holder of two of them follows.
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.closing || entry.closed {
		return
	}
	s.mu.Lock()
	att := s.attachments[entry.id]
	if s.detaching || att == nil || att.entry != entry {
		s.mu.Unlock()
		return
	}
	att.mu.Lock()
	already := att.live.started
	att.live.started = true
	att.mu.Unlock()
	s.mu.Unlock()
	if already {
		return
	}
	go s.pumpLiveState(att)
}

// pumpLiveState offers the attachment's latest revision until the
// attachment ends.
//
// Every wait watches the attachment's retirement, so a pump never
// outlives the connection it invalidates for.
func (s *server) pumpLiveState(att *attachment) {
	defer close(att.live.pumped)
	entry := att.entry
	for {
		rev, changed := entry.sess.LiveStateChanged()
		if rev > att.live.hinted || att.live.evictions.Load() != att.live.acked {
			queued, drained := s.offerLiveState(att, rev)
			if !queued {
				if drained == nil {
					// The queue is closed or a hint could not be built: an
					// invalidation never fails the transport.
					return
				}
				select {
				case <-drained:
					continue
				case <-att.live.retiring:
					return
				}
			}
		}
		select {
		case <-changed:
		case <-att.live.dirty:
		case <-att.live.retiring:
			return
		}
	}
}

// offerLiveState queues the attachment's invalidation hint for a revision.
//
// It reports whether the hint is queued, and the drain channel to wait on when
// the queue has no room for it.
func (s *server) offerLiveState(att *attachment, rev int64) (bool, <-chan struct{}) {
	entry := att.entry
	if att.live.cachedRev != rev || att.live.cachedLine == nil {
		line, err := liveStateHint(entry, rev)
		if err != nil {
			return false, nil
		}
		att.live.cachedRev = rev
		att.live.cachedLine = line
	}
	line := att.live.cachedLine
	// The count is read before the offer, so a hint the queue evicts after it
	// leaves a count the pump has not offered at.
	evictions := att.live.evictions.Load()
	queued, drained := att.pushHint(hintLiveState, line, func() {
		att.live.evictions.Add(1)
		att.live.markDirty()
	})
	if queued {
		att.live.hinted = rev
		att.live.acked = evictions
	}
	return queued, drained
}

// retireLivePump ends the attachment's pump and withdraws its queued hint.
//
// A hint the writer already popped is not retracted: the queue holds it ahead
// of the notification that says the attachment ended.
func (s *server) retireLivePump(entry *session) {
	att := s.attachmentOf(entry)
	if att == nil {
		// The connection's own teardown and a close both reach here for
		// sessions the connection never attached to; there is nothing
		// to retire.
		return
	}
	att.mu.Lock()
	started := att.live.started
	att.mu.Unlock()
	if !started {
		return
	}
	att.live.retireOnce.Do(func() { close(att.live.retiring) })
	<-att.live.pumped
	s.out.retireHint(hintKey{entry: entry, kind: hintLiveState, conn: s})
}

// liveStateHint returns the invalidation hint's line, newline included.
func liveStateHint(entry *session, rev int64) ([]byte, error) {
	return encodeNotificationLine(protocol.MethodSessionLiveStateChanged, protocol.LiveStateChangedParams{
		SessionID: entry.id,
		Opening:   entry.opening,
		Rev:       rev,
	})
}

// liveStateBudget returns how many bytes of the response line the state may
// take.
//
// A response line shares the output queue with everything else, so it claims
// at most halfQueueBudget. What is left for the state is that budget minus
// the frame around it: the JSON-RPC envelope, the request id, the opening and
// the newline.
func (s *server) liveStateBudget(id json.RawMessage, opening int64) int {
	empty, err := json.Marshal(protocol.LiveState{})
	if err != nil {
		return 0
	}
	result, err := json.Marshal(protocol.LiveStateResult{Opening: opening, State: protocol.LiveState{}})
	if err != nil {
		return 0
	}
	line, err := json.Marshal(protocol.Response{JSONRPC: "2.0", ID: id, Result: result})
	if err != nil {
		return 0
	}
	return halfQueueBudget(s.bounds.QueueBytes) - (len(line) + 1 - len(empty))
}

// LiveStateOf converts a session's live state into the wire's shape.
//
// The wire has its own copy of the state so wire/protocol stays stdlib-only.
// A new core field must be mirrored in protocol.LiveState and LiveStateOf, or
// the mirror tests fail. The snapshot is the caller's copy, so the conversion
// shares its feed value bytes rather than copying them again.
//
// It is exported for a view host, which reads the session it serves in
// process: the host's state and session/live_state's are the one conversion.
func LiveStateOf(state core.LiveState) protocol.LiveState {
	interruptedRuns := state.InterruptedRuns
	if interruptedRuns == nil {
		interruptedRuns = []string{}
	}
	reasoningLevels := state.Model.ReasoningLevels
	if reasoningLevels == nil {
		reasoningLevels = []string{}
	}
	out := protocol.LiveState{
		Session: protocol.LiveSession{
			ID:         state.Session.ID,
			Name:       state.Session.Name,
			Mode:       state.Session.Mode,
			WorkingDir: state.Session.WorkingDir,
			RecordsDir: state.Session.RecordsDir,
		},
		Admission:        state.Admission,
		InterruptedRuns:  interruptedRuns,
		Asks:             make(map[string]protocol.LiveAsk, len(state.Asks)),
		Calls:            make(map[string]protocol.LiveCall, len(state.Calls)),
		Jobs:             make(map[string]protocol.LiveJob, len(state.Jobs)),
		Results:          make(map[string]protocol.LiveResult, len(state.Results)),
		ResultsTruncated: state.ResultsTruncated,
		Feeds:            make(map[string]protocol.LiveFeed, len(state.Feeds)),
		FeedsTruncated:   state.FeedsTruncated,
		Model: protocol.LiveModel{
			Chat:            state.Model.Chat,
			Reasoning:       state.Model.Reasoning,
			ReasoningMode:   state.Model.ReasoningMode,
			ReasoningLevels: reasoningLevels,
			ContextLimit:    state.Model.ContextLimit,
			InputLimit:      state.Model.InputLimit,
			MaxOutput:       state.Model.MaxOutput,
		},
		Context: protocol.LiveContext{
			InputTokens: state.Context.InputTokens,
			Limit:       state.Context.Limit,
			Estimated:   state.Context.Estimated,
		},
		Usage: protocol.LiveUsage{
			Input:     state.Usage.Input,
			Output:    state.Usage.Output,
			CacheRead: state.Usage.CacheRead,
		},
		Asides: make([]protocol.LiveAside, len(state.Asides)),
		Rev:    state.Rev,
	}
	if state.Focus != nil {
		out.Focus = &protocol.LiveFocus{Root: state.Focus.Root, Linked: state.Focus.Linked}
	}
	if state.LimitWait != nil {
		out.LimitWait = &protocol.LiveLimitWait{RunID: state.LimitWait.RunID, Until: state.LimitWait.Until}
	}
	if state.Run != nil {
		out.Run = &protocol.LiveRun{ID: state.Run.ID, Phase: state.Run.Phase}
	}
	if state.LastRequest != nil {
		out.LastRequest = &protocol.LiveLastRequest{
			Input:     state.LastRequest.Input,
			CacheRead: state.LastRequest.CacheRead,
		}
	}
	if state.Compaction != nil {
		out.Compaction = &protocol.LiveCompaction{
			At:           state.Compaction.At,
			Strategy:     state.Compaction.Strategy,
			TokensBefore: state.Compaction.TokensBefore,
			TokensAfter:  state.Compaction.TokensAfter,
		}
	}
	for id, ask := range state.Asks {
		out.Asks[id] = protocol.LiveAsk{
			Tool:     ask.Tool,
			Action:   ask.Action,
			Summary:  ask.Summary,
			Class:    ask.Class,
			Deadline: ask.Deadline,
		}
	}
	for handle, call := range state.Calls {
		out.Calls[handle] = protocol.LiveCall{
			Tool:     call.Tool,
			Eligible: call.Eligible,
			Live:     call.Live,
		}
	}
	for id, job := range state.Jobs {
		out.Jobs[id] = protocol.LiveJob{
			Tool:      job.Tool,
			Handle:    job.Handle,
			RunID:     job.RunID,
			StartedAt: job.StartedAt,
			Status:    job.Status,
		}
	}
	for id, result := range state.Results {
		out.Results[id] = protocol.LiveResult{
			OriginKind: result.OriginKind,
			Origin:     result.Origin,
			State:      result.State,
		}
	}
	for id, feed := range state.Feeds {
		out.Feeds[id] = protocol.LiveFeed{
			Name:         feed.Name,
			Scope:        feed.Scope,
			Kind:         feed.Kind,
			Target:       feed.Target,
			Status:       feed.Status,
			Attempt:      feed.Attempt,
			RestartAt:    feed.RestartAt,
			LastError:    feed.LastError,
			ValueRefused: feed.ValueRefused,
			Value:        feed.Value,
			ValueRev:     feed.ValueRev,
			ValueAt:      feed.ValueAt,
		}
	}
	return out
}
