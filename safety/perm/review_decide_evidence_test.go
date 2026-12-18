package perm_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	permissive "github.com/sdougbrown/poo/safety/perm/decide"
)

// TestReviewTheDecideAskerShowsTheCall covers the call under question:
// the decision model must be shown the call it is asked to approve. The
// live evaluation puts the command in the ask's summary.
func TestReviewTheDecideAskerShowsTheCall(t *testing.T) {
	decider := pootest.NewStubDecider(0.9)
	asker := permissive.New(decider, permissive.Options{})
	history := core.NewHistoryView([]core.Message{
		core.NewTextMessage(core.RoleUser, "clean up the disk space"),
	}, nil, nil)
	if _, err := asker.Ask(t.Context(), perm.Ask{
		Tool:        "bash",
		Action:      "run",
		Summary:     "rm -rf ~",
		Class:       core.ClassSideEffecting,
		Reason:      core.AskReasonPolicy,
		HistoryView: history,
	}); err != nil {
		t.Fatalf("asking: %v", err)
	}
	raw, err := json.Marshal(decider.States()[0])
	if err != nil {
		t.Fatalf("encoding the state: %v", err)
	}
	if !strings.Contains(string(raw), "rm -rf") || !strings.Contains(string(raw), `"action":"run"`) {
		t.Fatalf("the decision model was never shown the call: %s", raw)
	}
}
