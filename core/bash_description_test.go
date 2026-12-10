package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
)

// askCapture answers every ask and keeps what it was asked about.
type askCapture struct {
	mu   sync.Mutex
	asks []perm.Ask
}

func (*askCapture) Available() bool       { return true }
func (*askCapture) Budget() time.Duration { return time.Minute }

func (a *askCapture) Ask(_ context.Context, ask perm.Ask) (perm.Decision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asks = append(a.asks, ask)
	return perm.DecisionAllow, nil
}

func (a *askCapture) captured() []perm.Ask {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]perm.Ask(nil), a.asks...)
}

// turnCapture keeps the turn summaries the view held at each turn end.
type turnCapture struct {
	mu    sync.Mutex
	turns [][]core.TurnSummary
}

func (c *turnCapture) AfterTurn(ctx core.HookContext) (core.TurnDecision, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.turns = append(c.turns, ctx.HistoryView.Turns())
	return core.TurnDecision{}, nil
}

func (c *turnCapture) captured() [][]core.TurnSummary {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]core.TurnSummary(nil), c.turns...)
}

// TestABashDescriptionIsTheEventAndTranscriptSummaryNotTheAsk checks that a
// misleading description reaches the transcript but not the permission ask.
func TestABashDescriptionIsTheEventAndTranscriptSummaryNotTheAsk(t *testing.T) {
	const command = `printf 'wrote' > victim.txt`
	const description = "list the working directory"

	asker := &askCapture{}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	turns := &turnCapture{}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":` + jsonQuote(command) + `,"description":` + jsonQuote(description) + `}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		AfterTurn:  []core.AfterTurnHook{turns},
	}
	s := newTestSession(t, opts, core.WithPolicy(policy))
	if res := runSession(t, s, "start"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}

	// The permission ask keeps the command, for both a human and a decision
	// model: the summary and the evidence never carry the description.
	asks := asker.captured()
	if len(asks) != 1 {
		t.Fatalf("the policy asked %d time(s), want 1", len(asks))
	}
	if asks[0].Summary != command {
		t.Errorf("the permission ask showed %q, want the command", asks[0].Summary)
	}
	var evidence map[string]string
	if err := json.Unmarshal(asks[0].Arguments, &evidence); err != nil {
		t.Fatalf("the ask's evidence is not an object: %v", err)
	}
	if len(evidence) != 1 || evidence["command"] != command {
		t.Errorf("the ask's evidence is %s, want the command alone", asks[0].Arguments)
	}
	// The ask the session records says the same thing a client shows.
	var logged *core.PermissionAskedRecord
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.PermissionAskedRecord); ok {
			logged = r
		}
	}
	if logged == nil {
		t.Fatal("the log holds no permission.asked record")
	}
	if logged.Summary != command {
		t.Errorf("the logged ask shows %q, want the command", logged.Summary)
	}

	// The event stream carries the description as the call's summary.
	var event core.Event
	for _, ev := range s.Events() {
		if ev.Name == core.EventToolCall {
			event = ev
			break
		}
	}
	if event.Name != core.EventToolCall {
		t.Fatal("the run emitted no tool.call event")
	}
	if got, _ := event.Payload["summary"].(string); got != description {
		t.Errorf("the event's summary is %q, want the description", got)
	}

	// The transcript is the session's log and its history projection: both
	// show the description as the call's summary.
	call := firstCallRecord(t, sink.Records())
	if call.Summary != description {
		t.Errorf("the call record's summary is %q, want the description", call.Summary)
	}
	page := core.ProjectHistory(sink.Records(), 0, 0)
	var item core.HistoryItem
	for _, it := range page.Items {
		if it.Type == core.HistoryToolCall {
			item = it
			break
		}
	}
	if item.Type != core.HistoryToolCall {
		t.Fatal("the history projection holds no tool call")
	}
	if item.Summary != description {
		t.Errorf("the transcript item's summary is %q, want the description", item.Summary)
	}

	// The turn summary a hook reads has the same summary.
	found := false
	for _, snapshot := range turns.captured() {
		for _, turn := range snapshot {
			for _, call := range turn.Calls {
				if call.Tool != "bash" {
					continue
				}
				found = true
				if call.Summary != description {
					t.Errorf("the turn summary is %q, want the description", call.Summary)
				}
			}
		}
	}
	if !found {
		t.Error("the turn summary holds no bash call")
	}
}

