package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/history"
)

// The retained history: the read side of the projection, which serves
// the turns the store holds even after a compaction replaced them.

// readSink is a test sink that also reads its records back, so the
// session hands the tools the history the records hold.
type readSink struct {
	*pootest.Sink
}

// Records returns the sink's records.
func (r readSink) ReadRecords(context.Context) ([]core.Record, error) {
	return r.Sink.Records(), nil
}

// msg is a recorded message in one run's turn.
func msg(runID string, turn int, role core.Role, text string) *core.MessageRecord {
	return &core.MessageRecord{
		RecordMeta: core.NewRecordMeta("message"),
		RunID:      runID,
		Turn:       turn,
		Role:       role,
		Content:    []core.ContentBlock{{Kind: core.ContentText, Text: text}},
	}
}

// result is a recorded tool result in one run's turn.
func result(runID string, turn int, handle, text string) *core.ToolResultRecord {
	return &core.ToolResultRecord{
		RecordMeta: core.NewRecordMeta("tool_result"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		Text:       text,
	}
}

// TestTheHistoryServesTheTurnsTheRecordsRetain covers the numbering
// and the text: the turns are the session's own numbers, and the text
// is what was said. The compaction guarantee - a compaction record is
// a line, never a cut - is TestARetainedHistoryKeepsTheCutTurns.
func TestTheHistoryServesTheTurnsTheRecordsRetain(t *testing.T) {
	records := []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run_started"), RunID: "r1"},
		msg("r1", 1, core.RoleUser, "do the thing"),
		msg("r1", 1, core.RoleAssistant, "reading the file"),
		&core.ToolCallRecord{RecordMeta: core.NewRecordMeta("tool_call"), RunID: "r1", Turn: 1, Handle: "r1", Tool: "read"},
		result("r1", 1, "r1", "package main\n\nfunc main() {}"),
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run_settled"), RunID: "r1", Turns: 1},
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run_started"), RunID: "r2"},
		msg("r2", 1, core.RoleAssistant, "the answer"),
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run_settled"), RunID: "r2", Turns: 1},
	}
	h := core.NewHistory(records)

	turns, err := h.Turns(context.Background())
	if err != nil {
		t.Fatalf("reading the turns: %v", err)
	}
	if len(turns) != 2 || turns[0] != 1 || turns[1] != 2 {
		t.Fatalf("the history holds the turns %v, want 1 and 2", turns)
	}

	text, err := h.Turn(context.Background(), 1)
	if err != nil {
		t.Fatalf("reading turn 1: %v", err)
	}
	for _, want := range []string{"[user] do the thing", "[assistant] reading the file", "[call r1 read]", "[result r1] package main", "func main() {}"} {
		if !strings.Contains(text, want) {
			t.Errorf("turn 1 is %q, want it to carry %q", text, want)
		}
	}

	// The second run's turns continue the session's numbering.
	text, err = h.Turn(context.Background(), 2)
	if err != nil {
		t.Fatalf("reading turn 2: %v", err)
	}
	for _, want := range []string{"[assistant] the answer"} {
		if !strings.Contains(text, want) {
			t.Errorf("turn 2 is %q, want it to carry %q", text, want)
		}
	}

	// A turn the session never had is empty.
	if text, _ := h.Turn(context.Background(), 9); text != "" {
		t.Errorf("turn 9 is %q, want empty", text)
	}
}

// TestAHistoryReaderFailureReachesTheTool covers the seam's failure
// contract: a read that fails is the tool call's failure, not an empty
// history the model would read as "nothing happened".
func TestAHistoryReaderFailureReachesTheTool(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Text: "TURN-ONE", Calls: []pootest.Call{{Name: "history", Arguments: json.RawMessage(`{"pattern":"TURN"}`)}}},
		pootest.Turn{Text: "the final answer"},
	)
	sink := pootest.NewSink()
	s, err := core.New(core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"history": history.New()},
		ToolOrder:    []string{"history"},
		Sink:         &failingSink{err: errors.New("the store is closed")},
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 20000},
		SystemPrompt: "the system prompt",
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	for _, rec := range sink.Records() {
		if result, ok := rec.(*core.ToolResultRecord); ok && result.Tool == "history" {
			if !strings.Contains(result.Text, "the store is closed") {
				t.Errorf("the tool result is %q, want the reader's failure in it", result.Text)
			}
		}
	}
}

