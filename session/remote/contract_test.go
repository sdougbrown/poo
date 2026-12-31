package remote

import (
	"net/http"
	"testing"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
	"github.com/sdougbrown/poo/session/storetest"
)

// TestTheStoreContractHoldsAgainstTheRemoteStore runs the shared store
// contract against the remote store over an in-process HTTP service
// backed by the SQLite service.
func TestTheStoreContractHoldsAgainstTheRemoteStore(t *testing.T) {
	storetest.RunContract(t, remoteContractFactory{})
}

// remoteContractFactory starts each contract subtest's in-process
// service.
type remoteContractFactory struct{}

// Fresh starts a service over a fresh database and returns a medium for
// it.
func (remoteContractFactory) Fresh(t *testing.T) storetest.Medium {
	t.Helper()
	clock := newTestClock()
	return &remoteContractMedium{
		clock:     clock,
		service:   newTestService(t, clock),
		transport: newFaultTransport(),
	}
}

// remoteContractMedium is one subtest's service, clock and request log.
type remoteContractMedium struct {
	clock     *testClock
	service   *testService
	transport *faultTransport
}

// Now returns the shared clock's time.
func (m *remoteContractMedium) Now() time.Time { return m.clock.Now() }

// Advance moves the shared clock forward.
func (m *remoteContractMedium) Advance(d time.Duration) { m.clock.Advance(d) }

// Open builds a remote client over the service with the contract lease
// options and zero retry delay.
func (m *remoteContractMedium) Open(t *testing.T, ownerID string, opts ...storetest.StoreOptions) session.Store {
	t.Helper()
	var cfg storetest.StoreOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	return openStore(t, m.service.url, m.clock,
		WithClock(m.clock.Now),
		WithBuild(cfg.Build),
		WithSettingsHash(cfg.SettingsHash),
		WithHTTPClient(&http.Client{Transport: m.transport}),
		WithLeaseOptions(session.LeaseOptions{
			TTL:               storetest.LeaseTTL,
			HeartbeatInterval: storetest.HeartbeatInterval,
			OwnerID:           ownerID,
			Now:               m.clock.Now,
		}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
	)
}

// ObserveLoss waits for the fenced store's lease-loss notification and
// proves it arrived without a renewal request: the remote client refuses
// a stale token immediately rather than waiting for a heartbeat tick.
func (m *remoteContractMedium) ObserveLoss(t *testing.T, store session.Store) {
	t.Helper()
	if n := m.transport.CountSuffix(remotewire.RenewSuffix); n != 0 {
		t.Fatalf("the fenced owner sent %d lease renewals, want none: the stale token is refused without a prior renewal", n)
	}
	s, ok := store.(*Store)
	if !ok {
		t.Fatalf("the remote factory opened %T, want *remote.Store", store)
	}
	lost := s.LeaseLost()
	if lost == nil {
		t.Fatal("the store has no open session lease")
	}
	waitClosed(t, lost, "the fenced owner's lease loss")
}

// ImmediateStaleRejection reports that the stale owner's write is
// refused without first observing its loss through a renewal.
func (m *remoteContractMedium) ImmediateStaleRejection() bool { return true }