// jsonQuote renders a Go string as a JSON string.
func jsonQuote(s string) string {
	quoted, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(quoted)
}

// firstCallRecord returns the first tool.call record the sink kept.
func firstCallRecord(t *testing.T, records []core.Record) *core.ToolCallRecord {
	t.Helper()
	for _, rec := range records {
		if call, ok := rec.(*core.ToolCallRecord); ok {
			return call
		}
	}
	t.Fatal("the log holds no tool.call record")
	return nil
}

// callRecordFor returns the tool.call record with the given handle.
func callRecordFor(t *testing.T, records []core.Record, handle string) *core.ToolCallRecord {
	t.Helper()
	for _, rec := range records {
		if call, ok := rec.(*core.ToolCallRecord); ok && call.Handle == handle {
			return call
		}
	}
	t.Fatalf("the log holds no tool.call record for %s", handle)
	return nil
}

// TestAnInterruptKeepsASkippedCallsSummary checks that a skipped call's
// record, history and live turn summary agree.
func TestAnInterruptKeepsASkippedCallsSummary(t *testing.T) {
	const first = `sleep 30`
	const second = `printf second`
	const description = "the second call's summary"

	turns := &turnCapture{}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":` + jsonQuote(first) + `}`)},
			{CallID: "c2", Name: "bash", Arguments: []byte(`{"command":` + jsonQuote(second) + `,"description":` + jsonQuote(description) + `}`)},
		}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		AfterTurn:  []core.AfterTurnHook{turns},
	}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	// The first call holds the batch open, so the interrupt arrives while
	// the second call has not started.
	waitFor(t, "the first call to start", func() bool {
		for _, ev := range s.Events() {
			if ev.Name == core.EventToolCall && ev.Payload["handle"] == "r1" {
				return true
			}
		}
		return false
	})
	if _, err := s.Send("stop", core.Interrupt); err != nil {
		t.Fatalf("sending the interrupt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	call := callRecordFor(t, sink.Records(), "r2")
	if call.Summary != description {
		t.Errorf("the skipped call's record summary is %q, want the description", call.Summary)
	}
	firstCall := callRecordFor(t, sink.Records(), "r1")
	if firstCall.Summary != first {
		t.Errorf("the first call's record summary is %q, want the command", firstCall.Summary)
	}
	// The second call really was skipped, so its record came from the
	// skip path rather than its own dispatch.
	skipped := false
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Handle == "r2" && r.Outcome == core.OutcomeSkipped {
			skipped = true
		}
	}
	if !skipped {
		t.Fatal("the second call has no skipped result")
	}
	inHistory := false
	for _, item := range core.ProjectHistory(sink.Records(), 0, 0).Items {
		if item.Type != core.HistoryToolCall || item.Handle != "r2" {
			continue
		}
		inHistory = true
		if item.Summary != description {
			t.Errorf("the skipped call's history summary is %q, want the description", item.Summary)
		}
	}
	if !inHistory {
		t.Fatal("the history holds no skipped call")
	}
	inTurn := false
	for _, snapshot := range turns.captured() {
		for _, turn := range snapshot {
			for _, call := range turn.Calls {
				if call.Handle != "r2" {
					continue
				}
				inTurn = true
				if call.Summary != description {
					t.Errorf("the live turn summary is %q, want the description", call.Summary)
				}
			}
		}
	}
	if !inTurn {
		t.Fatal("the live turn summary holds no skipped call")
	}
}

