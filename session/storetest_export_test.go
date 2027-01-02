package session

// ObserveLeaseRenewal drives the file store's open lease authority
// through one renewal.
//
// It is the test-only control the store contract suite in this package's
// external tests uses to make a fenced store observe its taken-over
// lease. A file store learns of a takeover from its own renewal.
func ObserveLeaseRenewal(store *FileStore) {
	store.mu.Lock()
	open := store.open
	store.mu.Unlock()
	if open == nil {
		return
	}
	owner, ok := open.owner.(*LeaseAuthority)
	if !ok {
		return
	}
	owner.heartbeatTick()
}
