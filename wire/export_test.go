package wire

// HintHooks carries optional test-only callbacks invoked by the output queue
// outside its lock when hints are queued, refused, or evicted.
type HintHooks struct {
	OnHintQueued  func()
	OnHintRefused func()
	OnHintEvicted func()
}

// ServeWithHintHooks runs Serve with test hooks attached to the output queue.
func ServeWithHintHooks(opts Options, hooks HintHooks) error {
	s := newServer(opts)
	s.out.onHintQueued = hooks.OnHintQueued
	s.out.onHintRefused = hooks.OnHintRefused
	s.out.onHintEvicted = hooks.OnHintEvicted
	return s.runStream()
}
