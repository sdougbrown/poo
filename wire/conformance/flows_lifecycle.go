package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// The flows that outlive a run: the jobs, the crashes, the teardown and
// the slow client.

// handoff covers the flow of a run that runs out of context under the
// handoff strategy: the compactor asks for a handoff, and the run ends
// with it. The flow names the strategy, so the flow tests the settle the
// strategy produces and not whatever the binary's default is.
func (s *suite) handoff() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	// The model calls a tool, so the run carries on and the gate asks
	// the compactor whether the window is full.
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": "echo hello"}}}},
		{Text: "the handoff note"},
	}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, handoffWindow, map[string]any{
		"context": map[string]any{"strategy": "handoff"},
	})
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)

	// The prompt fills the window: the estimate crosses the ratio the
	// compactor acts at. The session's own prompt says how long it is,
	// so the prompt the flow sends is sized to the window.
	prompt := s.promptText(c, sessionID)
	window := float64(handoffWindow)
	fill := int(window*0.925*3.5) - len(prompt) - 70
	if fill < 1 {
		fill = 1
	}
	runID := s.prompt(c, sessionID, strings.Repeat(handoffFiller, fill/len(handoffFiller)))
	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "context_exhausted" {
		s.t.Errorf("the run settled %q, want context_exhausted", settled.Reason)
	}
	if settled.Detail.Handoff == "" {
		s.t.Errorf("the settled run holds no handoff: %+v", settled.Detail)
	}

	// The handoff was asked for with a fork: the endpoint got the
	// instruction.
	requests := c.requests()
	if len(requests) < 2 {
		s.t.Fatalf("the endpoint got %d requests, want 2", len(requests))
	}
	if !requestHolds(requests[1], "Write a handoff") {
		s.t.Errorf("the second request does not ask for a handoff: %v", requests[1])
	}
}

// pointer covers the flow of a run that runs out of context under the
// binary's default strategy: the fork names queries, the seed and the
// notes reach the compose ask, and the reconstruction carries the run
// forward instead of it settling. The flow names no strategy, so it is
// the default that this proves.
func (s *suite) pointer() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	// Two turns run before the gate can compact, and the third answer
	// is what the run finally says. Each turn's answer is large, so a
	// compaction gives the next answer its room back. A compaction cuts
	// turns, never the prompt.
	filler := strings.Repeat(handoffFiller, 60000/len(handoffFiller))
	turns := []ScriptedAnswer{
		{Text: filler, ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": "echo hello"}}}},
		{Text: filler, ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": "echo again"}}}},
		{Text: `{"queries": ["echo again"], "notes": "the panic is fixed"}`},
		{Text: "## Goal\nfinish the task"},
		{Text: "done"},
	}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, summaryWindow, map[string]any{
		"context": map[string]any{"pointer": map[string]any{"ratio": 0.6, "keep_recent_tokens": 1}},
	})
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)

	runID := s.prompt(c, sessionID, "do the thing")
	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "end_turn" {
		s.t.Errorf("the run settled %q, want end_turn: the default strategy carries on", settled.Reason)
	}

	requests := c.requests()
	asked, matched, carried := false, false, false
	for _, request := range requests {
		if requestHolds(request, "exact strings to search the session's retained history for") {
			asked = true
		}
		if requestHolds(request, "<task>") && requestHolds(request, "<notes>") && requestHolds(request, "the panic is fixed") {
			matched = true
		}
		if requestHolds(request, "[Context compacted:") {
			carried = true
		}
	}
	if !asked {
		s.t.Errorf("the endpoint got no fork request: %+v", requests)
	}
	if !matched {
		s.t.Errorf("no request carries the seed and the notes: %+v", requests)
	}
	if !carried {
		s.t.Errorf("no request carries the reconstruction the compaction wrote")
	}
}

// summaryWindow is the window the summary flow runs under.
//
// The window is small enough that two large turns fill it, and large enough
// that the first request has room for an answer and the view after a
// compaction has room for the next one.
const summaryWindow = 32768

// handoffFiller is the text the handoff flow fills the window with.
const handoffFiller = "the task is long. "

// handoffWindow is the window the handoff flow runs under.
//
// The window is small enough that a prompt fills it, and large enough
// that the first request has room for an answer.
const handoffWindow = 16384

// promptText returns the session's system prompt.
func (s *suite) promptText(c *client, sessionID string) string {
	s.t.Helper()
	return s.sessionState(c, sessionID).Prompt.Text
}

// jobs covers the flow of a client that runs work in the background:
// the job starts, the run waits for it, a cancelled run wakes when the
// result arrives, a job can be stopped, and a closed session leaves no
// process behind.
func (s *suite) jobs() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	if !s.hasBackground() {
		s.skip(fmt.Sprintf("the profile %q offers no tool that may run in the background", s.profile))
		return
	}
	s.jobRunsAndSettles()
	s.jobCancelWakesTheSession()
	s.jobCancelStopsTheJob()
	s.jobStopsWithTheSession()
}

// jobRunsAndSettles covers the job that ends: the run waits for it,
// the result is delivered, and the run settles.
func (s *suite) jobRunsAndSettles() {
	s.t.Helper()
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{
			"command":    "sleep 1",
			"background": true,
		}}}},
		{Text: "the answer"},
	}
	c, sessionID := s.open(turns, nil)

	runID := s.prompt(c, sessionID, "start a job")
	started := c.waitEvent("job started", func(e event) bool {
		return e.Type == "job.started" && e.Payload["run_id"] == runID
	})
	job, _ := started.Payload["job"].(string)
	if job == "" {
		s.t.Fatalf("the job names no id: %v", started.Payload)
	}

	// The run waits for the job.
	s.waitForState(c, sessionID, "waiting")

	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "end_turn" {
		s.t.Errorf("the run settled %q, want end_turn", settled.Reason)
	}
	// The result was delivered, so the model was asked again.
	requests := c.requests()
	if len(requests) < 2 {
		s.t.Errorf("the endpoint got %d requests, want 2: the result was not delivered", len(requests))
	}
}

