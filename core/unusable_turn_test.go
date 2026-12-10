package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/evals/harness"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/provider/openai"
)

// The recorded stream the local gemma4 server sends: a finish reason of
// tool_calls, no call, and the usage of the request.
const emptyToolCallsStream = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{}}],\"usage\":{\"completion_tokens\":18,\"prompt_tokens\":1082,\"total_tokens\":1100}}\n\n" +
	"data: [DONE]\n\n"

// answerStream is an ordinary answer, so a request after the empty one
// has something to read.
const answerStream = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{}}],\"usage\":{\"completion_tokens\":5,\"prompt_tokens\":100,\"total_tokens\":105}}\n\n" +
	"data: [DONE]\n\n"

// streamEndpoint answers each request with the next stream, and repeats
// the last one.
func streamEndpoint(t *testing.T, streams ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		stream := streams[min(n, len(streams))-1]
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

// TestTheRecordedEmptyTurnIsRecovered covers the stream the local gemma4
// server sends: the run carries on, and the request that follows it holds
// the notice.
func TestTheRecordedEmptyTurnIsRecovered(t *testing.T) {
	srv, bodies := streamEndpoint(t, emptyToolCallsStream, answerStream)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 3, BackoffMS: []int{1, 1}}},
	})
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}
	got := bodies()
	if len(got) != 2 {
		t.Fatalf("the endpoint got %d requests, want 2: the empty turn is a turn, not a failed request", len(got))
	}
	if !strings.Contains(got[1], core.EmptyToolCallsText) {
		t.Errorf("the second request does not carry the notice:\n%s", got[1])
	}
}

// TestAServerThatKeepsSendingTheEmptyTurnSettles covers the endpoint
// whose every answer is the empty stream: the run asks twice and settles
// invalid_turns, the reason the bounds on unusable turns give.
func TestAServerThatKeepsSendingTheEmptyTurnSettles(t *testing.T) {
	srv, bodies := streamEndpoint(t, emptyToolCallsStream)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 3, BackoffMS: []int{1, 1}}},
	})
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q (%s), want invalid_turns", res.Reason, res.Detail.Source)
	}
	if got := len(bodies()); got != 2 {
		t.Errorf("the endpoint got %d requests, want 2", got)
	}
}

// emptyToolCallTurns returns a script of turns that ask for tool calls and
// send none, followed by the turns that answer.
//
// The endpoint's own stream is a finish reason of "tool_calls" with no
// call in it, which is what the local gemma4 server sends.
func emptyToolCallTurns(empty int, then ...pootest.Turn) *pootest.Transport {
	turns := make([]pootest.Turn, 0, empty+len(then))
	for i := 0; i < empty; i++ {
		turns = append(turns, pootest.Turn{Finish: "tool_calls"})
	}
	return pootest.NewTransport(append(turns, then...)...)
}

// emptyToolCallNotes counts the notices an empty turn opened.
func emptyToolCallNotes(recs []*core.MessageRecord) int {
	var notes int
	for _, rec := range recs {
		for _, block := range rec.Content {
			if block.Kind == core.ContentText && block.Text == core.EmptyToolCallsText {
				notes++
			}
		}
	}
	return notes
}

// oneMessageTurn fails unless the session turn's span covers exactly one
// message, and returns that message.
func oneMessageTurn(t *testing.T, s *core.Session, turn int) core.Message {
	t.Helper()
	msgs, ok := core.TurnSpanMessages(s, turn)
	if !ok {
		t.Fatalf("the session holds no span for turn %d", turn)
	}
	if len(msgs) != 1 {
		t.Fatalf("turn %d covers %d messages, want 1", turn, len(msgs))
	}
	return msgs[0]
}

