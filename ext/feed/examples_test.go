package feed_test

import (
	"slices"
	"testing"

	"github.com/sdougbrown/poo/ext/feed"
)

// TestTheAvenorStatusExampleLoadsAsAViewFeed covers the shipped manifest
// example: installed in the user feed directory, it loads as a view state
// feed with no warning, so a key the view-feed rules refuse fails here.
func TestTheAvenorStatusExampleLoadsAsAViewFeed(t *testing.T) {
	const dir = "../../_examples/feeds"
	set, warnings, err := feed.LoadFrom([]string{dir}, dir)
	if err != nil {
		t.Fatalf("the example does not load: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("the example loads with warnings %v", warnings)
	}
	specs := set.Specs()
	if len(specs) != 1 || specs[0].Name != "avenor-status" {
		t.Fatalf("the example loads %+v, want the avenor-status feed alone", specs)
	}
	if spec := specs[0]; spec.Kind != "state" || !slices.Equal(spec.Target, []string{"view"}) {
		t.Errorf("avenor-status loads as kind %q, target %v, want a state feed for the view", spec.Kind, spec.Target)
	}
}
