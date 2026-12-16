package core_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// The history projection: a display summary computed from a session's
// records.

func TestHistorySeparatesThinkingFromReply(t *testing.T) {
	records := []core.Record{
		&core.MessageRecord{RecordMeta: core.RecordMeta{Seq: 1}, Role: core.RoleAssistant, Content: []core.ContentBlock{
			{Kind: core.ContentThinking, Text: "first "},
			{Kind: core.ContentThinking, Text: "thought"},
			{Kind: core.ContentText, Text: "the "},
			{Kind: core.ContentText, Text: "answer"},
		}},
		&core.MessageRecord{RecordMeta: core.RecordMeta{Seq: 2}, Role: core.RoleAssistant, Content: []core.ContentBlock{
			{Kind: core.ContentThinking, Text: "still working"},
		}},
	}
	page := core.ProjectHistory(records, 0, 1)
	if !page.HasMore || len(page.Items) != 1 || page.Items[0].Text != "" || page.Items[0].Thinking != "still working" {
		t.Fatalf("thinking-only page: %+v", page)
	}
	older := core.ProjectHistory(records, page.Items[0].Seq, 1)
	if older.HasMore || len(older.Items) != 1 || older.Items[0].Text != "the answer" || older.Items[0].Thinking != "first thought" {
		t.Fatalf("reply page: %+v", older)
	}
}

func TestHistoryProjectionLeavesThinkingAndProviderBlocksOnTheRecord(t *testing.T) {
	signature := json.RawMessage(`"sig_abc"`)
	record := &core.MessageRecord{
		RecordMeta: core.RecordMeta{Seq: 1},
		Role:       core.RoleAssistant,
		Content: []core.ContentBlock{
			{Kind: core.ContentThinking, Text: "weighing", Provider: &core.ProviderBlock{
				API: core.APIAnthropicMessages, Type: "thinking_signature", Data: signature, Required: true,
			}},
			{Kind: core.ContentToolCall, ToolCallID: "toolu_1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`)},
			{Kind: core.ContentText, Text: "calling"},
		},
	}
	before, err := json.Marshal(record.Content)
	if err != nil {
		t.Fatal(err)
	}
	page := core.ProjectHistory([]core.Record{record}, 0, 0)
	if len(page.Items) != 1 || page.Items[0].Thinking != "weighing" || page.Items[0].Text != "calling" {
		t.Fatalf("projected item = %+v", page.Items)
	}
	after, err := json.Marshal(record.Content)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("history projection changed the record:\nbefore %s\nafter  %s", before, after)
	}
}

// denyingPolicy refuses the calls it is asked about.
type denyingPolicy struct {
	// denied names the tool the policy refuses.
	denied string
}

// BeforeTool refuses the calls of the denied tool.
func (p denyingPolicy) BeforeTool(ctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	if info.Spec.Name == p.denied {
		return core.Deny("the policy refuses this call"), nil
	}
	return core.Allow(), nil
}

// projectionRecords builds the records of a session with tool calls, a
// denied call, a compaction and an interrupted run.
func projectionRecords(t *testing.T) []core.Record {
	t.Helper()
	compactor := pootest.NewCompactor(true, core.Compaction{
		Strategy: "the scripted one",
		Replace: &core.RangeReplacement{
			Cut:      core.TurnRange{First: 1, Last: 1},
			Messages: []core.Message{core.NewTextMessage(core.RoleUser, "the summary of the first turn")},
		},
	})
	// The compactor waits for a turn to exist, so the cut it names is
	// one the session holds.
	compactor.SetShouldAfter(1)

	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
			{CallID: "c2", Name: "denied", Arguments: json.RawMessage(`{"text":"two"}`)},
		}},
		{text: "done"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}
	opts := testOptions(t, tr, tool, sink)
	opts.Tools["denied"] = &namedTool{echoTool: echoTool{result: "never"}, name: "denied"}
	opts.ToolOrder = []string{"echo", "denied"}
	opts.Policy = denyingPolicy{denied: "denied"}
	opts.Compactor = compactor

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	records := sink.allRecords()
	// The recovery of a run that was interrupted: the call has no
	// outcome of its own, and the run settles as interrupted.
	seq := int64(len(records))
	stamp := func(rec core.Record) core.Record {
		seq++
		core.Stamp(rec, seq, timeNow())
		return rec
	}
	records = append(records,
		stamp(&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "run-2", PromptHash: "hash", StartedAt: "2026-01-01T00:00:00Z", ModelID: "test-model"}),
		stamp(&core.PermissionAskedRecord{RecordMeta: core.NewRecordMeta("permission.asked"), RunID: "run-2", AskID: "ask-1", Tool: "echo", Summary: "read a file", Class: core.ClassReadOnly, Reason: "policy"}),
		stamp(&core.PermissionAnsweredRecord{RecordMeta: core.NewRecordMeta("permission.answered"), RunID: "run-2", AskID: "ask-1", Decision: "deny", AnsweredBy: "the client", Provenance: "answered"}),
		stamp(&core.ToolCallRecord{RecordMeta: core.NewRecordMetaFrom("tool.call", core.OriginModel), RunID: "run-2", Turn: 1, Handle: "r9", Tool: "echo", Arguments: json.RawMessage(`{"text":"three"}`)}),
		stamp(&core.ToolResultRecord{RecordMeta: core.NewRecordMetaFrom("tool.result", core.OriginTool), RunID: "run-2", Turn: 1, Handle: "r9", Tool: "echo", Outcome: core.OutcomeInterrupted, Text: "[r9 · echo]\noutcome unknown; the process stopped during this call"}),
		stamp(&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "run-2", Reason: core.ReasonInterrupted, Detail: core.SettleDetail{Source: "recovery"}, SettledAt: "2026-01-01T00:00:00Z"}),
	)
	return records
}