// waitForState waits for the session to reach a state.
//
// The state is a moment in the run's life, so the flow waits for it
// rather than looking once.
func (s *suite) waitForState(c *client, sessionID, want string) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		state := s.inspect(c, sessionID, nil, 0)
		if state.State == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.t.Errorf("the session did not reach the state %q", want)
}

// jobCancelWakesTheSession covers the job whose run was cancelled: the
// result arrives later and wakes the session.
func (s *suite) jobCancelWakesTheSession() {
	s.t.Helper()
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{
			"command":    "sleep 1",
			"background": true,
		}}}},
		{Text: "the answer after the wake"},
	}
	c, sessionID := s.open(turns, nil)

	runID := s.prompt(c, sessionID, "start a job")
	c.waitEvent("job started", func(e event) bool {
		return e.Type == "job.started" && e.Payload["run_id"] == runID
	})
	c.call(protocol.MethodRunCancel, map[string]any{
		"session_id": sessionID,
		"run_id":     runID,
	}, &struct{}{})

	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "cancelled" {
		s.t.Errorf("the run settled %q, want cancelled", settled.Reason)
	}

	// The result arrived later and woke the session: a new run started.
	woken := c.waitEvent("the woken run", func(e event) bool {
		return e.Type == "run.started" && e.Payload["run_id"] != runID
	})
	wokenID, _ := woken.Payload["run_id"].(string)
	if wokenID == "" {
		s.t.Fatalf("the woken run names no id: %v", woken.Payload)
	}
	s.settled(c, sessionID, wokenID)
}

// jobCancelStopsTheJob covers the job a client stops: the job ends and
// the run carries on.
func (s *suite) jobCancelStopsTheJob() {
	s.t.Helper()
	command := s.boundedCommand()
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{
			"command":    command,
			"background": true,
		}}}},
		{Text: "the answer"},
	}
	c, sessionID := s.open(turns, nil)

	runID := s.prompt(c, sessionID, "start a job")
	started := c.waitEvent("job started", func(e event) bool {
		return e.Type == "job.started" && e.Payload["run_id"] == runID
	})
	job, _ := started.Payload["job"].(string)

	c.call(protocol.MethodJobCancel, map[string]any{
		"session_id": sessionID,
		"job":        job,
	}, &struct{}{})

	ended := c.waitEvent("job ended", func(e event) bool {
		return e.Type == "job.ended" && e.Payload["job"] == job
	})
	outcome, _ := ended.Payload["outcome"].(string)
	if outcome != "cancelled" {
		s.t.Errorf("the job ended %q, want cancelled", outcome)
	}
	s.settled(c, sessionID, runID)
}

// jobStopsWithTheSession covers the job a closed session leaves
// behind: the job stops, and no process is left running.
func (s *suite) jobStopsWithTheSession() {
	s.t.Helper()
	beat := filepath.Join(s.dir, "job.beat")
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{
			"command":    "while true; do date +%s%N > " + beat + "; sleep 0.1; done",
			"background": true,
		}}}},
	}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)

	runID := s.prompt(c, sessionID, "start a job")
	c.waitEvent("job started", func(e event) bool {
		return e.Type == "job.started" && e.Payload["run_id"] == runID
	})
	// The job is running: the command writes down that it is alive.
	s.waitForTheFile(beat)

	c.call(protocol.MethodSessionClose, map[string]any{
		"session_id": sessionID,
	}, &struct{}{})

	// The job stopped with the session.
	ended := c.waitEvent("job ended", func(e event) bool {
		return e.Type == "job.ended"
	})
	if cause, _ := ended.Payload["cause"].(string); cause != "session_closed" {
		s.t.Errorf("the job ended with the cause %q, want session_closed", cause)
	}

	// The process is gone: the file it wrote stops changing.
	s.waitForTheFileToSettle(beat)

	// The closing process appended nothing after its flush: the log
	// stops growing once the close returned.
	path := filepath.Join(s.sessions, sessionID+".jsonl")
	before, err := os.Stat(path)
	if err != nil {
		s.t.Fatalf("stating the session log: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	still, err := os.Stat(path)
	if err != nil {
		s.t.Fatalf("stating the session log after the close: %v", err)
	}
	if still.Size() != before.Size() {
		s.t.Errorf("the session log grew from %d to %d bytes after the close returned", before.Size(), still.Size())
	}

	// Another process loads the session at once: the close released the
	// Authority lock.
	other := s.start(settings, endpoint)
	s.handshake(other)
	answer := other.send(protocol.MethodSessionLoad, map[string]any{
		"session_id": sessionID,
	}).wait(s.t)
	if answer.failure != nil {
		if dataCode(answer.failure) == protocol.DataSessionLocked {
			s.t.Error("the load after the close is refused with session_locked: the Authority lock was not released")
		} else {
			s.t.Errorf("the load after the close was refused: %s (%s)", answer.failure.Message, dataCode(answer.failure))
		}
		return
	}
	other.call(protocol.MethodSessionClose, map[string]any{"session_id": sessionID}, &struct{}{})
}

// waitForTheFile waits for a file to appear.
func (s *suite) waitForTheFile(path string) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.t.Fatalf("the job wrote no %s", path)
}