// TestTheHistorySearchCoversTheRetainedLines covers the search: it
// matches the retained lines with a regular expression, and names the
// turn each match belongs to.
func TestTheHistorySearchCoversTheRetainedLines(t *testing.T) {
	records := []core.Record{
		msg("r1", 1, core.RoleUser, "fix the panic in main.go"),
		result("r1", 1, "r1", "the stack trace names resolve()"),
		msg("r1", 2, core.RoleAssistant, "the panic is fixed"),
	}
	matches, err := core.NewHistory(records).Search(context.Background(), "panic|resolve")
	if err != nil {
		t.Fatalf("searching: %v", err)
	}
	if len(matches) != 3 {
		t.Fatalf("the search matched %d lines, want 3", len(matches))
	}
	if matches[0].Turn != 1 || !strings.Contains(matches[0].Text, "main.go") {
		t.Errorf("the first match is %+v, want the turn 1 user line", matches[0])
	}
	if matches[1].Turn != 1 || !strings.Contains(matches[1].Text, "resolve()") {
		t.Errorf("the second match is %+v, want the turn 1 result line", matches[1])
	}
	if matches[2].Turn != 2 || !strings.Contains(matches[2].Text, "panic is fixed") {
		t.Errorf("the third match is %+v, want the turn 2 assistant line", matches[2])
	}
	if _, err := core.NewHistory(records).Search(context.Background(), "("); err == nil {
		t.Error("an invalid pattern was accepted")
	}
}

// TestTheSessionServesItsHistoryToTheTools covers the seam: a session
// whose sink can read its records back hands the tools a history, and
// the history holds what the store retained, compaction included.
func TestTheSessionServesItsHistoryToTheTools(t *testing.T) {
	historyTool := &recordingTool{}
	tr := pootest.NewTransport(
		pootest.Turn{Text: "TURN-ONE " + strings.Repeat("x", 3500), Calls: []pootest.Call{{Name: "probe"}}},
		pootest.Turn{Text: "the final answer"},
	)
	sink := pootest.NewSink()
	s, err := core.New(core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"probe": historyTool},
		ToolOrder:    []string{"probe"},
		Sink:         readSink{Sink: sink},
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 20000},
		SystemPrompt: "the system prompt",
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	if historyTool.env == nil || historyTool.env.History == nil {
		t.Fatal("the tool's environment holds no history, want the sink's read side")
	}
	turns, err := historyTool.env.History.Turns(context.Background())
	if err != nil {
		t.Fatalf("reading the turns: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("the history holds %d turns, want 2", len(turns))
	}
	text, err := historyTool.env.History.Turn(context.Background(), 1)
	if err != nil {
		t.Fatalf("reading the turn: %v", err)
	}
	for _, want := range []string{"TURN-ONE", "[result", "probed"} {
		if !strings.Contains(text, want) {
			t.Errorf("turn 1 is %q, want it to carry %q", text, want)
		}
	}
}

// recordingTool is a tool that keeps the environment it was called
// with, so a test can read the seam the core handed it.
type recordingTool struct {
	env *core.ToolEnv
}

// Spec describes the tool.
func (t *recordingTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "probe",
		Description: "record the environment",
		Schema:      json.RawMessage(`{"type":"object","additionalProperties":false}`),
		Class:       core.ClassReadOnly,
	}
}

// Prepare accepts the call.
func (t *recordingTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	return recordingPrepared{}, nil
}

// Call answers and keeps the environment.
func (t *recordingTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	e := env
	t.env = &e
	return core.ToolResult{Text: "probed"}, nil
}

// recordingPrepared is a prepared probe call.
type recordingPrepared struct{}

// Summary describes the call.
func (p recordingPrepared) Summary() string { return "probe" }

