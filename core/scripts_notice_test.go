package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

// scriptNoticeSession builds a session that offers bash, so it can save
// and call scripts. The transport records every request it serves.
func scriptNoticeSession(t *testing.T, responses ...fakeResponse) (*core.Session, *recordingSink, *pootest.Transport) {
	t.Helper()
	tr := scripted(responses)
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "echo": &echoTool{}}
	opts.ToolOrder = []string{"bash", "echo"}
	s := newTestSession(t, opts)
	return s, sink, tr
}

func TestScriptDescriptionRejectsInvalidHints(t *testing.T) {
	for _, hint := range []string{"two\nlines", strings.Repeat("a", 161), "\x1b[31m"} {
		raw, err := json.Marshal(map[string]string{"action": "save", "name": "x", "command": "true", "description": hint})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := new(core.ScriptsTool).Prepare(raw, core.PrepareEnv{}); err == nil {
			t.Errorf("accepted description %q", hint)
		}
	}
}

func TestScriptDescriptionFollowsRevision(t *testing.T) {
	scriptCall := func(id, raw string) fakeResponse {
		return fakeResponse{calls: []core.ToolCall{{CallID: id, Name: core.ScriptsToolName, Arguments: json.RawMessage(raw)}}}
	}
	s, sink, _ := scriptNoticeSession(t,
		scriptCall("s", `{"action":"save","name":"checks","command":"echo ok","description":"checks(pkg): run tests"}`),
		scriptCall("l", `{"action":"list"}`), scriptCall("i", `{"action":"inspect","name":"checks"}`), fakeResponse{text: "done"},
		scriptCall("r", `{"action":"save","name":"checks","command":"echo ok"}`), scriptCall("again", `{"action":"list"}`), fakeResponse{text: "done"})
	runSession(t, s, "save")
	var saved core.ScriptSavedRecord
	for _, record := range sink.allRecords() {
		if _, ok := record.(*core.ScriptSavedRecord); ok {
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
		}
	}
	if saved.Description != "checks(pkg): run tests" {
		t.Errorf("saved description = %q", saved.Description)
	}
	results := toolResults(sink, core.ScriptsToolName)
	if len(results) != 3 {
		t.Fatalf("got %d results", len(results))
	}
	for _, res := range results[1:] {
		if !strings.Contains(res.Text, "checks(pkg): run tests") {
			t.Errorf("missing description: %q", res.Text)
		}
	}
	runSession(t, s, "replace")
	results = toolResults(sink, core.ScriptsToolName)
	if len(results) != 5 || strings.Contains(results[4].Text, "checks(pkg): run tests") {
		t.Fatalf("unexpected results after replacement: %v", results)
	}
}

func TestScriptEditsDoNotAnnounceTheLibrary(t *testing.T) {
	s, sink, tr := scriptNoticeSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "save", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"checks","command":"echo one"}`)}}},
		fakeResponse{text: "saved"},
		fakeResponse{calls: []core.ToolCall{{CallID: "remove", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"remove","name":"checks"}`)}}},
		fakeResponse{text: "removed"},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "save a script")
	runSession(t, s, "remove the script")
	runSession(t, s, "what scripts remain?")

	reqs := tr.Requests()
	last := promptMessages(reqs[len(reqs)-1].Messages)
	if strings.Contains(last, "Saved scripts in this session") || strings.Contains(last, "No saved scripts remain") {
		t.Fatalf("unexpected library notice:\n%s", last)
	}
	if n := sink.count("system_prompt"); n != 1 {
		t.Errorf("got %d system prompts, want 1", n)
	}
}

// TestTheScriptLibraryAnnouncementSurvivesARestore covers the durable
// half: a restored session's records queue the announcement, so the
// resumed session's first run names the scripts the log holds.
func TestTheScriptLibraryAnnouncementSurvivesARestore(t *testing.T) {
	records := []core.Record{
		header("test"),
		&core.ScriptSavedRecord{RecordMeta: core.NewRecordMeta("script.saved"), Name: "summary", Engine: core.ScriptEngineCodemode, Source: "return 1", Sha256: scriptHashForTest("return 1"), Revision: 1},
		&core.ScriptSavedRecord{RecordMeta: core.NewRecordMeta("script.saved"), Name: "matching", Engine: core.ScriptEngineBash, Source: `grep -F -- "$1"`, Sha256: scriptHashForTest(`grep -F -- "$1"`), Revision: 1},
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: json.RawMessage(`{"saved":"matching","args":["x"],"input":"x\n"}`)}}},
		fakeResponse{text: "done"},
	})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.Tools = map[string]core.Tool{"bash": bash.New(), "echo": &echoTool{}}
	opts.ToolOrder = []string{"bash", "echo"}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring: %v", err)
	}
	defer s.Close()
	runSession(t, s, "call the restored script")

	reqs := tr.Requests()
	if len(reqs) < 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	for _, m := range reqs[0].Messages {
		if strings.Contains(textOfMessage(m), "- matching (bash, revision 1)") &&
			strings.Contains(textOfMessage(m), "- summary (codemode, revision 1, engine unavailable)") {
			return
		}
	}
	t.Errorf("the restored session's first request does not announce the saved script:\n%s", promptMessages(reqs[0].Messages))
}

// textOfMessage returns the text blocks of a message.
func textOfMessage(m core.Message) string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Kind == core.ContentText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// recordText returns a message record's text.
func recordText(m *core.MessageRecord) string {
	return textOfMessage(core.Message{Role: m.Role, Content: m.Content})
}

// promptMessages renders a request's messages for a failure message.
func promptMessages(msgs []core.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(string(m.Role))
		b.WriteString(": ")
		b.WriteString(textOfMessage(m))
		b.WriteString("\n")
	}
	return b.String()
}
