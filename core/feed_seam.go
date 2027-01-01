package core

// feedUnsubscribeSeamFunc is the seam a feed cancellation holds at once the
// unsubscribe is decided and before its record write is registered.
//
// The seam is called after the decision's critical section released the
// session's lock, so a test can interleave a duplicate cancellation and a
// re-subscription between the decision and the record write's gate.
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