// TestARetainedHistoryKeepsTheCutTurns covers the recovery semantics
// the retention pointer names: a compaction record in the chain removes
// turns from the view, never from the store, so the retained history
// still numbers and holds the turns the compaction cut.
func TestARetainedHistoryKeepsTheCutTurns(t *testing.T) {
	records := []core.Record{
		header("s1"),
		&core.MessageRecord{RecordMeta: core.NewRecordMeta("message"), RunID: "r1", Turn: 1, Role: core.RoleUser,
			Content: core.NewTextMessage(core.RoleUser, "first").Content},
		&core.MessageRecord{RecordMeta: core.NewRecordMeta("message"), RunID: "r1", Turn: 2, Role: core.RoleAssistant,
			Content: core.NewTextMessage(core.RoleAssistant, "second").Content},
		&core.CompactionRecord{RecordMeta: core.NewRecordMeta("compaction"), RunID: "r1",
			Strategy: "mine", Cut: &core.TurnRange{First: 1, Last: 2}},
		&core.MessageRecord{RecordMeta: core.NewRecordMeta("message"), RunID: "r1", Turn: 3, Role: core.RoleAssistant,
			Content: core.NewTextMessage(core.RoleAssistant, "third").Content},
	}
	h := core.NewHistory(records)
	turns, err := h.Turns(context.Background())
	if err != nil {
		t.Fatalf("reading the turns: %v", err)
	}
	if !slices.Equal(turns, []int{1, 2, 3}) {
		t.Errorf("the retained turns are %v, want 1, 2, 3: the compaction cuts the view, never the store", turns)
	}
	text, err := h.Turn(context.Background(), 1)
	if err != nil || text == "" {
		t.Errorf("the cut turn 1 is not recoverable: text %q err %v", text, err)
	}
}

func TestTheRetainedHistoryKeepsThinkingTurns(t *testing.T) {
	records := []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run_started"), RunID: "r1"},
		msg("r1", 1, core.RoleUser, "do the thing"),
		&core.MessageRecord{RecordMeta: core.NewRecordMeta("message"), RunID: "r1", Turn: 2, Role: core.RoleAssistant,
			Content: []core.ContentBlock{{Kind: core.ContentThinking, Text: "pondering the answer"}}},
		&core.MessageRecord{RecordMeta: core.NewRecordMeta("message"), RunID: "r1", Turn: 3, Role: core.RoleAssistant,
			Content: []core.ContentBlock{
				{Kind: core.ContentText, Text: "first part "},
				{Kind: core.ContentThinking, Text: "the reasoning here "},
				{Kind: core.ContentText, Text: "last part"},
			}},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run_settled"), RunID: "r1", Turns: 3},
	}
	h := core.NewHistory(records)

	turns, err := h.Turns(context.Background())
	if err != nil {
		t.Fatalf("reading the turns: %v", err)
	}
	if !slices.Equal(turns, []int{1, 2, 3}) {
		t.Fatalf("the history holds the turns %v, want 1, 2, 3", turns)
	}

	text, err := h.Turn(context.Background(), 2)
	if err != nil {
		t.Fatalf("reading turn 2: %v", err)
	}
	if !strings.Contains(text, "pondering the answer") {
		t.Errorf("turn 2 is %q, want it to carry the reasoning", text)
	}

	text, err = h.Turn(context.Background(), 3)
	if err != nil {
		t.Fatalf("reading turn 3: %v", err)
	}
	if !strings.Contains(text, "first part the reasoning here last part") {
		t.Errorf("turn 3 is %q, want the blocks in their original order", text)
	}

	for _, want := range []struct {
		pattern string
		turn    int
	}{{"pondering", 2}, {"reasoning", 3}} {
		matches, err := h.Search(context.Background(), want.pattern)
		if err != nil {
			t.Fatalf("searching %q: %v", want.pattern, err)
		}
		if len(matches) != 1 || matches[0].Turn != want.turn {
			t.Errorf("searching %q matched %+v, want the turn %d line", want.pattern, matches, want.turn)
		}
	}
}
