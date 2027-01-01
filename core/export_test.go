package core

import (
	"encoding/json"
	"time"
)

// SetRecordWriteBudget changes how long one record write may take on
// one session.
//
// The budget is per session, so a test never races another session's
// run goroutine.
func SetRecordWriteBudget(s *Session, d time.Duration) {
	s.recordWriteBudget = d
}

// SetObserverDropInterval changes how often the overflow records are
// written, and returns a function that restores the previous interval.
//
// The interval is the one second; a test that waits for a
// coalesced record shortens it.
func SetObserverDropInterval(d time.Duration) func() {
	prev := observerDropInterval
	observerDropInterval = d
	return func() { observerDropInterval = prev }
}

// SetObserverBuffer changes how many events an observer may fall behind
// before it takes the rest from the bus's log, and returns a function
// that restores the previous buffer.
//
// The buffer is the 1024; a test that fills it shortens it.
func SetObserverBuffer(n int) func() {
	prev := observerBuffer
	observerBuffer = n
	return func() { observerBuffer = prev }
}

// SetObserverStopBudget changes how long the bus waits for the observers
// to finish their backlog at close, and returns a function that restores
// the previous budget.
//
// The budget is the two seconds; a test that stalls an observer past it
// shortens it.
func SetObserverStopBudget(d time.Duration) func() {
	prev := observerStopBudget
	observerStopBudget = d
	return func() { observerStopBudget = prev }
}

// ObserverDone returns the channel the observer's delivery goroutine
// closes when it ends.
//
// The channel belongs to the slot the bus registered, and a closed bus
// keeps no slots, so a test reads it before the close. It is nil when the
// session has no slot for the observer.
func ObserverDone(s *Session, o Observer) <-chan struct{} {
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	for _, slot := range s.events.observers {
		if slot.observer == o {
			return slot.done
		}
	}
	return nil
}

// LogDropped returns how many diagnostics the session's non-blocking
// logger dropped because its queue was full.
func LogDropped(s *Session) int64 {
	if s.logs == nil {
		return 0
	}
	return s.logs.droppedCount()
}

// SessionView returns the model's history as a read-only view.
func SessionView(s *Session) View { return s.view() }

// Messages returns the model's history, in the order the model reads
// it.
func Messages(s *Session) []Message { return s.view().Messages() }

// TurnSpanMessages returns the messages one session turn's span covers.
//
// The second result reports whether the session has a span for the turn.
func TurnSpanMessages(s *Session, turn int) (msgs []Message, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	span, ok := s.spanForTurnLocked(turn)
	if !ok {
		return nil, false
	}
	return append([]Message(nil), s.history[span.start:span.end]...), true
}

// SessionProfile returns the profile the session was built with.
func SessionProfile(s *Session) string { return s.opts.Profile }

// SessionChatModel returns the model the session talks to.
func SessionChatModel(s *Session) ModelInfo { return s.opts.Model }

// QueueFeedInput queues one feed's input for the model.
//
// The option that installs a feed is the supported entry, so a test
// reaches the acceptance through this. The input belongs to no attempt,
// so no attempt bounds it.
func QueueFeedInput(s *Session, feed, from, text string) error {
	return s.queueFeedInput(feedInput{instance: feed, from: from, text: text})
}

// QueueFeedImageInput queues one feed's input that carries an image,
// admitting the image the way a feed's emit does.
func QueueFeedImageInput(s *Session, feed, from, text string, image *FeedImage) error {
	attachments, err := s.feedImageAttachments(feed, image)
	if err != nil {
		return err
	}
	return s.queueFeedInput(feedInput{instance: feed, from: from, text: text, attachments: attachments})
}

// SetFeedRestartDelay replaces how long the session's feeds wait before
// their next attempt, and returns a function that restores the rule.
//
// The delay is per session, so a test never races another session's feed
// supervisor.
func SetFeedRestartDelay(s *Session, fn func(ran, prev time.Duration) time.Duration) func() {
	previous := s.feedDelay
	s.feedDelay = fn
	return func() { s.feedDelay = previous }
}