// TestATurnThatAsksForToolCallsAndSendsNoneIsRecovered covers the model
// that answers with finish_reason "tool_calls" and no call in the
// response.
//
// The turn is the model's slip, not the endpoint's failure: the model is
// told what its turn looked like and gets another turn. The turn is also
// in the session's records, so a resumed session reads the same history.
func TestATurnThatAsksForToolCallsAndSendsNoneIsRecovered(t *testing.T) {
	tr := emptyToolCallTurns(1, pootest.Turn{Text: "the answer"})
	sink := &recordingSink{}
	tool := &echoTool{}
	s := newTestSession(t, testOptions(t, tr, tool, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn: the model answered after the notice", res.Reason)
	}

	requests := tr.Requests()
	if len(requests) != 2 {
		t.Fatalf("the endpoint got %d requests, want 2: the model is told and tries again", len(requests))
	}
	got := requests[1].Messages
	if len(got) == 0 {
		t.Fatalf("the second request carries no message")
	}
	last := got[len(got)-1]
	if last.Role != core.RoleUser || last.Text() != core.EmptyToolCallsText {
		t.Errorf("the second request ends with %s %q, want the notice %q",
			last.Role, last.Text(), core.EmptyToolCallsText)
	}

	// The empty turn is in the records: the notice it opened is a
	// message record of that turn.
	var notes int
	for _, rec := range sink.messages() {
		if rec.Turn != 1 || rec.Role != core.RoleUser {
			continue
		}
		for _, block := range rec.Content {
			if block.Kind == core.ContentText && block.Text == core.EmptyToolCallsText {
				notes++
			}
		}
	}
	if notes != 1 {
		t.Errorf("the records hold the notice %d times, want 1", notes)
	}
	if calls := tool.Calls(); len(calls) != 0 {
		t.Errorf("the tool ran %d times, want 0", len(calls))
	}

	// The note is the turn's only message, so the turn's span ends after
	// it.
	msg := oneMessageTurn(t, s, 1)
	if msg.Role != core.RoleUser || msg.Text() != core.EmptyToolCallsText {
		t.Errorf("the empty turn covers %s %q, want the notice", msg.Role, msg.Text())
	}
}

// TestATurnThatSendsTextWithItsToolCallsFinishIsNotAnEmptyTurn covers the
// boundary: a turn whose finish reason says tool calls but that sent text
// and no call is not an empty turn, so the model is not told anything.
func TestATurnThatSendsTextWithItsToolCallsFinishIsNotAnEmptyTurn(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Finish: "tool_calls"},
		pootest.Turn{Text: "the answer", Finish: "tool_calls"},
	)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn: the second turn answered",
			res.Reason, res.Detail.Source)
	}
	if got := len(tr.Requests()); got != 2 {
		t.Errorf("the endpoint got %d requests, want 2", got)
	}
	if got := emptyToolCallNotes(sink.messages()); got != 1 {
		t.Errorf("the records hold %d notices, want 1: only the first turn was empty", got)
	}
}

// TestATextTurnResetsTheEmptyTurnCount covers the reset through a text
// turn: one empty turn, the turn that answered, and two empty turns after
// it. The run settles at the last two; without the reset the third
// request would reach the bound.
func TestATextTurnResetsTheEmptyTurnCount(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Finish: "tool_calls"},
		pootest.Turn{Text: "the answer"},
		pootest.Turn{Finish: "tool_calls"},
		pootest.Turn{Finish: "tool_calls"},
	)
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	// The text turn is the answer, so the settle hook sends the run back
	// to the model once: the two empty turns after it are what the reset
	// is read from.
	opts.BeforeSettle = []core.BeforeSettleHook{&continuingBeforeSettle{stopAfter: 1}}
	s := newTestSession(t, opts)

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q (%s), want invalid_turns", res.Reason, res.Detail.Source)
	}
	if res.Detail.Source != "empty_turns" {
		t.Errorf("the settle source is %q, want empty_turns", res.Detail.Source)
	}
	if !strings.Contains(res.Detail.Text, "2 turns in a row with no tool call or answer") {
		t.Errorf("the settle text is %q, want it to describe empty turns accurately", res.Detail.Text)
	}
	if got := len(tr.Requests()); got != 4 {
		t.Errorf("the endpoint got %d requests, want 4: the text turn reset the count", got)
	}
}

// TestARecoverableNoteGrowsItsTurnsSpan covers the span of a turn whose
// response carried nothing but a recoverable failure: no assistant message
// is recorded, so the note is the turn's only message and the turn's span
// ends after it.
func TestARecoverableNoteGrowsItsTurnsSpan(t *testing.T) {
	const note = "the stream broke"
	tr := &failingTransport{err: &core.StreamError{Message: note, Recoverable: true}}
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q (%s), want invalid_turns", res.Reason, res.Detail.Source)
	}
	msg := oneMessageTurn(t, s, 1)
	if msg.Role != core.RoleUser || msg.Text() != note {
		t.Errorf("the note-only turn covers %s %q, want the note %q", msg.Role, msg.Text(), note)
	}
}

