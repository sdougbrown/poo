package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// The calls the records hold, and the counters a restored session
// continues.

// TestTheCallIDsPairTheCallsWithTheMessages covers the pairing a
// recovery needs: a call's provider id is on the call's own record, so a
// batch whose records land in any order is paired correctly.
func TestTheCallIDsPairTheCallsWithTheMessages(t *testing.T) {
	records := []core.Record{
		&core.MessageRecord{
			RecordMeta: core.NewRecordMeta("message"),
			RunID:      "r1",
			Turn:       1,
			Role:       core.RoleAssistant,
			Content: []core.ContentBlock{
				{Kind: core.ContentToolCall, ToolCallID: "c1", Name: "echo"},
				{Kind: core.ContentToolCall, ToolCallID: "c2", Name: "echo"},
			},
		},
		// A batch of read-only calls runs at the same time, and its
		// records land in any order.
		&core.ToolCallRecord{
			RecordMeta: core.NewRecordMeta("tool.call"),
			RunID:      "r1",
			Turn:       1,
			Handle:     "r2",
			CallID:     "c2",
			Tool:       "echo",
		},
		&core.ToolCallRecord{
			RecordMeta: core.NewRecordMeta("tool.call"),
			RunID:      "r1",
			Turn:       1,
			Handle:     "r1",
			CallID:     "c1",
			Tool:       "echo",
		},
	}
	ids := core.CallIDs(records)
	if ids["r1"] != "c1" {
		t.Errorf("the call r1 has the id %q, want c1", ids["r1"])
	}
	if ids["r2"] != "c2" {
		t.Errorf("the call r2 has the id %q, want c2", ids["r2"])
	}
}

// TestTheCallIDsLeaveACallWithNoMessageAlone covers the call the model
// never saw: it has no id, because nothing refers to it.
func TestTheCallIDsLeaveACallWithNoMessageAlone(t *testing.T) {
	records := []core.Record{
		&core.ToolCallRecord{
			RecordMeta: core.NewRecordMeta("tool.call"),
			RunID:      "r1",
			Turn:       1,
			Handle:     "r1",
			Tool:       "echo",
		},
	}
	if ids := core.CallIDs(records); len(ids) != 0 {
		t.Errorf("the records hold the ids %v, want none", ids)
	}
}

// TestTheRestoredSessionContinuesTheHandles covers the restored
// session's own calls: their handles continue after the ones the
// records used, so a result is never filed under an earlier call's
// handle.
func TestTheRestoredSessionContinuesTheHandles(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	s := newTestSession(t, opts)
	runSession(t, s, "hello")
	records := append([]core.Record{header("s1")}, sink.allRecords()...)

	// The restored session makes a call of its own.
	restoredSink := &recordingSink{}
	restoredTr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c2", Name: "echo", Arguments: json.RawMessage(`{"text":"again"}`)}}},
		{text: "done"},
	})
	session, _, err := core.Restore(restoreOptions(t, restoredTr, restoredSink), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	runSession(t, session, "more")

	handles := map[string]bool{}
	for _, rec := range restoredSink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok {
			handles[r.Handle] = true
		}
	}
	if len(handles) != 1 {
		t.Fatalf("the restored session's results hold the handles %v, want one", handles)
	}
	for handle := range handles {
		if handle == "r1" {
			t.Error("the restored session reused the handle r1, want a handle of its own")
		}
	}
}

// TestTheRestoredSessionContinuesTheMessageIDs covers the restored
// session's message ids: they continue after the ones the records
// used, so a delivery note never names an earlier message.
func TestTheRestoredSessionContinuesTheMessageIDs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	s := newTestSession(t, opts)
	runSession(t, s, "hello")
	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	recorded := map[string]bool{}
	for _, rec := range records {
		if m, ok := rec.(*core.MessageRecord); ok && m.MessageID != "" {
			recorded[m.MessageID] = true
		}
	}
	if len(recorded) == 0 {
		t.Fatal("the records hold no message id, want the session's own")
	}

	restoredSink := &recordingSink{}
	restoredTr := scripted([]fakeResponse{{text: "done"}})
	session, _, err := core.Restore(restoreOptions(t, restoredTr, restoredSink), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	runSession(t, session, "more")

	for _, rec := range restoredSink.allRecords() {
		m, ok := rec.(*core.MessageRecord)
		if !ok || m.MessageID == "" {
			continue
		}
		if recorded[m.MessageID] {
			t.Errorf("the restored session reused the message id %q, want an id of its own", m.MessageID)
		}
	}
}