// waitForTheFileToSettle waits for a file to stop changing.
//
// The command writes the file again and again, so a file that does not
// change says the command is gone.
func (s *suite) waitForTheFileToSettle(path string) {
	s.t.Helper()
	first, err := os.ReadFile(path)
	if err != nil {
		s.t.Fatalf("reading %s: %v", path, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		again, err := os.ReadFile(path)
		if err != nil {
			return
		}
		if string(again) != string(first) {
			first = again
			continue
		}
		// The file did not change in the last moment: the command has
		// stopped writing.
		if time.Since(s.lastChange(path)) > time.Second {
			return
		}
	}
	s.t.Errorf("the file %s is still changing: the command is still running", path)
}

// lastChange returns when the file was last written.
func (s *suite) lastChange(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// attachAndScrollback covers the flow of a client that attaches to a
// session after a crash: the history holds what the session did, and
// the interrupted run is marked.
func (s *suite) attachAndHistory() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	// The command ends by itself: the binary dies, and the command goes
	// on without it.
	command := s.boundedCommand()
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": command}}}},
	}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)

	runID := s.prompt(c, sessionID, "do the thing")
	s.waitToolCall(c, runID)

	// The client reads the history before the crash.
	before := s.history(c, sessionID, 0, 500)
	if len(before.Items) == 0 {
		s.t.Fatal("the session's scrollback is empty")
	}

	// The process dies the way a crash does.
	c.kill()

	// A new process attaches to the session.
	other := s.start(settings, endpoint)
	s.handshake(other)
	raw := other.call(protocol.MethodSessionLoad, map[string]any{
		"session_id": sessionID,
	}, &protocol.SessionInfo{})
	var loaded protocol.SessionInfo
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.t.Fatalf("decoding the load: %v", err)
	}
	if len(loaded.InterruptedRuns) == 0 {
		s.t.Error("the load names no interrupted run")
	}
	for _, run := range loaded.InterruptedRuns {
		if run != runID {
			s.t.Errorf("the load names the interrupted run %q, want %q", run, runID)
		}
	}

	// The history pages backwards: each page is older than the one
	// before it, and the union is the transcript the session recorded
	// before the crash.
	var after []protocol.HistoryItem
	beforeSeq := int64(0)
	for page := 0; ; page++ {
		if page > 10000 {
			s.t.Fatal("the scrollback never reached its oldest page")
		}
		result := s.history(other, sessionID, beforeSeq, 3)
		if len(result.Items) == 0 {
			break
		}
		for i := 1; i < len(result.Items); i++ {
			if result.Items[i].Seq <= result.Items[i-1].Seq {
				s.t.Errorf("the page is not in oldest-first order: %d after %d", result.Items[i].Seq, result.Items[i-1].Seq)
			}
		}
		after = append(result.Items, after...)
		if !result.HasMore {
			break
		}
		beforeSeq = result.Items[0].Seq
	}
	if len(after) < len(before.Items) {
		s.t.Errorf("the scrollback holds %d items, want at least %d", len(after), len(before.Items))
	}
	// The history holds what the session did before the crash.
	for _, item := range before.Items {
		if !historyHas(after, item) {
			s.t.Errorf("the scrollback lost the %q item %q", item.Type, item.Text)
		}
	}
	marked := false
	for _, item := range after {
		if item.Reason == "interrupted" {
			marked = true
		}
	}
	if !marked {
		s.t.Error("the scrollback marks no interrupted run")
	}
}

// liveStateHistoryBoundary covers a live_state client loading a session with
// records: session/load reports history_before_seq, and paging history below
// it returns only records from prior openings even after the new opening
// appends records of its own.
func (s *suite) liveStateHistoryBoundary() {
	s.t.Helper()
	endpoint := newEndpoint(s.t, s.turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	init, ok := s.handshakeWithLiveState(c)
	if !ok {
		return
	}
	if !init.Capabilities.LiveState {
		s.skip("the binary does not announce live_state")
		return
	}

	sessionID := s.create(c)
	run1 := s.prompt(c, sessionID, "first opening")
	s.settled(c, sessionID, run1)

	// The boundary the load reports is one past the last record this opening
	// wrote, so the unbounded history names it before the close.
	prior := s.history(c, sessionID, 0, 500)
	priorMax := int64(0)
	for _, item := range prior.Items {
		if item.Seq > priorMax {
			priorMax = item.Seq
		}
	}
	if priorMax < 1 {
		s.t.Fatalf("the first opening's history holds no sequenced item: %+v", prior.Items)
	}

	c.call(protocol.MethodSessionClose, map[string]any{
		"session_id": sessionID,
	}, &struct{}{})

	raw := c.call(protocol.MethodSessionLoad, map[string]any{
		"session_id": sessionID,
	}, &protocol.SessionInfo{})
	var loaded protocol.SessionInfo
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.t.Fatalf("decoding the load: %v", err)
	}
	if loaded.Opening <= 0 {
		s.t.Errorf("the load opening is %d, want > 0", loaded.Opening)
	}
	if loaded.HistoryBeforeSeq != priorMax+1 {
		s.t.Fatalf("the load history_before_seq is %d, want %d (one past the first opening's last seq)", loaded.HistoryBeforeSeq, priorMax+1)
	}

	// Append records in the new opening so unbounded history advances past
	// history_before_seq while bounded history stays strictly below it.
	run2 := s.prompt(c, sessionID, "second opening")
	s.settled(c, sessionID, run2)

	bounded := s.history(c, sessionID, loaded.HistoryBeforeSeq, 500)
	if len(bounded.Items) == 0 {
		s.t.Fatal("the bounded history is empty, want prior opening records")
	}
	sawRun1 := false
	for _, item := range bounded.Items {
		if item.Seq >= loaded.HistoryBeforeSeq {
			s.t.Errorf("bounded history returned seq %d >= history_before_seq %d", item.Seq, loaded.HistoryBeforeSeq)
		}
		if item.RunID == run2 {
			s.t.Errorf("bounded history returned new-opening run %q item at seq %d below history_before_seq %d", run2, item.Seq, loaded.HistoryBeforeSeq)
		}
		if item.RunID == run1 {
			sawRun1 = true
		}
	}
	if !sawRun1 {
		s.t.Errorf("bounded history did not include prior-opening run %q", run1)
	}

	all := s.history(c, sessionID, 0, 500)
	sawNewOpening := false
	for _, item := range all.Items {
		if item.Seq >= loaded.HistoryBeforeSeq && item.RunID == run2 {
			sawNewOpening = true
			break
		}
	}
	if !sawNewOpening {
		s.t.Errorf("unbounded history did not include new-opening run %q at seq >= %d", run2, loaded.HistoryBeforeSeq)
	}
}

