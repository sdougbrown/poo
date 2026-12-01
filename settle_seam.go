package poo

// SettleSeam is the seam a settled run's finalization holds at.
//
// The seam is called once the run's end is committed, its events
// published and the session's lock released, and the finalization waits
// for it to return. A consumer that tests the settle order holds it to
// check what the published event promised while the finalization is still
// in flight.
//
// The seam runs on the finalization's goroutine, and a run that settles
// while the seam blocks waits for it.
type SettleSeam func()

// SetSettleSeam installs the seam a settled run's finalization holds at,
// and returns a function that removes it.
//
// A session without one never calls anything, so the core's own path does
// not change.
func (s *Session) SetSettleSeam(seam SettleSeam) func() {
	s.mu.Lock()
	prev := s.settleSeam
	s.settleSeam = seam
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.settleSeam = prev
	}
}

// settleSeamHook runs the session's settle seam, if it has one.
//
// The caller must not hold the session's lock: the seam is where a
// consumer acts on the session while the finalization is still in flight.
func (s *Session) settleSeamHook() {
	s.mu.Lock()
	seam := s.settleSeam
	s.mu.Unlock()
	if seam != nil {
		seam()
	}
}