// TestTheRestoredSessionContinuesTheJobInputIDs covers the restored
// session's job results: their input ids continue after the ones the
// records used, so a result is never confused with an earlier one.
func TestTheRestoredSessionContinuesTheJobInputIDs(t *testing.T) {
	records := []core.Record{
		jobHeader("s1"),
		&core.JobEndedRecord{
			RecordMeta: core.NewRecordMeta("job.ended"),
			SessionID:  "s1",
			JobID:      "j1",
			Handle:     "r1",
			Tool:       "job",
			RunID:      "r1",
			Outcome:    core.OutcomeOK,
			InputID:    "s1-ji1",
			Text:       "the earlier result",
			EndedAt:    "2026-01-01T00:00:01Z",
		},
		&core.InputDeliveredRecord{
			RecordMeta:  core.NewRecordMeta("input.delivered"),
			SessionID:   "s1",
			RunID:       "r1",
			InputID:     "s1-ji1",
			Mode:        core.InputModeJob,
			DeliveredAt: "2026-01-01T00:00:02Z",
		},
	}
	tool := pootest.NewJobTool("job", core.BackgroundAlways)
	tool.SetResult("the job's output")
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	session, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	// The run waits for the job it started, so the job is released
	// while the run waits.
	if _, err := session.Prompt(context.Background(), "more"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	tool.ReleaseAll()
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	waitRecords(t, sink, "job.ended", 1)

	ended := lastJobEnd(sink)
	if ended == nil {
		t.Fatal("the job never ended")
	}
	if ended.InputID != "s1-ji2" {
		t.Errorf("the job's input id is %q, want s1-ji2", ended.InputID)
	}
}

// jobHeader returns the header of a session that ran a job.
func jobHeader(id string) *core.SessionCreatedRecord {
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  id,
			Mode:       "logged",
			CreatedAt:  "2026-01-01T00:00:00Z",
			WorkingDir: "/tmp",
			Tools:      []core.ToolInfo{{Name: "job", Class: core.ClassSideEffecting, Background: core.BackgroundAlways}}, ContextLimit: 32768,
			ToolsMode: "native"},
	}
}

// lastJobEnd returns the last job end a sink holds.
func lastJobEnd(sink *recordingSink) *core.JobEndedRecord {
	var last *core.JobEndedRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.JobEndedRecord); ok {
			last = r
		}
	}
	return last
}

// TestARestoredHeldResultKeepsItsImage covers the restart: a held result's
// picture is on the record, so a restored session still delivers a picture
// rather than text that names one.
func TestARestoredHeldResultKeepsItsImage(t *testing.T) {
	image := core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1, 2, 3, 4}}
	records := []core.Record{
		jobHeader("s1"),
		&core.JobEndedRecord{
			RecordMeta:  core.NewRecordMeta("job.ended"),
			SessionID:   "s1",
			JobID:       "j1",
			Handle:      "r1",
			Tool:        "job",
			RunID:       "r1",
			Outcome:     core.OutcomeOK,
			InputID:     "s1-ji1",
			Text:        "read: shot.png (image, 4 bytes)",
			Attachments: []core.Attachment{image},
			EndedAt:     "2026-01-01T00:00:01Z",
		},
	}
	tool := pootest.NewJobTool("job", core.BackgroundAlways)
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := jobOptions(t, tr, tool, &recordingSink{})
	session, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	if len(restored.Jobs) != 1 {
		t.Fatalf("the restored session lists %d results, want one", len(restored.Jobs))
	}
	if len(restored.Jobs[0].Attachments) != 1 {
		t.Fatalf("the restored result carries %d attachments, want one", len(restored.Jobs[0].Attachments))
	}
	if restored.Jobs[0].Attachments[0].MediaType != image.MediaType {
		t.Errorf("the restored image is %q, want %q", restored.Jobs[0].Attachments[0].MediaType, image.MediaType)
	}
	if string(restored.Jobs[0].Attachments[0].Data) != string(image.Data) {
		t.Errorf("the restored bytes are %v, want %v", restored.Jobs[0].Attachments[0].Data, image.Data)
	}
}

// TestAJobResultsImageSurvivesItsRecord covers the record's encoding: a
// picture on a job's end record is written and read back, so a restart that
// loads the log delivers the picture rather than text that names one.
func TestAJobResultsImageSurvivesItsRecord(t *testing.T) {
	image := core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}
	record := &core.JobEndedRecord{
		RecordMeta:  core.NewRecordMeta("job.ended"),
		SessionID:   "s1",
		JobID:       "j1",
		Handle:      "r1",
		Tool:        "read",
		RunID:       "r1",
		Outcome:     core.OutcomeOK,
		InputID:     "s1-ji1",
		Text:        "read: shot.png (image, 4 bytes)",
		Attachments: []core.Attachment{image},
		EndedAt:     "2026-01-01T00:00:01Z",
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("encoding the record: %v", err)
	}
	// The keys are the record's own: a renamed tag would drop every picture
	// from every log.
	for _, key := range []string{`"attachments"`, `"modality"`, `"media_type"`, `"data"`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("the encoded record carries no %s: %s", key, raw)
		}
	}

	var decoded core.JobEndedRecord
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decoding the record: %v", err)
	}
	if len(decoded.Attachments) != 1 {
		t.Fatalf("the decoded record holds %d attachments, want one", len(decoded.Attachments))
	}
	if decoded.Attachments[0].MediaType != image.MediaType {
		t.Errorf("the decoded media type is %q, want %q", decoded.Attachments[0].MediaType, image.MediaType)
	}
	if decoded.Attachments[0].Modality != image.Modality {
		t.Errorf("the decoded modality is %q, want %q", decoded.Attachments[0].Modality, image.Modality)
	}
	if string(decoded.Attachments[0].Data) != string(image.Data) {
		t.Errorf("the decoded bytes are %v, want %v", decoded.Attachments[0].Data, image.Data)
	}
}
