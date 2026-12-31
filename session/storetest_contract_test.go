package session_test

import (
	"testing"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/storetest"
)

// TestTheStoreContractHoldsAgainstTheFileStore runs the shared store
// contract against the file store.
func TestTheStoreContractHoldsAgainstTheFileStore(t *testing.T) {
	storetest.RunContract(t, fileContractFactory{})
}

// fileContractFactory opens each contract subtest's session directory.
type fileContractFactory struct{}

// Fresh returns a medium over a fresh directory with its own clock.
func (fileContractFactory) Fresh(t *testing.T) storetest.Medium {
	t.Helper()
	return &fileContractMedium{
		dir:   t.TempDir(),
		clock: storetest.NewClock(),
	}
}

// fileContractMedium is one subtest's directory and shared clock.
type fileContractMedium struct {
	dir   string
	clock *storetest.Clock
}

// Now returns the shared clock's time.
func (m *fileContractMedium) Now() time.Time { return m.clock.Now() }

// Advance moves the shared clock forward.
func (m *fileContractMedium) Advance(d time.Duration) { m.clock.Advance(d) }

// Open opens a store over the directory with the contract lease options,
// so the session is owned by a lease rather than the default flock.
func (m *fileContractMedium) Open(t *testing.T, ownerID string, opts ...storetest.StoreOptions) session.Store {
	t.Helper()
	var cfg storetest.StoreOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	store, err := session.NewStore(m.dir,
		session.WithClock(m.clock.Now),
		session.WithBuild(cfg.Build),
		session.WithSettingsHash(cfg.SettingsHash),
		session.WithLeaseOptions(session.LeaseOptions{
			TTL:               storetest.LeaseTTL,
			HeartbeatInterval: storetest.HeartbeatInterval,
			OwnerID:           ownerID,
			Now:               m.clock.Now,
		}))
	if err != nil {
		t.Fatalf("opening the file store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// ObserveLoss renews the fenced store's lease once and waits for its
// loss notification: the file store's lease is checked by the renewal,
// so the renewal is what marks the takeover.
func (m *fileContractMedium) ObserveLoss(t *testing.T, store session.Store) {
	t.Helper()
	s, ok := store.(*session.FileStore)
	if !ok {
		t.Fatalf("the file factory opened %T, want *session.FileStore", store)
	}
	session.ObserveLeaseRenewal(s)
	lost := s.LeaseLost()
	if lost == nil {
		t.Fatal("the store has no open session lease")
	}
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the fenced owner's lease loss")
	}
}

// ImmediateStaleRejection reports that the store needs ObserveLoss's
// renewal before its fenced-write assertions.
func (m *fileContractMedium) ImmediateStaleRejection() bool { return false }
