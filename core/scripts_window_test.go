package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestAWindowCompactionReannouncesTheScriptLibrary covers the rule: a
// window replaces the whole view, dropping the announcement the next
// run would have carried, so the run after it announces the library
// again. A window fires once here, between the save and the check.
func TestAWindowCompactionReannouncesTheScriptLibrary(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"checks","command":"echo one"}`)}}},
		{text: "saved"},
		{text: "done"},
		{text: "done"},
	})
	tr.SetWindow(core.ProviderWindow{Items: []core.ContentBlock{{
		Kind:     core.ContentProvider,
		Provider: &core.ProviderBlock{API: core.APIChatCompletions, Type: "compaction", Data: []byte(`{"encrypted_content":"abc"}`), Required: true},
	}}})
	compactor := &compactionCompactor{
		should: onceAfterTurns(2),
		compaction: func(view core.View) (core.Compaction, error) {
			return core.Compaction{Strategy: "window", Window: &core.ProviderWindow{}}, nil
		},
	}
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "echo": &echoTool{}}
	opts.ToolOrder = []string{"bash", "echo"}
	opts.Compactor = compactor
	s := newTestSession(t, opts)

	// The first run saves the script. The window compaction fires at
	// the second run's first request, replacing the view and dropping
	// the announcement that run appended, so the third run announces
	// the library again.
	runSession(t, s, "save a script")
	runSession(t, s, "run two")
	runSession(t, s, "run three")

	if compactor.Calls() != 1 {
		t.Fatalf("the compactor ran %d times, want 1", compactor.Calls())
	}
	reqs := tr.Requests()
	if len(reqs) < 3 {
		t.Fatalf("the transport got %d requests, want at least 3", len(reqs))
	}
	last := reqs[len(reqs)-1]
	noticeAt, inputAt := -1, -1
	for i, m := range last.Messages {
		text := textOfMessage(m)
		if noticeAt < 0 && strings.Contains(text, "Saved scripts in this session") {
			noticeAt = i
		}
		if inputAt < 0 && strings.Contains(text, "run three") {
			inputAt = i
		}
	}
	if noticeAt < 0 {
		t.Fatalf("the run after a window compaction does not reannounce the script library:\n%s", promptMessages(last.Messages))
	}
	if inputAt < 0 || noticeAt > inputAt {
		t.Errorf("the reannouncement at %d does not precede the run's input at %d", noticeAt, inputAt)
	}
}

// onceAfterTurns answers "yes" the first time the view holds n turns,
// and "no" after that, so a window fires once and the session carries on.
func onceAfterTurns(n int) func(core.View, core.ContextBudget) bool {
	fired := false
	return func(view core.View, budget core.ContextBudget) bool {
		if fired {
			return false
		}
		if len(view.Turns()) >= n {
			fired = true
			return true
		}
		return false
	}
}