// TestTheHistoryProjectionHoldsTheSession covers the projection: the
// messages, the calls, the results, the permission outcomes, the
// compaction and the run boundaries.
func TestTheHistoryProjectionHoldsTheSession(t *testing.T) {
	records := projectionRecords(t)
	page := core.ProjectHistory(records, 0, 0)

	counts := map[string]int{}
	for _, item := range page.Items {
		counts[item.Type]++
	}
	for _, kind := range []string{
		core.HistoryMessage,
		core.HistoryToolCall,
		core.HistoryToolResult,
		core.HistoryPermission,
		core.HistoryCompaction,
		core.HistoryRunStarted,
		core.HistoryRunSettled,
	} {
		if counts[kind] == 0 {
			t.Errorf("the projection holds no %q item: %v", kind, counts)
		}
	}

	// The denied call is a result with the denied outcome.
	denied := false
	interrupted := false
	for _, item := range page.Items {
		if item.Type == core.HistoryToolResult && item.Outcome == core.OutcomeDenied {
			denied = true
		}
		if item.Type == core.HistoryRunSettled && item.Reason == core.ReasonInterrupted {
			interrupted = true
		}
	}
	if !denied {
		t.Error("the projection holds no denied result")
	}
	if !interrupted {
		t.Error("the projection holds no interrupted run")
	}

	// The items come back oldest first.
	for i := 1; i < len(page.Items); i++ {
		if page.Items[i].Seq <= page.Items[i-1].Seq {
			t.Fatalf("the item %d has the seq %d, and the one before it has %d", i, page.Items[i].Seq, page.Items[i-1].Seq)
		}
	}
}

// TestTheHistoryProjectionPagesBackwards covers the paging: a page ends
// before a sequence number, holds at most a limit, and says whether
// older entries exist.
func TestTheHistoryProjectionPagesBackwards(t *testing.T) {
	records := projectionRecords(t)
	all := core.ProjectHistory(records, 0, 0)
	if len(all.Items) < 6 {
		t.Fatalf("the projection holds %d items, want at least 6", len(all.Items))
	}
	if all.HasMore {
		t.Error("the whole projection says it has more")
	}

	// A limited page holds the newest entries and says that older ones
	// exist.
	page := core.ProjectHistory(records, 0, 3)
	if len(page.Items) != 3 {
		t.Fatalf("the page holds %d items, want 3", len(page.Items))
	}
	if !page.HasMore {
		t.Error("the page says it has no more")
	}
	if page.Items[2].Seq != all.Items[len(all.Items)-1].Seq {
		t.Errorf("the page ends at the seq %d, want %d", page.Items[2].Seq, all.Items[len(all.Items)-1].Seq)
	}

	// A page that ends before a sequence number holds the entries
	// before it.
	before := all.Items[len(all.Items)-4].Seq
	page = core.ProjectHistory(records, before, 2)
	if len(page.Items) != 2 {
		t.Fatalf("the page holds %d items, want 2", len(page.Items))
	}
	if page.Items[1].Seq >= before {
		t.Errorf("the page ends at the seq %d, and it must end before %d", page.Items[1].Seq, before)
	}
	if !page.HasMore {
		t.Error("the page says it has no more")
	}

	// The last page says there is nothing older.
	first := all.Items[0].Seq
	page = core.ProjectHistory(records, first, 10)
	if page.HasMore {
		t.Error("the first page says it has more")
	}
	if len(page.Items) != 0 {
		t.Errorf("the first page holds %d items, want none", len(page.Items))
	}
}