// historyHas reports whether the page holds the item.
//
// The item is the same when it has the same type, the same text and
// the same handle: the history is a projection, and a reader sees
// the same entry after the crash.
func historyHas(items []protocol.HistoryItem, want protocol.HistoryItem) bool {
	for _, item := range items {
		if item.Type == want.Type && item.Text == want.Text && item.Handle == want.Handle {
			return true
		}
	}
	return false
}

// resume covers the flow of a client that picks a session up after a
// crash: the interrupted run is recorded, and the session takes a new
// prompt.
func (s *suite) resume() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	// The command ends by itself: the binary dies, and the command goes
	// on without it.
	command := s.boundedCommand()
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": command}}}},
		{Text: "the answer after the resume"},
	}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)

	runID := s.prompt(c, sessionID, "do the thing")
	s.waitToolCall(c, runID)
	c.kill()

	other := s.start(settings, endpoint)
	s.handshake(other)
	raw := other.call(protocol.MethodSessionLoad, map[string]any{
		"session_id": sessionID,
	}, &protocol.SessionInfo{})
	var loaded protocol.SessionInfo
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.t.Fatalf("decoding the load: %v", err)
	}
	if len(loaded.InterruptedRuns) == 0 {
		s.t.Error("the load names no interrupted run")
	}

	// The tool that was running is recorded as interrupted.
	history := s.history(other, sessionID, 0, 500)
	found := false
	for _, item := range history.Items {
		if item.Type == "tool_result" && item.Outcome == "interrupted" {
			found = true
		}
	}
	if !found {
		s.t.Error("the scrollback holds no interrupted tool result")
	}

	// The session takes a new prompt.
	newRun := s.prompt(other, sessionID, "carry on")
	settled := s.settled(other, sessionID, newRun)
	if settled.Reason != "end_turn" {
		s.t.Errorf("the new run settled %q, want end_turn", settled.Reason)
	}
}

// answerBeforeEvents covers the resumed session a job wakes: the load
// queues the held job result again, the wake starts a run, and the
// run's events reach the client only after the response that named the
// session. Several sessions are pinned, so the wake's delivery race
// gets several chances to run ahead of the response.
func (s *suite) answerBeforeEvents() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	if !s.hasBackground() {
		s.skip(fmt.Sprintf("the profile %q offers no tool that may run in the background", s.profile))
		return
	}
	// The first binary holds results: each run calls the bash tool,
	// the tool starts a job in the background, and the model's next
	// answer ends the turn, so the run waits for the job. The run is
	// cancelled then, so the job ends while the session is idle, and
	// its result is held instead of delivered. The second binary wakes
	// each session at load: the held result is queued again, and the
	// idle policy wakes a run with it.
	const sessions = 5
	turns := make([]ScriptedAnswer, 0, sessions*2)
	for i := 0; i < sessions; i++ {
		turns = append(turns,
			ScriptedAnswer{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{
				"command":    "sleep 1",
				"background": true,
			}}}},
			ScriptedAnswer{Text: "the answer"},
		)
	}
	holding := newEndpoint(s.t, turns)
	settings := s.settings(holding, s.contextLimit, map[string]any{
		"jobs": map[string]any{"on_idle": "hold"},
	})
	c := s.start(settings, holding)
	s.handshake(c)

	ids := make([]string, 0, sessions)
	for i := 0; i < sessions; i++ {
		sessionID := s.create(c)
		runID := s.prompt(c, sessionID, "start a job")
		c.waitEvent("job started", func(e event) bool {
			return e.Type == "job.started" && e.Payload["run_id"] == runID
		})
		// The run waits for the job now: the model's second answer ended
		// its turn, and the running job holds the run open.
		s.waitForState(c, sessionID, "waiting")
		c.call(protocol.MethodRunCancel, map[string]any{
			"session_id": sessionID,
			"run_id":     runID,
		}, &struct{}{})
		settled := s.settled(c, sessionID, runID)
		if settled.Reason != "cancelled" {
			s.t.Errorf("the run of %s settled %q, want cancelled", sessionID, settled.Reason)
		}
		ids = append(ids, sessionID)
	}

	// Each job ends while its session is idle: the result is held, so
	// the log holds it without a delivery.
	for _, sessionID := range ids {
		s.waitForHeldJob(c, sessionID)
	}
	c.kill()

	answers := make([]ScriptedAnswer, 0, sessions)
	for i := 0; i < sessions; i++ {
		answers = append(answers, ScriptedAnswer{Text: "the answer after the wake"})
	}
	waking := newEndpoint(s.t, answers)
	settings = s.settings(waking, s.contextLimit, map[string]any{
		"jobs": map[string]any{"on_idle": "wake"},
	})
	other := s.start(settings, waking)
	s.handshake(other)
	for _, sessionID := range ids {
		pending := other.send(protocol.MethodSessionLoad, map[string]any{
			"session_id": sessionID,
		})
		answer := pending.wait(s.t)
		if answer.failure != nil {
			s.t.Fatalf("the load of %s was refused: %s (%s)", sessionID, answer.failure.Message, dataCode(answer.failure))
		}

		// The wake happened: the session runs again, and the response
		// that named it was on the wire before any event of it was.
		woken := other.waitEvent("the woken run", func(e event) bool {
			return e.Type == "run.started" && e.SessionID == sessionID
		})
		for _, evt := range other.eventList() {
			if evt.SessionID != sessionID {
				continue
			}
			if evt.Arrived < answer.Arrived {
				s.t.Errorf("the %q event of the session the response named arrived before the response", evt.Type)
			}
		}
		wokenID, _ := woken.Payload["run_id"].(string)
		if wokenID == "" {
			s.t.Fatalf("the woken run names no id: %v", woken.Payload)
		}
		settled := s.settled(other, sessionID, wokenID)
		if settled.Reason != "end_turn" {
			s.t.Errorf("the woken run of %s settled %q, want end_turn", sessionID, settled.Reason)
		}
	}
}

