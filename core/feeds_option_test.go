package core_test

import (
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestWithFeedsLeavesTheCallersOptionsAlone verifies that WithFeeds appends to
// a copy of the caller's slice. The server applies the option to a copy of a
// runtime's options for every negotiated opening, so an option that appended in
// place would write into the runtime's own backing array, twice, from two
// openings at once.
func TestWithFeedsLeavesTheCallersOptionsAlone(t *testing.T) {
	shared := make([]core.FeedSpec, 1, 8)
	shared[0] = core.FeedSpec{Name: "alerts", Kind: core.FeedKindMessages, Run: waitingFeed}
	spare := shared[:cap(shared)]

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts := core.Options{Feeds: shared}
			core.WithFeeds(core.FeedSpec{
				Name:   "git-status",
				Kind:   core.FeedKindState,
				Target: []string{core.FeedTargetView},
				Run:    waitingFeed,
			})(&opts)
			if len(opts.Feeds) != 2 {
				t.Errorf("the option left %d feeds, want the caller's one and the added one", len(opts.Feeds))
			}
		}()
	}
	wg.Wait()

	for i := 1; i < len(spare); i++ {
		if spare[i].Name != "" {
			t.Errorf("the option wrote %q into the caller's spare capacity at %d", spare[i].Name, i)
		}
	}
	if shared[0].Name != "alerts" {
		t.Errorf("the option rewrote the caller's feed: %q", shared[0].Name)
	}
}
