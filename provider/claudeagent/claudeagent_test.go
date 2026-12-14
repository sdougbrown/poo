package claudeagent_test

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/claudeagent"
)

// buildFake builds the scripted CLI the transport drives.
func buildFake(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "fakeclaude")
	cmd := osexec.Command("go", "build", "-o", binary, "./testdata/fakeclaude")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake CLI: %v\n%s", err, out)
	}
	return binary
}

// newTransport builds a transport over the fake CLI with a script.
func newTransport(t *testing.T, env ...string) (*claudeagent.Transport, string) {
	return newTransportOpts(t, claudeagent.Options{}, env...)
}

// newTransportOpts builds a transport with options of its own.
func newTransportOpts(t *testing.T, opts claudeagent.Options, env ...string) (*claudeagent.Transport, string) {
	t.Helper()
	state := t.TempDir()
	full := []string{"PATH=" + os.Getenv("PATH"), "FAKE_CLAUDE_STATE=" + state}
	full = append(full, env...)
	opts.Executable = buildFake(t)
	opts.Dir = t.TempDir()
	opts.Env = full
	return claudeagent.New(opts, nil), state
}

// request builds a one-user-message request.
func request(sessionID, text string, prior ...core.Message) core.ChatRequest {
	messages := append([]core.Message{}, prior...)
	messages = append(messages, core.Message{Role: "user", Content: []core.ContentBlock{{Kind: core.ContentText, Text: text}}})
	return core.ChatRequest{
		SessionID: sessionID,
		Messages:  messages,
	}
}

// drain reads the stream to its end and returns the items.
func drain(t *testing.T, r core.StreamReader) []core.StreamItem {
	t.Helper()
	var items []core.StreamItem
	for {
		item, err := r.Next()
		if err != nil {
			r.Close()
			return items
		}
		items = append(items, item)
		if len(items) > 100 {
			t.Fatal("the stream ran past 100 items")
		}
	}
}

func textOf(items []core.StreamItem) string {
	var parts []string
	for _, item := range items {
		if item.Kind == "delta" && item.Delta != nil && item.Delta.Kind == "text" {
			parts = append(parts, item.Delta.Text)
		}
	}
	return strings.Join(parts, "")
}

func lastLaunch(t *testing.T, state string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "last_launch.json"))
	if err != nil {
		t.Fatalf("reading the fake's launch record: %v", err)
	}
	var launch map[string]string
	if err := json.Unmarshal(raw, &launch); err != nil {
		t.Fatalf("decoding the launch record: %v", err)
	}
	return launch
}