// waitForHeldJob waits for the session's jobs to be held.
//
// A held result is in the log without a delivery, so the load that
// follows queues it again and acts on it.
func (s *suite) waitForHeldJob(c *client, sessionID string) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		state := s.sessionState(c, sessionID)
		for _, job := range state.Jobs {
			if job.Status == "held" {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.t.Fatal("the job's result was never held")
}

// providerLimit covers the flow of a client whose endpoint runs out of
// quota: the run settles as a provider limit, the session is whole,
// and the next prompt works once the endpoint recovers.
func (s *suite) providerLimit() {
	s.t.Helper()
	turns := []ScriptedAnswer{
		{
			Status: 429,
			Error: &ProviderError{
				Type:    "insufficient_quota",
				Code:    "insufficient_quota",
				Message: "the account is out of quota",
			},
		},
		{Text: "the answer after the limit"},
	}
	c, sessionID := s.open(turns, nil)

	runID := s.prompt(c, sessionID, "say hello")
	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "provider_limit" {
		s.t.Errorf("the run settled %q, want provider_limit", settled.Reason)
	}
	if settled.Detail.Provider == nil {
		s.t.Fatalf("the settled run holds no provider detail: %+v", settled.Detail)
	}
	if settled.Detail.Provider.Kind != "usage_limit" {
		s.t.Errorf("the provider failure is %q, want usage_limit", settled.Detail.Provider.Kind)
	}

	// The session is not broken.
	raw := c.call(protocol.MethodSessionGet, map[string]any{
		"session_id": sessionID,
	}, &protocol.GetResult{})
	var state protocol.GetResult
	if err := json.Unmarshal(raw, &state); err != nil {
		s.t.Fatalf("decoding the session: %v", err)
	}
	if state.Broken {
		s.t.Error("the session is broken")
	}

	// The next prompt works: the endpoint recovered.
	next := s.prompt(c, sessionID, "say hello again")
	settled = s.settled(c, sessionID, next)
	if settled.Reason != "end_turn" {
		s.t.Errorf("the next run settled %q, want end_turn", settled.Reason)
	}
}

// failures covers the flows of the refusals: a provider that fails, a
// line that is not JSON, a params object the server does not accept, a
// method called too early, a version the server does not speak, a
// second prompt, and a session another process holds.
func (s *suite) failures() {
	s.t.Helper()
	s.failureBeforeTheDelta()
	s.failureAfterTheDelta()
	s.failureMalformedLine()
	s.failureUnknownField()
	s.failureExplicitNull()
	s.failureWithoutAttachmentResolver()
	s.failureBeforeTheHandshake()
	s.failureUnsupportedVersion()
	s.failureBusy()
	s.failureLockedSession()
}

// failureBeforeTheDelta covers the provider that fails before it says
// anything: the request is retried, and the run goes on.
func (s *suite) failureBeforeTheDelta() {
	s.t.Helper()
	turns := []ScriptedAnswer{
		{
			Status: 500,
			Error: &ProviderError{
				Type:    "server_error",
				Code:    "internal_error",
				Message: "the endpoint failed",
			},
		},
		{Text: "the answer after the retry"},
	}
	c, sessionID := s.open(turns, nil)

	runID := s.prompt(c, sessionID, "say hello")
	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "end_turn" {
		s.t.Errorf("the run settled %q, want end_turn: the request is retried", settled.Reason)
	}
	c.waitEvent("the retry", func(e event) bool {
		return e.Type == "provider.retry"
	})
}

// failureAfterTheDelta covers the provider that fails after it said
// something: the answer is not retried, and the run settles as a
// provider error.
func (s *suite) failureAfterTheDelta() {
	s.t.Helper()
	turns := []ScriptedAnswer{
		{Text: "the first part", FailAfterDelta: true},
	}
	c, sessionID := s.open(turns, nil)

	runID := s.prompt(c, sessionID, "say hello")
	settled := s.settled(c, sessionID, runID)
	if settled.Reason != "provider_error" {
		s.t.Errorf("the run settled %q, want provider_error", settled.Reason)
	}
}

// failureMalformedLine covers the line that is not JSON: the server
// answers with a parse error.
func (s *suite) failureMalformedLine() {
	s.t.Helper()
	c, _ := s.open(s.turns, nil)
	c.writeLine("this is not JSON")

	answer := c.nextAnswer(s.t)
	failure, ok := answer["error"].(map[string]any)
	if !ok {
		s.t.Fatalf("the malformed line was not refused: %v", answer)
	}
	data, _ := failure["data"].(map[string]any)
	if data["code"] != "parse_error" {
		s.t.Errorf("the failure carries %v, want parse_error", data["code"])
	}
}

// failureUnknownField covers the params object that holds a field the
// method does not know: the server refuses it with unknown_field.
func (s *suite) failureUnknownField() {
	s.t.Helper()
	c, _ := s.open(s.turns, nil)
	failure := c.refuse(protocol.MethodSessionCreate, map[string]any{
		"working_dir": s.dir,
		"not_a_field": true,
	})
	if dataCode(failure) != protocol.DataUnknownField {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataUnknownField)
	}
}

// failureExplicitNull covers the params object that is null: the server
// refuses it with invalid_params.
func (s *suite) failureExplicitNull() {
	s.t.Helper()
	c, _ := s.open(s.turns, nil)
	c.writeRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      "null-params",
		"method":  protocol.MethodSessionCreate,
		"params":  nil,
	})
	answer := c.nextAnswer(s.t)
	failure, ok := answer["error"].(map[string]any)
	if !ok {
		s.t.Fatalf("the null params were not refused: %v", answer)
	}
	data, _ := failure["data"].(map[string]any)
	if data["code"] != protocol.DataInvalidParams {
		s.t.Errorf("the failure carries %v, want invalid_params", data["code"])
	}
}

// A binary with no resolver must refuse the entire batch, not drop the
// reference and submit the text and inline image alone.
func (s *suite) failureWithoutAttachmentResolver() {
	s.t.Helper()
	c, sessionID := s.open(s.turns, nil)
	if s.handshakeResult.Capabilities.AttachmentRefs {
		return
	}
	failure := c.refuse(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: sessionID,
		Text:      "compare the images",
		Attachments: []protocol.Attachment{
			{MediaType: "image/png", Data: protocol.Base64("\x89PNG\r\n\x1a\n")},
			{BlobID: "photo"},
		},
	})
	if dataCode(failure) != protocol.DataUnsupportedAttachment {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataUnsupportedAttachment)
	}
}

