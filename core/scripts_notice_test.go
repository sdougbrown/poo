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
	s, sink, tr := scriptNoticeSession(t,
		scriptCall("s", `{"action":"save","name":"checks","command":"echo ok","description":"checks(pkg): run tests"}`),
		scriptCall("l", `{"action":"list"}`), scriptCall("i", `{"action":"inspect","name":"checks"}`), fakeResponse{text: "done"},
		scriptCall("r", `{"action":"save","name":"checks","command":"echo ok"}`), fakeResponse{text: "done"}, fakeResponse{text: "done"})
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
	for _, want := range []string{"- checks (bash, revision 1) — checks(pkg): run tests", "- checks (bash, revision 2)"} {
		runSession(t, s, "next")
		reqs := tr.Requests()
		var latest string
		for _, m := range reqs[len(reqs)-1].Messages {
			if m.Origin == core.OriginNotice && strings.Contains(m.Text(), "Saved scripts in this session") {
				latest = m.Text()
			}
		}
		if !strings.HasSuffix(latest, want) {
			t.Errorf("got notice %q, want suffix %q", latest, want)
		}
	}
}

// TestTheChangedScriptLibraryIsAnnouncedAtRunStart covers the rule: a
// change to the saved scripts is announced ahead of the run's input, as
// a notice the session owns, and the announcement rides the request the
// run already builds.
func TestTheChangedScriptLibraryIsAnnouncedAtRunStart(t *testing.T) {
	s, sink, tr := scriptNoticeSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"checks","command":"echo one"}`)}}},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "save and run")
	runSession(t, s, "use the script")

	// The second run's first request carries the announcement ahead of
	// the user's message.
	reqs := tr.Requests()
	if len(reqs) < 2 {
		t.Fatalf("the transport got %d requests, want at least 2", len(reqs))
	}
	second := reqs[len(reqs)-1]
	noticeAt, userAt := -1, -1
	for i, m := range second.Messages {
		text := textOfMessage(m)
		if noticeAt < 0 && strings.Contains(text, "Saved scripts in this session") {
			noticeAt = i
		}
		if userAt < 0 && strings.Contains(text, "use the script") {
			userAt = i
		}
	}
	if noticeAt < 0 {
		t.Fatalf("the second run's request carries no script library announcement:\n%s", promptMessages(second.Messages))
	}
	if userAt < 0 || noticeAt > userAt {
		t.Errorf("the announcement at %d does not precede the user's message at %d", noticeAt, userAt)
	}
	if !strings.Contains(textOfMessage(second.Messages[noticeAt]), "- checks (bash, revision 1)") {
		t.Errorf("the announcement does not name the saved script:\n%s", textOfMessage(second.Messages[noticeAt]))
	}

	// The announcement is recorded as the session's own.
	for _, rec := range sink.allRecords() {
		m, ok := rec.(*core.MessageRecord)
		if !ok || !strings.Contains(recordText(m), "Saved scripts in this session") {
			continue
		}
		if m.Origin != core.OriginNotice {
			t.Errorf("the announcement carries origin %q, want %q", m.Origin, core.OriginNotice)
		}
		return
	}
	t.Errorf("the sink holds no script library announcement record")
}

// TestAnUnchangedScriptLibraryAnnouncesNothing covers the quiet half: a
// library that did not change announces nothing, so the announcement
// never repeats, and the runs share the one system prompt the session
// rendered at construction.
func TestAnUnchangedScriptLibraryAnnouncesNothing(t *testing.T) {
	s, sink, tr := scriptNoticeSession(t,
		fakeResponse{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"checks","command":"echo one"}`)}}},
		fakeResponse{text: "saved"},
		fakeResponse{text: "done"},
		fakeResponse{text: "done"},
	)
	runSession(t, s, "save a script")
	runSession(t, s, "run two")
	runSession(t, s, "run three")

	reqs := tr.Requests()
	if len(reqs) < 3 {
		t.Fatalf("the transport got %d requests, want at least 3", len(reqs))
	}
	// The second run announced the library. The third must not carry a
	// second announcement of a library that did not change.
	last := reqs[len(reqs)-1]
	// The run-2 announcement is in the history the third request carries;
	// an unchanged library adds no second one.
	count := 0
	for _, m := range last.Messages {
		if strings.Contains(textOfMessage(m), "Saved scripts in this session") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("the third request carries %d announcements, want the one the second run announced", count)
	}
	if n := sink.count("system_prompt"); n != 1 {
		t.Errorf("the session recorded %d system prompts, want 1", n)
	}
}

func TestRemovingTheLastScriptAnnouncesAnEmptyLibrary(t *testing.T) {
	s, _, tr := scriptNoticeSession(t,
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
	previous := strings.LastIndex(last, "- checks (bash, revision 1)")
	empty := strings.LastIndex(last, "No saved scripts remain in this session.")
	input := strings.LastIndex(last, "what scripts remain?")
	if previous < 0 || empty <= previous || input <= empty {
		t.Fatalf("expected the empty library to supersede the old list before the new input:\n%s", last)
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