// ClearJobQueueForTest empties the session's queued job results so a test
// can drive the wake path that finds an empty queue after reserving.
func ClearJobQueueForTest(s *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobQueue = nil
}

// RequeueAtFront puts a queued input back at the front of the session's
// job queue, the way an abandoned delivery does. The queue is in
// completion order, so a test reaches the reordered queue the backlog
// cap must read through this.
func RequeueAtFront(s *Session, inputID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, item := range s.jobQueue {
		if item.result.id != inputID {
			continue
		}
		s.jobQueue = append(s.jobQueue[:i], s.jobQueue[i+1:]...)
		s.jobQueue = append([]jobQueueItem{item}, s.jobQueue...)
		return
	}
}

func (s *Session) FeedsToolForTest() Tool { return s.opts.Tools[FeedsToolName] }

// SubscribeFeed starts one instance of an optional feed, the way the
// feeds tool does, and reports the instance and whether this call
// started it.
func SubscribeFeed(s *Session, feed string, scope map[string]string) (string, bool, error) {
	return s.subscribeFeed(feedSubscription{feed: feed, scope: scope})
}

// SubscribeFeedWithEnd starts one instance of an optional feed with the
// end condition the call names, the way the feeds tool does.
func SubscribeFeedWithEnd(s *Session, feed string, scope map[string]string, once bool, untilJob string) (string, bool, error) {
	return s.subscribeFeed(feedSubscription{feed: feed, scope: scope, end: feedEnd{once: once, untilJob: untilJob}})
}

// SubscribeFeedWithPrompt starts one instance of an optional feed and sets
// the filter prompt the call names, the way the feeds tool does.
func SubscribeFeedWithPrompt(s *Session, feed string, scope map[string]string, prompt *FeedFilterPrompt) (string, bool, error) {
	hasMinNoProbability := prompt != nil && prompt.MinNoProbability != 0
	return s.subscribeFeed(feedSubscription{feed: feed, scope: scope, prompt: prompt, hasMinNoProbability: hasMinNoProbability})
}

// ReportFeedFault reports one attempt's fault the way the attempt's
// supervisor does, so a test can drive the path for an attempt that is no
// longer the instance's current one.
func ReportFeedFault(s *Session, instance string, attempt int, fault *FeedFault) {
	s.mu.Lock()
	f, ok := s.feeds[instance]
	s.mu.Unlock()
	if !ok {
		return
	}
	s.reportFeedFault(f, attempt, time.Now(), fault)
}

// PendingFaultReportAttempt returns the attempt whose fault report is
// accepted and not yet queued, and whether one is.
func PendingFaultReportAttempt(s *Session, instance string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.pendingFaultReports[Origin(instance)]
	if !ok {
		return 0, false
	}
	return pending.attempt, true
}

// RetireFaultReport retires the fault report reservation an attempt took,
// the way the report path does once its report is queued.
func RetireFaultReport(s *Session, instance string, attempt int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retireFaultReportLocked(Origin(instance), attempt)
}

// SetSettleSeam installs the seam a settled run's finalization holds at,
// and returns a function that removes it.
func SetSettleSeam(s *Session, seam func()) func() { return s.setSettleSeam(seam) }

// LiveTransaction runs fn as one live-state transaction under the session's
// lock, the way an owner does: everything fn stages commits as one revision
// before the lock is released.
func LiveTransaction(s *Session, fn func(stage func(func(*LiveState)))) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.liveTxLocked()
	fn(tx.stage)
	tx.commitLocked()
}

