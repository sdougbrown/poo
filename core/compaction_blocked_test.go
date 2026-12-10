package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/compact/mine"
	"github.com/sdougbrown/poo/ext/compact/summary"
)

// A session whose view already exceeds its window cannot wait for a
// turn: the ratio trigger needs a request behind it, and the budget
// check would settle the run first. The gate gives the strategy one
// forced compaction there instead.

// TestARestoredSessionOverItsWindowSummarizesFirst covers the same run
// under the summary strategy: the restored view is over the window on
// the first gate pass, the strategy summarizes, and the run carries on
// instead of settling.
func TestARestoredSessionOverItsWindowSummarizesFirst(t *testing.T) {
	big := strings.Repeat("x", 40000)
	original := scripted([]fakeResponse{
		{text: big, calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)}}},
		{text: big, calls: []core.ToolCall{{CallID: "c2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	runSession(t, newTestSession(t, testOptions(t, original, &echoTool{}, sink)), "hello")

	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	for _, rec := range records {
		if created, ok := rec.(*core.SessionCreatedRecord); ok {
			created.ContextLimit = 20000
			created.Roles.Chat.ContextLimit = 20000
		}
	}

	// The summary pass reads the transcript and answers with the
	// digest; the run's own request follows.
	restoredTransport := scripted([]fakeResponse{
		{text: "the conversation: the user said hello and the task echoed one, then two"},
		{text: "the final answer"},
	})
	restoredSink := &recordingSink{}
	restoredOpts := restoreOptions(t, restoredTransport, restoredSink)
	restoredOpts.Model.ContextLimit = 20000
	restoredOpts.Compactor = summary.New(summary.Options{KeepRecentTokens: 1})

	restored, _, err := core.Restore(restoredOpts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { restored.Close() })

	res := runSession(t, restored, "carry on")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
	var compaction *core.CompactionRecord
	for _, rec := range restoredSink.allRecords() {
		if cr, ok := rec.(*core.CompactionRecord); ok {
			compaction = cr
		}
	}
	if compaction == nil {
		t.Fatal("the run holds no compaction")
	}

	last := restoredTransport.Requests()
	if len(last) == 0 {
		t.Fatal("the transport holds no requests")
	}
	var sent strings.Builder
	for _, m := range last[len(last)-1].Messages {
		sent.WriteString(m.Text())
		sent.WriteString("\n")
	}
	if !strings.Contains(sent.String(), "the conversation:") {
		t.Errorf("the request is %q, want the digest in it", sent.String())
	}
	if strings.Contains(sent.String(), big) {
		t.Errorf("the request is %q, want the summarized view out of it", sent.String())
	}
}

// TestARestoredSessionOverItsWindowCompactsFirst covers that run: the
// restored view is over the window on the first gate pass, the strategy
// reconstructs, and the run carries on instead of settling.
func TestARestoredSessionOverItsWindowCompactsFirst(t *testing.T) {
	// The original session runs three turns of a view the restored
	// session's window cannot hold.
	big := strings.Repeat("x", 40000)
	original := scripted([]fakeResponse{
		{text: big, calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)}}},
		{text: big, calls: []core.ToolCall{{CallID: "c2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	runSession(t, newTestSession(t, testOptions(t, original, &echoTool{}, sink)), "hello")

	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	// The restored session runs under a window the view exceeds: the
	// header's limits are the ones a restore resurrects, so they carry
	// the smaller window.
	for _, rec := range records {
		if created, ok := rec.(*core.SessionCreatedRecord); ok {
			created.ContextLimit = 20000
			created.Roles.Chat.ContextLimit = 20000
		}
	}

	// The first gate pass has no request to fork, so the pointer pass
	// reports its failure and the mining request reads the transcript
	// alone.
	restoredTransport := scripted([]fakeResponse{
		{text: "## Goal\nfinish the task"},
		{text: "the final answer"},
	})
	restoredSink := &recordingSink{}
	restoredOpts := restoreOptions(t, restoredTransport, restoredSink)
	restoredOpts.Model.ContextLimit = 20000
	restoredOpts.Compactor = mine.New(mine.Options{KeepRecentTokens: 1})

	restored, _, err := core.Restore(restoredOpts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { restored.Close() })

	res := runSession(t, restored, "carry on")
	kinds := map[string]int{}
	for _, rec := range restoredSink.allRecords() {
		kinds[rec.Meta().Record]++
	}
	t.Logf("restored sink records: %v, settle %q source %q text %q", kinds, res.Reason, res.Detail.Source, res.Detail.Text)
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}

	// The compaction replaced the first two turns and kept the last one
	// verbatim; the pointer pass's failure is on the record.
	var compaction *core.CompactionRecord
	for _, rec := range restoredSink.allRecords() {
		if cr, ok := rec.(*core.CompactionRecord); ok {
			compaction = cr
		}
	}
	if compaction == nil {
		t.Fatal("the run holds no compaction")
	}
	if compaction.Cut.First != 1 || compaction.Cut.Last != 2 {
		t.Errorf("the compaction's cut is %v, want the turns 1 to 2", compaction.Cut)
	}
	if compaction.Compaction.Side == nil || compaction.Compaction.Side.Fork == nil ||
		!strings.Contains(compaction.Compaction.Side.Fork.Error, "no request to fork") {
		t.Errorf("the compaction's side is %+v, want the fork's failure on it", compaction.Compaction.Side)
	}

	// The run's last request carries the reconstruction and the kept
	// turn, and none of the replaced view.
	last := restoredTransport.Requests()
	if len(last) == 0 {
		t.Fatal("the transport holds no requests")
	}
	var sent strings.Builder
	for _, m := range last[len(last)-1].Messages {
		sent.WriteString(m.Text())
		sent.WriteString("\n")
	}
	if !strings.Contains(sent.String(), "finish the task") {
		t.Errorf("the request is %q, want the reconstruction in it", sent.String())
	}
	if strings.Contains(sent.String(), big) {
		t.Errorf("the request is %q, want the replaced view out of it", sent.String())
	}
}