// failureBeforeTheHandshake covers the method called before the
// handshake: the server refuses it with not_initialized.
func (s *suite) failureBeforeTheHandshake() {
	s.t.Helper()
	endpoint := newEndpoint(s.t, s.turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	// The client does not shake hands: the method comes first.
	c := s.start(settings, endpoint)
	failure := c.refuse(protocol.MethodSessionCreate, map[string]any{
		"working_dir": s.dir,
	})
	if dataCode(failure) != protocol.DataNotInitialized {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataNotInitialized)
	}
}

// failureUnsupportedVersion covers the handshake with a version the
// server does not speak.
func (s *suite) failureUnsupportedVersion() {
	s.t.Helper()
	c, _ := s.open(s.turns, nil)
	failure := c.refuse(protocol.MethodInitialize, map[string]any{
		"protocol_versions": []int{99},
		"client":            map[string]any{"name": "conformance", "version": "1"},
	})
	if dataCode(failure) != protocol.DataProtocolVersionUnsupported {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataProtocolVersionUnsupported)
	}
}

// failureBusy covers the second prompt of a running session: the server
// refuses it with busy.
func (s *suite) failureBusy() {
	s.t.Helper()
	turns := []ScriptedAnswer{{Text: "the answer", Delay: time.Second}}
	c, sessionID := s.open(turns, nil)
	s.prompt(c, sessionID, "say hello")

	failure := c.refuse(protocol.MethodRunPrompt, map[string]any{
		"session_id": sessionID,
		"text":       "and again",
	})
	if dataCode(failure) != protocol.DataBusy {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataBusy)
	}
}

// failureLockedSession covers the session another process holds: the
// server refuses the load with session_locked.
func (s *suite) failureLockedSession() {
	s.t.Helper()
	turns := []ScriptedAnswer{{Text: "the answer"}}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, s.contextLimit, nil)

	// The first process holds the session: it created it, and it has
	// not closed it.
	first := s.start(settings, endpoint)
	s.handshake(first)
	sessionID := s.create(first)

	// The second process cannot open it.
	second := s.start(settings, endpoint)
	s.handshake(second)
	failure := second.refuse(protocol.MethodSessionLoad, map[string]any{
		"session_id": sessionID,
	})
	if dataCode(failure) != protocol.DataSessionLocked {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataSessionLocked)
	}
}

// teardown covers the flows of a client that goes away: a session that
// is closed while its run settles, and a client that hangs up with a
// run and an ask in flight.
func (s *suite) teardown() {
	s.t.Helper()
	s.teardownCloseRacingARun()
	// The close race needs no tool, so a hang-up that skips leaves the
	// flow half run rather than wholly skipped.
	s.partial = true
	s.teardownHangUp()
}

// teardownCloseRacingARun covers the close that races a settling run:
// the waiter of the run gets the run's outcome.
func (s *suite) teardownCloseRacingARun() {
	s.t.Helper()
	turns := []ScriptedAnswer{{Text: "the answer", Delay: 500 * time.Millisecond}}
	c, sessionID := s.open(turns, nil)
	runID := s.prompt(c, sessionID, "say hello")

	// The client waits for the run, and closes the session while it
	// waits. The wait is given a moment to start, so the close finds
	// a waiter and not a request that has not been read yet.
	waiting := c.send(protocol.MethodRunInspect, map[string]any{
		"session_id": sessionID,
		"wait": map[string]any{
			"until":      "settled",
			"run_id":     runID,
			"timeout_ms": 30000,
		},
	})
	time.Sleep(200 * time.Millisecond)
	c.call(protocol.MethodSessionClose, map[string]any{
		"session_id": sessionID,
	}, &struct{}{})

	answer := waiting.wait(s.t)
	if answer.failure != nil {
		s.t.Errorf("the waiter was refused: %s", answer.failure.Message)
	}
	if len(answer.result) == 0 {
		s.t.Error("the waiter got no result")
	}
}

// teardownHangUp covers the client that hangs up with a run and an ask
// in flight: the binary closes the session and ends cleanly.
func (s *suite) teardownHangUp() {
	s.t.Helper()
	if s.skipWithoutTool("bash") {
		return
	}
	// The command is a short one: the run waits for the ask, not for
	// the command, and the binary hangs up while the ask is pending.
	turns := []ScriptedAnswer{
		{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": "true"}}}},
	}
	c, sessionID := s.open(turns, nil)
	// The client does not answer the ask, and the run waits for it.
	asked := make(chan struct{})
	c.ask = func(protocol.AskParams) string {
		select {
		case <-asked:
		default:
			close(asked)
		}
		return ""
	}
	s.prompt(c, sessionID, "do the thing")
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		s.t.Fatal("the binary asked nothing")
	}

	// The client hangs up.
	c.closeInput()
	code := c.waitExit(30 * time.Second)
	if code != 0 {
		s.t.Errorf("the binary exited %d, want 0; it wrote: %s", code, c.stderrText())
	}
}

// slowClient covers the client that stops reading: the transport fails
// and the binary ends with a failure.
func (s *suite) slowClient() {
	s.t.Helper()
	s.slowClientQueueOverflow()
	s.slowClientWriteStall()
}

// slowClientQueueOverflow covers the client that stops reading while
// the binary keeps talking: the queue overflows and the transport
// fails.
func (s *suite) slowClientQueueOverflow() {
	s.t.Helper()
	// The answer is bigger than the queue, and it comes in pieces, so
	// the queue fills while the writer waits for the client.
	turns := []ScriptedAnswer{{Chunks: chunks(80, 256<<10)}}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)
	s.prompt(c, sessionID, "say hello")

	// The client stops reading.
	c.stopReading()

	code := c.waitExit(60 * time.Second)
	if code != 1 {
		s.t.Errorf("the binary exited %d, want 1; it wrote: %s", code, c.stderrText())
	}
	if !strings.Contains(c.stderrText(), "the output queue overflowed") {
		s.t.Errorf("the binary wrote %q, want it to say the queue overflowed", c.stderrText())
	}
	s.reloadAfterAFailure(settings, endpoint, sessionID)
}

