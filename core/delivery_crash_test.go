package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestDeliveryCrashRestoresOnce(t *testing.T) {
	for _, kind := range []string{"job", "feed"} {
		t.Run(kind, func(t *testing.T) {
			records := []core.Record{header("s1")}
			if kind == "job" {
				records = append(records, &core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), SessionID: "s1", JobID: "j1", Handle: "r1", Tool: "echo", RunID: "run-1", Outcome: core.OutcomeOK, InputID: "s1-ji1", Text: "unique delivery payload"})
			} else {
				records = append(records, &core.InputQueuedRecord{RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")), SessionID: "s1", InputID: "s1-ji1", Mode: core.InputModeFeed, Text: "unique delivery payload"})
			}
			sink := &recordingSink{}
			opts := restoreOptions(t, scripted([]fakeResponse{{text: "ok"}}), sink)
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			s, _, err := core.Restore(opts, records)
			if err != nil {
				t.Fatal(err)
			}
			runSession(t, s, "first")
			s.Close()
			found := false
			for _, rec := range sink.allRecords() {
				if _, ok := rec.(*core.InputDeliveredRecord); ok {
					break
				}
				records = append(records, rec)
				if m, ok := rec.(*core.MessageRecord); ok && len(m.Content) > 0 && strings.Contains(m.Content[0].Text, "unique delivery payload") {
					found = true
				}
			}
			if !found {
				t.Fatal("delivery message missing before input.delivered")
			}
			tr := scripted([]fakeResponse{{text: "ok"}})
			opts = restoreOptions(t, tr, &recordingSink{})
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			restored, _, err := core.Restore(opts, records)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			runSession(t, restored, "next")
			count := 0
			for _, m := range tr.Requests()[0].Messages {
				count += strings.Count(m.Text(), "unique delivery payload")
			}
			if count != 1 {
				t.Fatalf("model saw input %d times, want once", count)
			}
		})
	}
}

func TestCompactedDeliveryDoesNotRequeue(t *testing.T) {
	var message core.MessageRecord
	if err := json.Unmarshal([]byte(`{"record":"message","run_id":"run-1","turn":1,"role":"user","input_id":"s1-ji1","content":[{"kind":"text","text":"payload"}]}`), &message); err != nil {
		t.Fatal(err)
	}
	records := []core.Record{header("s1"), &core.InputQueuedRecord{RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")), InputID: "s1-ji1", Mode: core.InputModeFeed, Text: "payload"}, &core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "run-1"}, &message, &core.CompactionRecord{RecordMeta: core.NewRecordMeta("compaction"), RunID: "run-1", Compaction: core.Compaction{Strategy: "test", Replace: &core.RangeReplacement{Cut: core.TurnRange{First: 1, Last: 1}, Messages: []core.Message{core.NewTextMessage(core.RoleUser, "summary")}}}}}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s, info, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if info.Compactions != 1 {
		t.Fatalf("compactions = %d", info.Compactions)
	}
	if len(info.Jobs) != 0 {
		t.Fatalf("compacted delivery requeued: %+v", info.Jobs)
	}
	var text string
	for _, m := range core.Messages(s) {
		text += m.Text()
	}
	if strings.Contains(text, "payload") || !strings.Contains(text, "summary") {
		t.Fatalf("compacted history = %q", text)
	}
}

func TestLegacyMessageWithoutInputIDStillRequeues(t *testing.T) {
	records := []core.Record{header("s1"), &core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), InputID: "s1-ji1", Text: "legacy-delivery-token"}, &core.MessageRecord{RecordMeta: core.NewRecordMeta("message"), Role: core.RoleUser, Content: core.NewTextMessage(core.RoleUser, "legacy-delivery-token").Content}}
	tr := scripted([]fakeResponse{{text: "ok"}})
	opts := restoreOptions(t, tr, &recordingSink{})
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s, info, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(info.Jobs) != 1 {
		t.Fatalf("legacy input pending count = %d, want 1", len(info.Jobs))
	}
	runSession(t, s, "next")
	count := 0
	for _, m := range tr.Requests()[0].Messages {
		count += strings.Count(m.Text(), "legacy-delivery-token")
	}
	if count != 2 {
		t.Fatalf("legacy input appeared %d times, want 2", count)
	}
}