// TestTheHistoryProjectionTakesTheDefaultLimit covers the limits: a
// page holds a hundred entries by default, and never more than five
// hundred.
func TestTheHistoryProjectionTakesTheDefaultLimit(t *testing.T) {
	var records []core.Record
	for i := 0; i < 600; i++ {
		rec := &core.MessageRecord{RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser), Role: core.RoleUser, Content: []core.ContentBlock{{Kind: core.ContentText, Text: "a message"}}}
		core.Stamp(rec, int64(i+1), timeNow())
		records = append(records, rec)
	}
	page := core.ProjectHistory(records, 0, 0)
	if len(page.Items) != core.DefaultHistoryLimit {
		t.Errorf("the page holds %d items, want %d", len(page.Items), core.DefaultHistoryLimit)
	}
	if !page.HasMore {
		t.Error("the page says it has no more")
	}
	page = core.ProjectHistory(records, 0, 1000)
	if len(page.Items) != core.MaxHistoryLimit {
		t.Errorf("the page holds %d items, want %d", len(page.Items), core.MaxHistoryLimit)
	}
}

// TestTheProjectionIsNotTheModelView covers the difference: the
// projection is a display summary, and the model's view is the history
// the model reads.
func TestTheProjectionIsNotTheModelView(t *testing.T) {
	records := projectionRecords(t)
	page := core.ProjectHistory(records, 0, 0)
	// A tool result is one entry, not two: the record that holds the
	// result and the message that carries it say the same thing.
	results := 0
	for _, item := range page.Items {
		if item.Type == core.HistoryToolResult {
			results++
		}
	}
	if results != 3 {
		t.Errorf("the projection holds %d tool results, want 3", results)
	}
}

// timeNow returns the current time, for the records a test builds.
func timeNow() time.Time { return time.Now() }

// TestTheProjectionCapsTheCallArguments covers the cap on a call item's
// text: the item holds the raw arguments, and the arguments can be as
// long as the script that wrote them, so the projection holds them to
// the summary cap.
func TestTheProjectionCapsTheCallArguments(t *testing.T) {
	args := `{"text":"` + strings.Repeat("a", core.SummaryCapChars+100) + `"}`
	rec := &core.ToolCallRecord{RecordMeta: core.NewRecordMetaFrom("tool.call", core.OriginModel), RunID: "run-1", Turn: 1, Handle: "r1", Tool: "echo", Arguments: json.RawMessage(args)}
	core.Stamp(rec, 1, timeNow())

	page := core.ProjectHistory([]core.Record{rec}, 0, 0)
	if len(page.Items) != 1 {
		t.Fatalf("the page holds %d items, want 1", len(page.Items))
	}
	item := page.Items[0]
	// The arguments are ASCII, so the head cuts at the byte.
	total := utf8.RuneCountInString(args)
	want := args[:core.SummaryCapChars] + fmt.Sprintf(core.SummaryElisionNote, total-core.SummaryCapChars)
	if item.Text != want {
		t.Errorf("the call item's text is %d characters, want the capped arguments", utf8.RuneCountInString(item.Text))
	}
}