// slowClientWriteStall covers the client that stops reading with less
// output than the queue holds: the write stalls and the transport
// fails.
func (s *suite) slowClientWriteStall() {
	s.t.Helper()
	// The answer is much bigger than the transport's buffers — a pipe
	// on stdio, or an idle socket's send and receive windows, whose
	// defaults are large enough on macOS that a few hundred kilobytes
	// fit — and smaller than the queue.
	turns := []ScriptedAnswer{{Chunks: chunks(128, 16<<10)}}
	endpoint := newEndpoint(s.t, turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	s.handshake(c)
	sessionID := s.create(c)
	s.prompt(c, sessionID, "say hello")

	c.stopReading()

	code := c.waitExit(60 * time.Second)
	if code != 1 {
		s.t.Errorf("the binary exited %d, want 1; it wrote: %s", code, c.stderrText())
	}
	if !strings.Contains(c.stderrText(), "the write to the client took more than") {
		s.t.Errorf("the binary wrote %q, want it to say the write stalled", c.stderrText())
	}
	s.reloadAfterAFailure(settings, endpoint, sessionID)
}

// reloadAfterAFailure proves the transport failure released the
// sessions: another process loads the session that the failed process
// served.
func (s *suite) reloadAfterAFailure(settings string, endpoint *FakeEndpoint, sessionID string) {
	s.t.Helper()
	second := s.start(settings, endpoint)
	s.handshake(second)
	pending := second.send(protocol.MethodSessionLoad, map[string]any{
		"session_id": sessionID,
	})
	answer := pending.wait(s.t)
	if answer.failure != nil {
		if dataCode(answer.failure) == protocol.DataSessionLocked {
			s.t.Error("the load after the transport failure is refused with session_locked: the Authority lock was not released")
			return
		}
		s.t.Errorf("the load after the transport failure was refused: %s (%s)", answer.failure.Message, dataCode(answer.failure))
		return
	}
	// The load took the session: closing it releases the second
	// process's authority too.
	second.call(protocol.MethodSessionClose, map[string]any{"session_id": sessionID}, &struct{}{})
}

// chunks returns the pieces an answer arrives in.
func chunks(count, size int) []string {
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, strings.Repeat("x", size))
	}
	return out
}

// ephemeral covers the pass that keeps the sessions in memory: the
// session runs, the history is there, no file is written, and the
// session cannot be loaded.
func (s *suite) ephemeral() {
	s.t.Helper()
	turns := []ScriptedAnswer{{Text: "the answer"}}
	endpoint := newEndpoint(s.t, turns)
	// The pass has a directory of its own, so the check for the files
	// it wrote is about its own files.
	directory := filepath.Join(s.dir, "ephemeral")
	settings := s.settings(endpoint, s.contextLimit, map[string]any{
		"session": map[string]any{"mode": "logged", "dir": directory},
	})
	c := s.start(settings, endpoint, "--ephemeral")
	s.handshake(c)

	raw := c.call(protocol.MethodSessionCreate, map[string]any{
		"working_dir": s.dir,
		"profile":     s.profile,
	}, &protocol.SessionInfo{})
	var info protocol.SessionInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		s.t.Fatalf("decoding the session: %v", err)
	}
	if info.Mode != "ephemeral" {
		s.t.Fatalf("the session's mode is %q, want ephemeral", info.Mode)
	}
	if info.SessionDir != "" {
		s.t.Errorf("the session names the directory %q, want none", info.SessionDir)
	}

	runID := s.prompt(c, info.SessionID, "say hello")
	s.settled(c, info.SessionID, runID)

	// The history is there, within the process.
	history := s.history(c, info.SessionID, 0, 100)
	if len(history.Items) == 0 {
		s.t.Error("the session's scrollback is empty")
	}

	// No file was written.
	entries, err := os.ReadDir(directory)
	if err == nil {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".jsonl") {
				s.t.Errorf("the session directory holds %q, want no session", entry.Name())
			}
		}
	}

	// The session cannot be loaded: the process serves no recorded
	// session, so the load says so rather than claiming the session is
	// missing.
	failure := c.refuse(protocol.MethodSessionLoad, map[string]any{
		"session_id": info.SessionID,
	})
	if dataCode(failure) != protocol.DataUnsupportedMode {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataUnsupportedMode)
	}

	// The fork is refused the same way: the process serves no recorded
	// session, so it cannot copy one either.
	failure = c.refuse(protocol.MethodSessionFork, map[string]any{
		"session_id": info.SessionID,
	})
	if dataCode(failure) != protocol.DataUnsupportedMode {
		s.t.Errorf("the fork carries %q, want %q", dataCode(failure), protocol.DataUnsupportedMode)
	}
}