// TestTheReplayOfARecoveredRunReportsTheShift covers what a replay sees
// in a log that holds a recovered empty turn: an empty turn records no
// assistant message, so the script has no turn for it and every later
// turn replays one request early. The replay must report that rather
// than a match.
func TestTheReplayOfARecoveredRunReportsTheShift(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Finish: "tool_calls", InputTokens: 1082, OutputTokens: 18},
		pootest.Turn{Calls: []pootest.Call{{Name: "echo", Arguments: []byte(`{"text":"hi"}`)}},
			InputTokens: 100, OutputTokens: 5},
		pootest.Turn{Text: "done", InputTokens: 110, OutputTokens: 4},
	)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))
	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}
	if got := len(tr.Requests()); got != 3 {
		t.Fatalf("the recorded run made %d requests, want 3", got)
	}

	path := writeSessionLog(t, append([]core.Record{header("s1")}, sink.allRecords()...))

	log, err := harness.ParseLog(path)
	if err != nil {
		t.Fatal(err)
	}
	script, err := harness.ScriptFromLog(log)
	if err != nil {
		t.Fatal(err)
	}
	if len(script.Turns) != 2 {
		t.Errorf("the script holds %d turns, want 2: the empty turn records no assistant message", len(script.Turns))
	}

	result, err := harness.Replay(path, harness.ReplayOptions{WorkingDir: t.TempDir()})
	if err != nil {
		t.Fatalf("the replay failed: %v", err)
	}
	if len(result.Recorded) != 1 || len(result.Replayed) != 1 {
		t.Fatalf("the recording holds %d calls and the replay made %d, want one each",
			len(result.Recorded), len(result.Replayed))
	}
	recorded, replayed := result.Recorded[0], result.Replayed[0]
	if recorded.Turn != 2 || replayed.Turn != 1 {
		t.Fatalf("the recorded call was at turn %d and the replayed one at turn %d, want 2 and 1",
			recorded.Turn, replayed.Turn)
	}
	if result.Match {
		t.Errorf("the replay reports a match although it sent the call at turn %d and the recording at turn %d",
			replayed.Turn, recorded.Turn)
	}
	if len(result.Differences) == 0 {
		t.Error("the replay reported no difference for a shifted call")
	}
	var named bool
	for _, difference := range result.Differences {
		if strings.Contains(difference, "no assistant message") {
			named = true
		}
	}
	if !named {
		t.Errorf("the replay's differences do not name the request the script cannot replay: %v", result.Differences)
	}
}

// TestAReplayOfABoundedRunHasNoScript covers the other side: a run that
// settled at the empty-turn bound holds no assistant message at all, so
// the replay cannot build a script and says so.
func TestAReplayOfABoundedRunHasNoScript(t *testing.T) {
	tr := emptyToolCallTurns(3)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))
	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q, want invalid_turns", res.Reason)
	}

	path := writeSessionLog(t, append([]core.Record{header("s1")}, sink.allRecords()...))

	log, err := harness.ParseLog(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.ScriptFromLog(log); err == nil {
		t.Error("the script was built from a run whose model never said anything")
	}
}

// writeSessionLog writes records as a session log and returns its path.
func writeSessionLog(t *testing.T, records []core.Record) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestTheRestoredSessionKeepsTheEmptyTurnNotice covers the replay: the
// notice the empty turn opened is in the records, so the request the
// restored session sends is the request the original session sent after
// it.
func TestTheRestoredSessionKeepsTheEmptyTurnNotice(t *testing.T) {
	original := emptyToolCallTurns(1,
		pootest.Turn{Text: "the answer"},
		pootest.Turn{Text: "ok"},
	)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, original, &echoTool{}, sink))
	runSession(t, s, "hello")
	firstRun := append([]core.Record{header("s1")}, sink.allRecords()...)
	runSession(t, s, "more")

	requests := original.Requests()
	if len(requests) != 3 {
		t.Fatalf("the original made %d requests, want 3", len(requests))
	}

	restoredTransport := scripted([]fakeResponse{{text: "ok"}})
	session, _, err := core.Restore(restoreOptions(t, restoredTransport, &recordingSink{}), firstRun)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	if _, err := session.Prompt(context.Background(), "more"); err != nil {
		t.Fatalf("starting the restored run: %v", err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the restored run: %v", err)
	}

	restoredRequests := restoredTransport.Requests()
	if len(restoredRequests) != 1 {
		t.Fatalf("the restored session made %d requests, want 1", len(restoredRequests))
	}
	want := requests[2].Messages
	got := restoredRequests[0].Messages
	if len(want) != len(got) {
		t.Fatalf("the restored request holds %d messages, want %d", len(got), len(want))
	}
	for i := range want {
		if want[i].Role != got[i].Role || want[i].Text() != got[i].Text() {
			t.Errorf("the message %d is %s %q, want %s %q",
				i, got[i].Role, got[i].Text(), want[i].Role, want[i].Text())
		}
	}
	if !bytes.Equal(original.Rendered()[2].Body, restoredTransport.Rendered()[0].Body) {
		t.Errorf("the restored body is\n%s\nwant\n%s",
			restoredTransport.Rendered()[0].Body, original.Rendered()[2].Body)
	}
}

