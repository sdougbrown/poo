package core_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestPreviewToolsIncludesOptionalFeedSubscription(t *testing.T) {
	_, specs, err := core.PreviewTools(core.Options{Feeds: []core.FeedSpec{{Name: "alerts", Optional: true}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range specs {
		if spec.Name == core.FeedsToolName && strings.Contains(string(spec.Schema), `"subscribe"`) {
			return
		}
	}
	t.Fatal("optional feed missing subscribe action")
}