// sessionList covers the session listing: the pages walk the store newest
// id first, the cursor is the last id of a page, and a row carries the
// name a rename set and whether the session is open.
func (s *suite) sessionList() {
	s.t.Helper()
	c, first := s.open(nil, nil)
	second := s.create(c)
	third := s.create(c)
	ours := []string{first, second, third}
	sort.Strings(ours)
	newest := ours[len(ours)-1]
	c.call(protocol.MethodSessionRename, map[string]any{
		"session_id": newest,
		"name":       "listed session",
	}, nil)

	// The list is optional: a binary whose factory does not list sessions
	// answers method_not_found, and that is a skip, not a failure.
	raw, failure := c.tryCall(protocol.MethodSessionList, map[string]any{"limit": 2})
	if failure != nil {
		if failure.Code == protocol.CodeMethodNotFound {
			s.skip("the binary does not list sessions")
			return
		}
		s.t.Fatalf("session/list was refused: %s", failure.Message)
	}
	var page protocol.ListResult
	if err := json.Unmarshal(raw, &page); err != nil {
		s.t.Fatalf("decoding the session list: %v", err)
	}
	// The store holds at least this flow's three sessions, so a page of
	// two leaves more.
	if len(page.Sessions) != 2 {
		s.t.Fatalf("the first page holds %d rows, want 2", len(page.Sessions))
	}
	if !page.HasMore {
		s.t.Error("the first page says it is the last, with three sessions open")
	}
	seen := map[string]bool{}
	named := false
	last := ""
	for _, row := range page.Sessions {
		if row.SessionID == "" {
			s.t.Error("a row names no session")
		}
		if last != "" && row.SessionID >= last {
			s.t.Errorf("the rows are not newest first: %q after %q", row.SessionID, last)
		}
		seen[row.SessionID] = true
		last = row.SessionID
		if row.SessionID == newest {
			named = true
			if row.Name != "listed session" {
				s.t.Errorf("the renamed session is listed as %q, want listed session", row.Name)
			}
			if !row.Open {
				s.t.Error("the renamed session is open on this connection, and listed as closed")
			}
			if row.Mode != "logged" || row.WorkingDir != s.dir || row.CreatedAt == "" {
				s.t.Errorf("the row is %+v, want the session's mode, directory and creation time", row)
			}
		}
	}

	// The next page continues below the last row, never repeats one, and
	// starts with the older of this flow's sessions: the three are the
	// newest in the store, so nothing is between them.
	next := s.listSessions(c, 2, last)
	if len(next.Sessions) == 0 || next.Sessions[0].SessionID != ours[0] {
		s.t.Errorf("the second page starts at %+v, want the oldest of this flow's sessions %q", next.Sessions, ours[0])
	}
	for _, row := range next.Sessions {
		if seen[row.SessionID] {
			s.t.Errorf("the second page repeats %q", row.SessionID)
		}
		if row.SessionID >= last {
			s.t.Errorf("the second page holds %q, which is not before %q", row.SessionID, last)
		}
	}
	if !named {
		s.t.Errorf("the renamed session %q is not on the first page", newest)
	}
}

// listSessions reads one session/list page.
func (s *suite) listSessions(c *client, limit int, before string) protocol.ListResult {
	s.t.Helper()
	params := map[string]any{"limit": limit}
	if before != "" {
		params["before"] = before
	}
	raw := c.call(protocol.MethodSessionList, params, &protocol.ListResult{})
	var page protocol.ListResult
	if err := json.Unmarshal(raw, &page); err != nil {
		s.t.Fatalf("decoding the session list: %v", err)
	}
	return page
}

// fork covers the flow of a client that branches a session. The fork's
// history is the source's up to the cut, the two run on their own, and a
// cut inside a run is refused.
func (s *suite) fork() {
	s.t.Helper()
	endpoint := newEndpoint(s.t, s.turns)
	settings := s.settings(endpoint, s.contextLimit, nil)
	c := s.start(settings, endpoint)
	init := s.handshake(c)
	if !init.Capabilities.Fork {
		s.skip("the binary serves no session/fork")
		return
	}

	sessionID := s.create(c)
	runID := s.prompt(c, sessionID, "the first question")
	s.settled(c, sessionID, runID)
	source := s.history(c, sessionID, 0, 500)
	var cut int64
	for _, item := range source.Items {
		if item.Seq > cut {
			cut = item.Seq
		}
	}
	if cut < 1 {
		s.t.Fatalf("the source's history holds no sequenced item: %+v", source.Items)
	}

	raw := c.call(protocol.MethodSessionFork, map[string]any{
		"session_id": sessionID,
		"at_seq":     cut,
	}, &protocol.SessionInfo{})
	var forked protocol.SessionInfo
	if err := json.Unmarshal(raw, &forked); err != nil {
		s.t.Fatalf("decoding the fork: %v", err)
	}
	if forked.SessionID == "" || forked.SessionID == sessionID {
		s.t.Fatalf("the fork's id is %q, want a new session", forked.SessionID)
	}
	if forked.Lineage == nil || forked.Lineage.SessionID != sessionID || forked.Lineage.Seq != cut {
		s.t.Fatalf("the fork's lineage is %+v, want %s at %d", forked.Lineage, sessionID, cut)
	}

	// The fork's history is the source's up to the cut: the records keep
	// their sequence numbers, so the items are the same.
	forkedPage := s.history(c, forked.SessionID, 0, 500)
	if len(forkedPage.Items) != len(source.Items) {
		s.t.Fatalf("the fork's history holds %d items, want the source's %d", len(forkedPage.Items), len(source.Items))
	}
	for i := range source.Items {
		if !reflect.DeepEqual(forkedPage.Items[i], source.Items[i]) {
			s.t.Errorf("the fork's item %d is %+v, want the source's %+v", i, forkedPage.Items[i], source.Items[i])
		}
	}

	// A cut inside the run is refused, and the refusal says why.
	failure := c.refuse(protocol.MethodSessionFork, map[string]any{
		"session_id": sessionID,
		"at_seq":     cut - 1,
	})
	if dataCode(failure) != protocol.DataForkCut {
		s.t.Errorf("the failure carries %q, want %q", dataCode(failure), protocol.DataForkCut)
	}

	// Both sessions take a run, and neither sees the other's.
	forkRun := s.prompt(c, forked.SessionID, "a question of the fork")
	s.settled(c, forked.SessionID, forkRun)
	sourceRun := s.prompt(c, sessionID, "a question of the source")
	s.settled(c, sessionID, sourceRun)
	for _, check := range []struct {
		page   protocol.HistoryResult
		run    string
		holder string
	}{
		{s.history(c, sessionID, 0, 500), forkRun, sessionID},
		{s.history(c, forked.SessionID, 0, 500), sourceRun, forked.SessionID},
	} {
		for _, item := range check.page.Items {
			if item.RunID == check.run {
				s.t.Errorf("the session %s holds the run %s, which belongs to the other one", check.holder, check.run)
			}
		}
	}
}