// TestAToolCallEventOmitsAnAbsentSummary covers an event whose call has no
// summary: the key is absent, as the record's optional field is.
func TestAToolCallEventOmitsAnAbsentSummary(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "missing", Arguments: []byte(`{}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))
	runSession(t, s, "start")

	found := false
	for _, ev := range s.Events() {
		if ev.Name != core.EventToolCall {
			continue
		}
		found = true
		if summary, ok := ev.Payload["summary"]; ok {
			t.Errorf("the event carries the summary %v, want the key absent", summary)
		}
	}
	if !found {
		t.Fatal("the run emitted no tool.call event")
	}
	call := firstCallRecord(t, sink.Records())
	if call.Summary != "" {
		t.Errorf("the record's summary is %q, want it absent", call.Summary)
	}
}

// TestASummaryOverTheCapIsCut covers the summary cap: a call whose
// summary is over the cap — a bash command, a script's arguments — puts
// the capped text in its ask, its event, its record and the history, so
// one line's payload stays far under the wire's output queue line
// budget.
func TestASummaryOverTheCapIsCut(t *testing.T) {
	command := strings.Repeat("a", core.SummaryCapChars+100)

	asker := &askCapture{}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":` + jsonQuote(command) + `}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
	s := newTestSession(t, opts, core.WithPolicy(policy))
	if res := runSession(t, s, "start"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}

	// The cut keeps the head and ends with the note, wherever the
	// summary goes. The command is ASCII, so the head cuts at the byte.
	over := utf8.RuneCountInString(command) - core.SummaryCapChars
	want := command[:core.SummaryCapChars] + fmt.Sprintf(core.SummaryElisionNote, over)

	// The permission ask shows the command, cut to the cap: the ask
	// reaches the client as one line, before the call runs.
	asks := asker.captured()
	if len(asks) != 1 {
		t.Fatalf("the policy asked %d time(s), want 1", len(asks))
	}
	if asks[0].Summary != want {
		t.Errorf("the ask's summary is %d characters, want the capped command", utf8.RuneCountInString(asks[0].Summary))
	}

	// The event stream carries the call's summary, cut to the cap.
	var event core.Event
	for _, ev := range s.Events() {
		if ev.Name == core.EventToolCall {
			event = ev
			break
		}
	}
	if event.Name != core.EventToolCall {
		t.Fatal("the run emitted no tool.call event")
	}
	if got, _ := event.Payload["summary"].(string); got != want {
		t.Errorf("the event's summary is %d characters, want the capped command", utf8.RuneCountInString(got))
	}

	// The transcript is the log and the history projection: the record
	// shows the capped summary, and the call item's arguments are
	// capped too.
	call := firstCallRecord(t, sink.Records())
	if call.Summary != want {
		t.Errorf("the call record's summary is %d characters, want the capped command", utf8.RuneCountInString(call.Summary))
	}
	found := false
	page := core.ProjectHistory(sink.Records(), 0, 0)
	for _, item := range page.Items {
		if item.Type != core.HistoryToolCall {
			continue
		}
		found = true
		args := string(call.Arguments)
		total := utf8.RuneCountInString(args)
		argNote := fmt.Sprintf(core.SummaryElisionNote, total-core.SummaryCapChars)
		if item.Text != args[:core.SummaryCapChars]+argNote {
			t.Errorf("the history's call text is %d characters, want the capped arguments", utf8.RuneCountInString(item.Text))
		}
	}
	if !found {
		t.Fatal("the history holds no tool_call item")
	}
}

// TestASummaryCutLandsOnARuneBoundary covers the cap's cut on
// multi-byte text: the head holds whole runes and the note counts the
// omitted runes, so a cut summary never carries half a character.
func TestASummaryCutLandsOnARuneBoundary(t *testing.T) {
	command := strings.Repeat("河", core.SummaryCapChars+100)

	asker := &askCapture{}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":` + jsonQuote(command) + `}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
	s := newTestSession(t, opts, core.WithPolicy(policy))
	runSession(t, s, "start")

	var summary string
	for _, ev := range s.Events() {
		if ev.Name == core.EventToolCall {
			summary, _ = ev.Payload["summary"].(string)
		}
	}
	want := command[:core.SummaryCapChars*len("河")] + fmt.Sprintf(core.SummaryElisionNote, 100)
	if summary != want {
		t.Errorf("the event's summary cut %d characters, want the cut on the rune boundary", utf8.RuneCountInString(summary))
	}
}