// The two bounds on a model that keeps producing turns the run cannot
// use: the consecutive empty tool-call turns, and the consecutive turns
// whose calls did not parse. Both settle invalid_turns, and the settle
// detail names the bound and the number of turns.

// invalidTurnsExitCode is the exit code of an invalid_turns settle.
const invalidTurnsExitCode = 15

// parseFailureText is how the notice for a call that did not parse begins.
const parseFailureText = "your tool call could not be parsed"

// parseableCallStream is a text-mode tool call that parses, so the turn
// that carries it resets the run's invalid-turn counters.
const parseableCallStream = `data: {"choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\": \"echo\", \"arguments\": {\"text\": \"hi\"}}</tool_call>"},"finish_reason":null}]}` + "\n\n" +
	`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// TestTheEmptyTurnBoundSettlesInvalidTurns covers the first bound: a
// model that keeps answering with tool calls it never sends is asked
// twice, and then the run settles invalid_turns.
func TestTheEmptyTurnBoundSettlesInvalidTurns(t *testing.T) {
	tr := emptyToolCallTurns(3)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q, want invalid_turns", res.Reason)
	}
	if got := core.ExitCode(res.Reason); got != invalidTurnsExitCode {
		t.Errorf("the exit code is %d, want %d", got, invalidTurnsExitCode)
	}
	if res.Detail.Source != "empty_turns" {
		t.Errorf("the settle source is %q, want empty_turns", res.Detail.Source)
	}
	if !strings.Contains(res.Detail.Text, "2 turns in a row with no tool call or answer") {
		t.Errorf("the settle text is %q, want it to describe empty turns accurately", res.Detail.Text)
	}
	if !strings.Contains(res.Detail.Text, "2 turns") {
		t.Errorf("the settle text is %q, want it to name the two turns", res.Detail.Text)
	}
	if got := len(tr.Requests()); got != 2 {
		t.Errorf("the endpoint got %d requests, want the two-turn budget", got)
	}
	if notes := emptyToolCallNotes(sink.messages()); notes != 2 {
		t.Errorf("the records hold %d notices, want 2: the last turn's note is still recorded", notes)
	}
}

// TestTheUnparsedCallBoundSettlesInvalidTurns covers the second bound:
// the consecutive turns whose calls did not parse.
func TestTheUnparsedCallBoundSettlesInvalidTurns(t *testing.T) {
	srv, requests := unparseableCallEndpoint(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q, want invalid_turns", res.Reason)
	}
	if got := core.ExitCode(res.Reason); got != invalidTurnsExitCode {
		t.Errorf("the exit code is %d, want %d", got, invalidTurnsExitCode)
	}
	if res.Detail.Source != "unparsed_calls" {
		t.Errorf("the settle source is %q, want unparsed_calls", res.Detail.Source)
	}
	if !strings.Contains(res.Detail.Text, "3 turns") {
		t.Errorf("the settle text is %q, want it to name the three turns", res.Detail.Text)
	}
	if got := requests(); got != 3 {
		t.Errorf("the endpoint got %d requests, want the three-note budget", got)
	}
	var notes int
	for _, rec := range sink.messages() {
		if rec.Role != core.RoleUser {
			continue
		}
		for _, block := range rec.Content {
			if block.Kind == core.ContentText && strings.HasPrefix(block.Text, parseFailureText) {
				notes++
			}
		}
	}
	if notes != 3 {
		t.Errorf("the records hold %d notices, want 3: the last turn's note is still recorded", notes)
	}
}

// TestAValidTurnResetsTheEmptyTurnCount covers the counter's reset: the
// second empty turn would reach the bound if the tool call between them
// had not reset the count, so the run settles naturally instead.
func TestAValidTurnResetsTheEmptyTurnCount(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Finish: "tool_calls"},
		pootest.Turn{Calls: []pootest.Call{{Name: "echo", Arguments: []byte(`{"text":"hi"}`)}}},
		pootest.Turn{Finish: "tool_calls"},
		pootest.Turn{Text: "the answer"},
	)
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn: the call reset the count",
			res.Reason, res.Detail.Source)
	}
	if got := len(tr.Requests()); got != 4 {
		t.Errorf("the endpoint got %d requests, want 4", got)
	}
}

// TestAValidTurnResetsTheUnparsedCallCount covers the other counter's
// reset: two unparsed calls, a parseable one, then two more. Without the
// reset the fourth request would reach the bound; with it the run answers
// and settles naturally.
func TestAValidTurnResetsTheUnparsedCallCount(t *testing.T) {
	srv, bodies := streamEndpoint(t, unparseableCallStream, parseableCallStream,
		unparseableCallStream, unparseableCallStream, answerStream)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn: the parseable call reset the count",
			res.Reason, res.Detail.Source)
	}
	if got := len(bodies()); got != 5 {
		t.Errorf("the endpoint got %d requests, want 5", got)
	}
}

// TestTheAlternatingUnusableTurnsSettleInvalidTurns covers the shared
// bound: a turn whose call did not parse, an empty turn, and another
// unparsed call are three unusable turns in a row. Neither kind reached
// its own bound, and the run settles invalid_turns all the same.
func TestTheAlternatingUnusableTurnsSettleInvalidTurns(t *testing.T) {
	srv, bodies := streamEndpoint(t, unparseableCallStream, emptyToolCallsStream,
		unparseableCallStream, answerStream)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q (%s), want invalid_turns: three unusable turns in a row reach the shared bound",
			res.Reason, res.Detail.Source)
	}
	if res.Detail.Source != "unparsed_calls" {
		t.Errorf("the settle source is %q, want unparsed_calls: the last turn's call did not parse",
			res.Detail.Source)
	}
	if !strings.Contains(res.Detail.Text, "3 turns") {
		t.Errorf("the settle text is %q, want it to name the three turns", res.Detail.Text)
	}
	if got := len(bodies()); got != 3 {
		t.Errorf("the endpoint got %d requests, want 3: the mix settles at the shared bound", got)
	}
}

// TestAValidTurnResetsBothUnusableTurnCounts covers the reset: an
// unparsed call, an empty turn, a call that parses, then the same two
// again. The parseable call resets both counts, so the run answers
// instead of settling at either bound.
func TestAValidTurnResetsBothUnusableTurnCounts(t *testing.T) {
	srv, bodies := streamEndpoint(t, unparseableCallStream, emptyToolCallsStream,
		parseableCallStream, unparseableCallStream, emptyToolCallsStream, answerStream)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn: the parseable call reset both counts",
			res.Reason, res.Detail.Source)
	}
	if got := len(bodies()); got != 6 {
		t.Errorf("the endpoint got %d requests, want 6", got)
	}
}

// TestAThinkingOnlyStopTurnContinuesAndRecovers covers a reasoning model
// that stops after emitting only thinking blocks and no visible text or
// tool calls: the run sends EmptyThinkingTurnText and continues.
func TestAThinkingOnlyStopTurnContinuesAndRecovers(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Thinking: "Let me prototype the algorithm first.", Finish: string(core.FinishStop)},
		pootest.Turn{Text: "done", Finish: string(core.FinishStop)},
	)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Source)
	}
	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the endpoint got %d requests, want 2", len(reqs))
	}
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	if last.Role != core.RoleUser || last.Text() != core.EmptyThinkingTurnText {
		t.Errorf("the continuation note is (%s, %q), want (user, %q)", last.Role, last.Text(), core.EmptyThinkingTurnText)
	}
}

// TestConsecutiveThinkingOnlyStopTurnsSettleInvalidTurns covers the bound:
// repeated thinking-only stops settle invalid_turns with source empty_turns.
func TestConsecutiveThinkingOnlyStopTurnsSettleInvalidTurns(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Thinking: "still thinking", Finish: string(core.FinishStop)},
		pootest.Turn{Thinking: "still thinking", Finish: string(core.FinishStop)},
		pootest.Turn{Thinking: "never reached", Finish: string(core.FinishStop)},
	)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonInvalidTurns {
		t.Fatalf("the run settled %q, want invalid_turns", res.Reason)
	}
	if res.Detail.Source != "empty_turns" {
		t.Errorf("the settle source is %q, want empty_turns", res.Detail.Source)
	}
	if !strings.Contains(res.Detail.Text, "2 turns in a row with no tool call or answer") {
		t.Errorf("the settle text is %q, want it to describe empty turns accurately", res.Detail.Text)
	}
	if got := len(tr.Requests()); got != 2 {
		t.Errorf("the endpoint got %d requests, want 2", got)
	}
}

// TestThinkingWithVisibleTextSettlesEndTurn covers the normal reasoning
// turn: thinking plus visible prose settles end_turn without a retry note.
func TestThinkingWithVisibleTextSettlesEndTurn(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Thinking: "checking the answer", Text: "42", Finish: string(core.FinishStop)},
	)
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Source)
	}
	if got := len(tr.Requests()); got != 1 {
		t.Errorf("the endpoint got %d requests, want 1", got)
	}
}