// LiveOperation runs fn as one live-state transaction under the session's
// lock and hands it the transaction's feed staging, so a test drives an
// operation that stages several changes, rows and values among them.
func LiveOperation(s *Session, fn func(stage func(func(*LiveState)), stageValue func(string, json.RawMessage, int64, string) error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.liveTxLocked()
	fn(tx.stage, tx.stageFeedValue)
	tx.commitLocked()
}

// StageLiveFeedValue stages one state feed's value the way a feed's owner
// does, publishes what the refusal staged, and reports the refusal.
func StageLiveFeedValue(s *Session, id string, value json.RawMessage, rev int64, at string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.liveTxLocked()
	err := tx.stageFeedValue(id, value, rev, at)
	tx.commitLocked()
	return err
}

// SetLiveStateReadHook installs the seam the revision read calls after one
// look has taken the revision and the channel, and before the look whose pair
// it returns, and returns a function that removes it.
func SetLiveStateReadHook(s *Session, fn func()) func() { return s.events.setReadHook(fn) }

// SetLiveStateCommitHook installs the seam the bus calls with each committed
// revision before it wakes the waiters, and returns a function that removes it.
// The hook runs under the bus's lock and must not read the session.
func SetLiveStateCommitHook(s *Session, fn func(*LiveState)) func() {
	return s.events.setCommitHook(fn)
}

// SetLiveEventHook installs the seam the bus calls with each emitted event, in
// the emitting goroutine and after the bus's lock is released, and returns a
// function that removes it. The hook runs while the caller may hold the
// session's lock, so it must not take it; reading the live state is safe.
func SetLiveEventHook(s *Session, fn func(Event)) func() {
	b := s.events
	b.mu.Lock()
	previous := b.afterLiveEvent
	b.afterLiveEvent = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.afterLiveEvent = previous
		b.mu.Unlock()
	}
}

// SetDeliveredSeam installs the seam a delivery holds at once its message
// is in the view and its event is published, and returns a function that
// removes it.
func SetDeliveredSeam(s *Session, seam func()) func() { return s.setDeliveredSeam(seam) }

// SetFeedUnsubscribeSeam installs the seam a feed cancellation holds at.
// The seam runs after the unsubscribe decision and before the record write
// is registered. The returned function removes it.
func SetFeedUnsubscribeSeam(s *Session, seam func()) func() {
	return s.setFeedUnsubscribeSeam(seam)
}

// SetFeedUnsubscribeDoneSeam installs the seam a feed cancellation holds at
// once its successful unsubscribe completion is applied to the incarnation.
// The returned function removes it.
func SetFeedUnsubscribeDoneSeam(s *Session, seam func()) func() {
	return s.setFeedUnsubscribeDoneSeam(seam)
}

// SetFeedSubscribeWaitSeam installs the seam a subscription holds at after
// it awaited a stopping incarnation's supervisor. The returned function
// removes it.
func SetFeedSubscribeWaitSeam(s *Session, seam func()) func() {
	return s.setFeedSubscribeWaitSeam(seam)
}

// SetNowForTest overrides the session clock in external package tests.
func SetNowForTest(s *Session, fn func() time.Time) {
	s.nowFn = fn
}

// TimerFeedForTest returns the core's timer feed with the clock and the
// wait a test hands in, so a tick does not need a sleep.
func TimerFeedForTest(now func() time.Time, after func(time.Duration) (<-chan time.Time, func())) FeedSpec {
	return timerFeed(now, after)
}

// WithConstructionBarrier installs the seam called at the end of construction,
// after the baseline is published and before activation begins.
func WithConstructionBarrier(fn func(*Session)) Option {
	return func(opts *Options) {
		opts.constructionBarrier = fn
	}
}

// LogDispatcherStopped returns the channel closed when the session's log
// dispatcher goroutine exits, or nil when the session has no logger.
func LogDispatcherStopped(s *Session) <-chan struct{} {
	if s.logs == nil {
		return nil
	}
	return s.logs.done
}

// QueuedInputIDs returns the input IDs currently waiting in the session's
// steer and follow-up queues.
func QueuedInputIDs(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.steerQueue)+len(s.followUpQueue))
	for _, in := range s.steerQueue {
		ids = append(ids, in.id)
	}
	for _, in := range s.followUpQueue {
		ids = append(ids, in.id)
	}
	return ids
}

// ResumeAtTheReset has the session continue the moment a limit resets, with no
// slack and no spread.
func ResumeAtTheReset(s *Session) {
	s.limitResumeDelay = func() time.Duration { return 0 }
}

// WaitFeedSupervisorForTest blocks until a feed's supervisor has returned.
func (s *Session) WaitFeedSupervisorForTest(id string) {
	s.mu.Lock()
	done := s.feeds[id].done
	s.mu.Unlock()
	<-done
}
