package sqlite

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/storetest"
)

// TestTheStoreContractHoldsAgainstTheSQLiteStore runs the shared store
// contract against the SQLite store.
func TestTheStoreContractHoldsAgainstTheSQLiteStore(t *testing.T) {
	storetest.RunContract(t, sqliteContractFactory{})
}

// sqliteContractFactory opens each contract subtest's database.
type sqliteContractFactory struct{}

// Fresh returns a medium over a fresh database with its own clock.
func (sqliteContractFactory) Fresh(t *testing.T) storetest.Medium {
	t.Helper()
	return &sqliteContractMedium{
		path:  filepath.Join(t.TempDir(), "contract.db"),
		clock: storetest.NewClock(),
	}
}

// sqliteContractMedium is one subtest's database and shared clock.
type sqliteContractMedium struct {
	path  string
	clock *storetest.Clock
}

// Now returns the shared clock's time.
func (m *sqliteContractMedium) Now() time.Time { return m.clock.Now() }

// Advance moves the shared clock forward.
func (m *sqliteContractMedium) Advance(d time.Duration) { m.clock.Advance(d) }

// Open opens a store over the medium with the contract lease options.
func (m *sqliteContractMedium) Open(t *testing.T, ownerID string, opts ...storetest.StoreOptions) session.Store {
	t.Helper()
	var cfg storetest.StoreOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	store, err := New(m.path,
		WithClock(m.clock.Now),
		WithBuild(cfg.Build),
		WithSettingsHash(cfg.SettingsHash),
		WithLeaseOptions(LeaseOptions{
			TTL:               storetest.LeaseTTL,
			HeartbeatInterval: storetest.HeartbeatInterval,
			OwnerID:           ownerID,
			Now:               m.clock.Now,
		}))
	if err != nil {
		t.Fatalf("opening the sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// ObserveLoss renews the fenced store's lease once and waits for its
// loss notification: the lease is checked by the renewal, so the renewal
// is what marks the takeover.
func (m *sqliteContractMedium) ObserveLoss(t *testing.T, store session.Store) {
	t.Helper()
	s, ok := store.(*Store)
	if !ok {
		t.Fatalf("the sqlite factory opened %T, want *sqlite.Store", store)
	}
	s.mu.Lock()
	open := s.open
	s.mu.Unlock()
	if open == nil {
		t.Fatal("the store has no open session")
	}
	open.owner.heartbeatTick()
	select {
	case <-s.LeaseLost():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the fenced owner's lease loss")
	}
}

// ImmediateStaleRejection reports that the store needs ObserveLoss's
// renewal before its fenced-write assertions.
func (m *sqliteContractMedium) ImmediateStaleRejection() bool { return false }
