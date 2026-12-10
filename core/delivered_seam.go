package core

// deliveredSeamFunc is the seam a delivery holds at once its message is
// in the view and its event is published.
//
// The seam is called after the delivery's finish step returned, so the
// session's lock is released and the delivery's claim is gone: the run
// settles with the delivery still in flight, which is the interleaving a
// test of the published order pins.
//
// The seam runs on the delivering goroutine, so a delivery that waits
// there keeps its message and its event, and nothing else.
type deliveredSeamFunc func()

// setDeliveredSeam installs the seam a delivery holds at, and returns a
// function that removes it.
//
// A session without one never calls anything, so the core's own path
// does not change.
func (s *Session) setDeliveredSeam(seam deliveredSeamFunc) func() {
	s.mu.Lock()
	prev := s.deliveredSeam
	s.deliveredSeam = seam
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.deliveredSeam = prev
	}
}

// deliveredSeamHook runs the session's delivery seam, if it has one.
//
// The caller must not hold the session's lock: the seam is where a test
// lets the run settle while the delivery has not returned yet.
func (s *Session) deliveredSeamHook() {
	s.mu.Lock()
	seam := s.deliveredSeam
	s.mu.Unlock()
	if seam != nil {
		seam()
	}
}