func TestATurnStreamsTheAnswer(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_REPLY=all done")
	r, rendered, err := tr.Stream(context.Background(), request("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	if rendered.API != core.APICLIAgent {
		t.Errorf("the rendered request speaks %q, want cli_agent", rendered.API)
	}
	items := drain(t, r)
	if got := textOf(items); got != "all done" {
		t.Errorf("the answer is %q, want %q", got, "all done")
	}
	var usage *core.UsageReport
	var finish core.FinishReason
	for _, item := range items {
		if item.Kind == "usage" {
			usage = item.Usage
		}
		if item.Kind == "finish" {
			finish = item.FinishReason
		}
	}
	if usage == nil || usage.InputTokens != 110 || usage.OutputTokens != 25 {
		t.Errorf("the usage is %+v, want the fake's counts", usage)
	}
	if usage != nil && (usage.CacheReadTokens == nil || *usage.CacheReadTokens != 90) {
		t.Errorf("the cache reads are %v, want 90", usage.CacheReadTokens)
	}
	if finish != core.FinishStop {
		t.Errorf("the turn finished %q, want stop", finish)
	}
}

func TestAResumedTurnContinuesTheCLIConversation(t *testing.T) {
	tr, state := newTransport(t)

	// The fake's default reply counts the user messages its session
	// file holds, so the second reply proves the first turn's state
	// reached a process that had none of it in memory. poo's requests
	// carry the whole history, so the second request repeats the first
	// turn and the transport sends only what is new.
	history := []core.Message{{
		Role:    "user",
		Content: []core.ContentBlock{{Kind: core.ContentText, Text: "remember this"}},
	}}
	first, _, err := tr.Stream(context.Background(), core.ChatRequest{SessionID: "s1", Messages: history})
	if err != nil {
		t.Fatalf("streaming the first turn: %v", err)
	}
	if got := textOf(drain(t, first)); got != "I have seen 1 of your messages" {
		t.Fatalf("the first answer is %q", got)
	}

	history = append(history, core.Message{
		Role:    "user",
		Content: []core.ContentBlock{{Kind: core.ContentText, Text: "and this"}},
	})
	second, _, err := tr.Stream(context.Background(), core.ChatRequest{SessionID: "s1", Messages: history})
	if err != nil {
		t.Fatalf("streaming the second turn: %v", err)
	}
	if got := textOf(drain(t, second)); got != "I have seen 2 of your messages" {
		t.Errorf("the second answer is %q, want the resumed count", got)
	}
	launch := lastLaunch(t, state)
	if launch["resume"] == "" {
		t.Error("the second launch named no --resume, want the first turn's session")
	}
}

func TestADelegatedToolCallStaysVisibleAsAnAnnotation(t *testing.T) {
	tr, _ := newTransport(t, `FAKE_CLAUDE_TOOL_USE={"id":"toolu_1","name":"Bash","input":{"command":"ls"}}`)
	r, _, err := tr.Stream(context.Background(), request("s1", "run something"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items := drain(t, r)
	var found bool
	for _, item := range items {
		if item.Kind == "delta" && item.Delta != nil && strings.Contains(item.Delta.Text, "tool Bash") {
			found = true
		}
		// The delegation's core property: the call never reaches poo
		// as a tool call of its own.
		if item.Kind == "tool_call" {
			t.Error("the CLI's tool call surfaced as a poo tool call, want an annotation only")
		}
	}
	if !found {
		t.Error("the CLI's tool call left no annotation in the stream")
	}
}

func TestASecondSessionStartsAFreshCLIConversation(t *testing.T) {
	tr, _ := newTransport(t)
	// The fake counts the user messages its session file holds, so a
	// reply of 1 proves the second poo session keyed a CLI session of
	// its own instead of resuming the first's.
	if _, _, err := tr.Stream(context.Background(), request("s1", "remember this")); err != nil {
		t.Fatalf("streaming s1: %v", err)
	}
	second, _, err := tr.Stream(context.Background(), request("s2", "and this"))
	if err != nil {
		t.Fatalf("streaming s2: %v", err)
	}
	if got := textOf(drain(t, second)); got != "I have seen 1 of your messages" {
		t.Errorf("session s2's answer is %q, want a fresh session's count", got)
	}
}

func TestAnUndecodableLineDoesNotBreakTheTurn(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_GARBAGE=1", "FAKE_CLAUDE_REPLY=still here")
	r, _, err := tr.Stream(context.Background(), request("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	if got := textOf(drain(t, r)); got != "still here" {
		t.Errorf("the answer is %q, want the turn to carry past the garbage line", got)
	}
}

func TestACloseBeforeTheResultKillsTheCLI(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_HANG=1")
	r, _, err := tr.Stream(context.Background(), request("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	// The fake reads its stdin before it speaks, so the transport's
	// stdin close is what lets it reach the init event it hangs after.
	// A reader closed before any result must not leave the CLI running:
	// the close reports the kill or the fake's own exit, whichever won.
	if err := r.Close(); err == nil {
		t.Error("the reader closed cleanly before any result, want the CLI's failure")
	}
}

func TestAnErrorResultBreaksTheRun(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_SUBTYPE=error_during_execution")
	r, _, err := tr.Stream(context.Background(), request("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items := drain(t, r)
	var errored bool
	var finish core.FinishReason
	for _, item := range items {
		if item.Kind == "error" {
			errored = true
		}
		if item.Kind == "finish" {
			finish = item.FinishReason
		}
	}
	if !errored {
		t.Error("the error result produced no error item")
	}
	if finish != core.FinishRefusal {
		t.Errorf("the error finished %q, want refusal", finish)
	}
}

func TestAForkIsRefused(t *testing.T) {
	tr, _ := newTransport(t)
	if _, err := tr.Fork(context.Background(), core.Rendered{}, nil, 1000, core.ForkOptions{}); err == nil {
		t.Error("a fork was served, want a refusal")
	}
}

func TestTheSystemPromptRidesTheAppendFlag(t *testing.T) {
	tr, state := newTransport(t, "FAKE_CLAUDE_REPLY=still here")
	r, _, err := tr.Stream(context.Background(), core.ChatRequest{
		SessionID: "s1",
		Messages: []core.Message{
			{Role: "system", Content: []core.ContentBlock{{Kind: core.ContentText, Text: "the system prompt"}}},
			{Role: "user", Content: []core.ContentBlock{{Kind: core.ContentText, Text: "hello"}}},
		},
	})
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	drain(t, r)
	launch := lastLaunch(t, state)
	if launch["append_system_prompt"] != "the system prompt" {
		t.Errorf("the launch's system prompt is %q, want the request's system message", launch["append_system_prompt"])
	}
}

func TestTheCompactionGuidanceRidesBesideTheSystemPrompt(t *testing.T) {
	tr, state := newTransportOpts(t, claudeagent.Options{CompactionGuidance: true}, "FAKE_CLAUDE_REPLY=here")
	r, _, err := tr.Stream(context.Background(), request("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	drain(t, r)
	launch := lastLaunch(t, state)
	// The fake's flag parser keeps the last --append-system-prompt, and
	// with no system message the guidance is the only one it holds.
	if !strings.Contains(launch["append_system_prompt"], "summarized by your host") {
		t.Errorf("the launch's system prompt is %q, want the compaction guidance", launch["append_system_prompt"])
	}
	// The guidance is a second append flag, so the launch args carry it
	// beside the request's own system prompt.
	if !strings.Contains(launch["args"], "--append-system-prompt") ||
		!strings.Contains(launch["args"], "summarized by your host") {
		t.Errorf("the launch args hold no compaction guidance: %s", launch["args"])
	}
}

func TestAReplayedToolResultIsRecorded(t *testing.T) {
	tr, _ := newTransportOpts(t, claudeagent.Options{ReplayToolResults: true},
		`FAKE_CLAUDE_TOOL_USE={"id":"toolu_1","name":"Bash","input":{"command":"ls"}}`,
		"FAKE_CLAUDE_TOOL_RESULT=three files")
	r, _, err := tr.Stream(context.Background(), request("s1", "run something"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items := drain(t, r)
	var call, result bool
	for _, item := range items {
		if item.Delta == nil {
			continue
		}
		if strings.Contains(item.Delta.Text, "calling its tool Bash") {
			call = true
		}
		if strings.Contains(item.Delta.Text, "[tool toolu_1 returned] three files") {
			result = true
		}
	}
	if !call || !result {
		t.Errorf("the transcript holds call=%v result=%v, want both", call, result)
	}
}

func TestABlockTheTextTurnCannotCarryIsAnError(t *testing.T) {
	tr, _ := newTransport(t)
	_, _, err := tr.Stream(context.Background(), core.ChatRequest{
		SessionID: "s1",
		Messages: []core.Message{
			{Role: "user", Content: []core.ContentBlock{{Kind: core.ContentImage, MediaType: "image/png", Data: []byte{1}}}},
		},
	})
	if err == nil {
		t.Fatal("an image-only turn streamed, want an error")
	}
	if !strings.Contains(err.Error(), "image") {
		t.Errorf("the error %q does not name the block it refused", err)
	}
}

// sink is the smallest record sink the session test can run with.
type sink struct {
	mu      sync.Mutex
	records []core.Record
}

func (s *sink) Append(ctx context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *sink) Flush(ctx context.Context) error { return nil }

func (s *sink) contains(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		raw, err := json.Marshal(rec)
		if err == nil && strings.Contains(string(raw), text) {
			return true
		}
	}
	return false
}

func TestARunThroughTheCoreSettlesEndTurn(t *testing.T) {
	tr, _ := newTransport(t)
	rec := &sink{}
	s, err := core.New(core.Options{
		Transport:    tr,
		Sink:         rec,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "claude-fake", API: core.APICLIAgent, Ops: []core.Op{core.OpChat}, ContextLimit: 32768},
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	defer s.Close()

	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("prompting: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the run settled %q, want end_turn", res.Reason)
	}
	if res.Turns != 1 {
		t.Errorf("the run made %d turns, want 1", res.Turns)
	}
	// The delegation's answer reached the transcript.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !rec.contains("I have seen 1 of your messages") {
		time.Sleep(20 * time.Millisecond)
	}
	if !rec.contains("I have seen 1 of your messages") {
		t.Error("the session log holds no answer from the CLI")
	}
}