// TestTheHistoryPageHoldsItsByteBudget covers the page's byte budget:
// the page keeps the newest entries that fit and says that older ones
// exist, and a page of one oversized entry still comes back, so a
// client paging backwards always moves.
func TestTheHistoryPageHoldsItsByteBudget(t *testing.T) {
	seq := int64(0)
	stamp := func(rec core.Record) core.Record {
		seq++
		core.Stamp(rec, seq, timeNow())
		return rec
	}
	// The items are big: a dozen of them are over the budget.
	var records []core.Record
	for i := 0; i < 20; i++ {
		records = append(records, stamp(&core.ToolResultRecord{
			RecordMeta: core.NewRecordMetaFrom("tool.result", core.OriginTool),
			RunID:      "run-1", Turn: 1, Handle: fmt.Sprintf("r%d", i), Tool: "echo",
			Text: strings.Repeat("a", core.PageByteBudget/12),
		}))
	}

	page := core.ProjectHistory(records, 0, 0)
	bytes := 0
	for _, item := range page.Items {
		encoded, _ := json.Marshal(item)
		bytes += len(encoded) + 1
	}
	if bytes > core.PageByteBudget {
		t.Errorf("the page holds %d bytes, over the budget", bytes)
	}
	if !page.HasMore {
		t.Error("the page says no older entries exist, want has_more")
	}
	if last := page.Items[len(page.Items)-1]; last.Seq != seq {
		t.Errorf("the page's last item has the seq %d, want the newest record's %d", last.Seq, seq)
	}

	// The page before the first item holds the entries it dropped.
	older := core.ProjectHistory(records, page.Items[0].Seq, 0)
	if len(older.Items) == 0 {
		t.Fatal("the older page holds no items")
	}
	if last := older.Items[len(older.Items)-1]; last.Seq >= page.Items[0].Seq {
		t.Errorf("the older page ends at the seq %d, want one before %d", last.Seq, page.Items[0].Seq)
	}

	// One oversized item still comes back.
	rec := stamp(&core.ToolResultRecord{
		RecordMeta: core.NewRecordMetaFrom("tool.result", core.OriginTool),
		RunID:      "run-1", Turn: 1, Handle: "big", Tool: "echo",
		Text: strings.Repeat("a", core.PageByteBudget*2),
	})
	page = core.ProjectHistory([]core.Record{rec}, 0, 0)
	if len(page.Items) != 1 {
		t.Errorf("the page holds %d items, want the oversized one", len(page.Items))
	}
	if page.HasMore {
		t.Error("the page says more items exist, want none")
	}

	// Items under the budget all come back, with nothing dropped.
	var small []core.Record
	for i := 0; i < 3; i++ {
		small = append(small, stamp(&core.ToolResultRecord{
			RecordMeta: core.NewRecordMetaFrom("tool.result", core.OriginTool),
			RunID:      "run-2", Turn: 1, Handle: fmt.Sprintf("s%d", i), Tool: "echo",
			Text: strings.Repeat("a", 100),
		}))
	}
	page = core.ProjectHistory(small, 0, core.MaxHistoryLimit)
	if len(page.Items) != 3 {
		t.Errorf("the page holds %d items, want all 3", len(page.Items))
	}
	if page.HasMore {
		t.Error("the page says older entries exist, want none")
	}
}

// TestTheHistoryProjectionCarriesTheOrigin covers the origin an item
// carries: the record's own, verbatim, so a client can tell a line the
// person typed from a job's result, a feed's message or a hook's step.
//
// The origin an item has no record for is empty, and the encoded item
// leaves the field out: a client that decodes the item strictly reads
// the same page either way.
func TestTheHistoryProjectionCarriesTheOrigin(t *testing.T) {
	seq := int64(0)
	stamp := func(rec core.Record) core.Record {
		seq++
		core.Stamp(rec, seq, timeNow())
		return rec
	}
	message := func(origin core.Origin, text string) core.Record {
		meta := core.NewRecordMeta("message")
		if origin != "" {
			meta = core.NewRecordMetaFrom("message", origin)
		}
		msg := core.NewTextMessage(core.RoleUser, text)
		return stamp(&core.MessageRecord{RecordMeta: meta, RunID: "run-1", Turn: 1, Role: msg.Role, Content: msg.Content})
	}
	records := []core.Record{
		message(core.OriginUser, "what is in the directory?"),
		message(core.OriginSteer, "and the hidden ones"),
		message(core.OriginJob, "[job j1 · bash]\ndone"),
		message(core.FeedOrigin("ticker"), "a commit landed"),
		message(core.HookOrigin("cleanup"), "the step's output"),
		message(core.OriginNotice, "the context window is nearly full"),
		message("", "a record older than the origin"),
		stamp(&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "run-1"}),
	}
	want := []core.Origin{
		core.OriginUser,
		core.OriginSteer,
		core.OriginJob,
		core.FeedOrigin("ticker"),
		core.HookOrigin("cleanup"),
		core.OriginNotice,
		"",
		"",
	}

	page := core.ProjectHistory(records, 0, 0)
	if len(page.Items) != len(want) {
		t.Fatalf("the page holds %d items, want %d", len(page.Items), len(want))
	}
	for i, item := range page.Items {
		if item.Origin != want[i] {
			t.Errorf("the item %d (%s) has the origin %q, want %q", i, item.Type, item.Origin, want[i])
		}
	}

	// The wire shape: the field is there when the record carried an
	// origin, and absent when it did not.
	encoded, err := json.Marshal(page.Items)
	if err != nil {
		t.Fatalf("encoding the page: %v", err)
	}
	for _, held := range []string{`"origin":"user"`, `"origin":"steer"`, `"origin":"job"`, `"origin":"feed:ticker"`, `"origin":"hook:cleanup"`, `"origin":"notice"`} {
		if !strings.Contains(string(encoded), held) {
			t.Errorf("the encoded page does not hold %s: %s", held, encoded)
		}
	}
	if got := strings.Count(string(encoded), `"origin"`); got != 6 {
		t.Errorf("the encoded page holds %d origins, want the 6 records that carried one: %s", got, encoded)
	}
}
