package core

// feedUnsubscribeSeamFunc is the seam a feed cancellation holds at once the
// unsubscribe is decided and before its record write is registered.
//
// The seam is called after the decision released the session's lock. A
// test can then interleave a duplicate cancellation and a re-subscription
// between the decision and the record write's gate.
//
// The seam runs on the cancelling goroutine, and the cancellation waits for
// it to return.
type feedUnsubscribeSeamFunc func()

// setFeedUnsubscribeSeam installs the seam a feed cancellation holds at,
// and returns a function that removes it.
//
// A session without one never calls anything, so the core's own path does
// not change.
func (s *Session) setFeedUnsubscribeSeam(seam feedUnsubscribeSeamFunc) func() {
	s.mu.Lock()
	prev := s.feedUnsubscribeSeam
	s.feedUnsubscribeSeam = seam
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.feedUnsubscribeSeam = prev
	}
}

// feedUnsubscribeSeamHook runs the session's unsubscribe seam, if it has
// one.
//
// The caller must not hold the session's lock: the seam is where a test
// acts on the session before the unsubscribe write is registered.
func (s *Session) feedUnsubscribeSeamHook() {
	s.mu.Lock()
	seam := s.feedUnsubscribeSeam
	s.mu.Unlock()
	if seam != nil {
		seam()
	}
}

// feedUnsubscribeDoneSeamFunc is the seam a feed cancellation holds at once
// its successful unsubscribe completion is applied to the incarnation.
//
// The seam runs after the completion is published and the session's lock
// is released, so a test can race a subscription against the finished
// cancellation. The cancellation waits for the seam to return.
type feedUnsubscribeDoneSeamFunc func()

// setFeedUnsubscribeDoneSeam installs the seam a feed cancellation holds at
// once its successful unsubscribe completion is applied, and returns a
// function that removes it.
//
// A session without one never calls anything, so the core's own path does
// not change.
func (s *Session) setFeedUnsubscribeDoneSeam(seam feedUnsubscribeDoneSeamFunc) func() {
	s.mu.Lock()
	prev := s.feedUnsubscribeDoneSeam
	s.feedUnsubscribeDoneSeam = seam
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.feedUnsubscribeDoneSeam = prev
	}
}

// feedUnsubscribeDoneSeamHook runs the session's unsubscribe-completion
// seam, if it has one.
//
// The caller must not hold the session's lock: the seam is where a test
// races a subscription against the completed cancellation.
func (s *Session) feedUnsubscribeDoneSeamHook() {
	s.mu.Lock()
	seam := s.feedUnsubscribeDoneSeam
	s.mu.Unlock()
	if seam != nil {
		seam()
	}
}

// feedSubscribeWaitSeamFunc is the seam a subscription holds at after it
// awaited a stopping incarnation's supervisor and before it retries.
//
// The seam runs on the subscribing goroutine, without the session's lock,
// and the subscription waits for it to return.
type feedSubscribeWaitSeamFunc func()

// setFeedSubscribeWaitSeam installs the seam a subscription holds at after
// awaiting a stopping incarnation's supervisor, and returns a function
// that removes it.
//
// A session without one never calls anything, so the core's own path does
// not change.
func (s *Session) setFeedSubscribeWaitSeam(seam feedSubscribeWaitSeamFunc) func() {
	s.mu.Lock()
	prev := s.feedSubscribeWaitSeam
	s.feedSubscribeWaitSeam = seam
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.feedSubscribeWaitSeam = prev
	}
}

// feedSubscribeWaitSeamHook runs the session's subscription-wait seam, if
// it has one.
//
// The caller must not hold the session's lock. The seam is where a test
// acts on the session between a stopping incarnation's exit and the
// subscription's retry.
func (s *Session) feedSubscribeWaitSeamHook() {
	s.mu.Lock()
	seam := s.feedSubscribeWaitSeam
	s.mu.Unlock()
	if seam != nil {
		seam()
	}
}
