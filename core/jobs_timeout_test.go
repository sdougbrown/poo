package core_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// askingJobTool is a job tool that reports a timeout ask, the way a
// tool with its own timeout argument does.
type askingJobTool struct {
	*pootest.JobTool
	ask time.Duration
}

func (t *askingJobTool) JobTimeout(core.Prepared, core.ToolSettings) time.Duration { return t.ask }

// TestAJobHonorsTheCallsTimeoutAsk covers the rule: a call that asks
// for a longer bound than jobs.timeout_s keeps running past the
// session's bound and ends on its own.
func TestAJobHonorsTheCallsTimeoutAsk(t *testing.T) {
	tool := &askingJobTool{JobTool: pootest.NewJobTool("job", core.BackgroundAllowed), ask: 5 * time.Second}
	tool.SetResult("the job's output")
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{Timeout: 50 * time.Millisecond}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	// The session's bound passes while the job is still held: without
	// the call's ask, the job would have timed out by the release.
	time.Sleep(150 * time.Millisecond)
	tool.Release()
	waitForSink(t, sink, "the job to finish", func() bool {
		return sink.count("job.ended") == 1
	})
	var ended *core.JobEndedRecord
	for _, rec := range sink.allRecords() {
		if e, ok := rec.(*core.JobEndedRecord); ok {
			ended = e
		}
	}
	if ended == nil {
		t.Fatal("the log holds no job.ended record")
	}
	if ended.TimedOut {
		t.Error("the job timed out at the session's bound, want the call's ask honored")
	}
	if ended.Outcome != core.OutcomeOK {
		t.Errorf("the job ended %q, want ok", ended.Outcome)
	}
}

func assertTimeoutDurationInRange(t *testing.T, hint string, minD, maxD time.Duration) {
	t.Helper()
	const prefix = "Command timed out after "
	i := strings.Index(hint, prefix)
	if i < 0 {
		t.Fatalf("hint=%q, want %q prefix", hint, prefix)
	}
	rest := hint[i+len(prefix):]
	end := strings.Index(rest, ". ")
	if end < 0 {
		t.Fatalf("hint=%q, want duration terminated by '. '", hint)
	}
	d, err := time.ParseDuration(rest[:end])
	if err != nil {
		t.Fatalf("parsing timeout duration from hint %q: %v", hint, err)
	}
	if d < minD || d > maxD {
		t.Errorf("timeout duration = %v, want [%v, %v] (hint=%q)", d, minD, maxD, hint)
	}
}

func assertTimedOutJobPayload(t *testing.T, sink *recordingSink, toolName string) {
	t.Helper()
	var ended *core.JobEndedRecord
	for _, rec := range sink.allRecords() {
		if e, ok := rec.(*core.JobEndedRecord); ok && e.Tool == toolName {
			ended = e
		}
	}
	if ended == nil {
		t.Fatalf("the log holds no job.ended record for %s", toolName)
	}
	if ended.Outcome != core.OutcomeError || !ended.TimedOut {
		t.Fatalf("job.ended outcome=%s timed_out=%v; want error/timed_out", ended.Outcome, ended.TimedOut)
	}
	var obs map[string]any
	if err := json.Unmarshal([]byte(ended.Text), &obs); err != nil {
		t.Fatalf("decoding job.ended text %q: %v", ended.Text, err)
	}
	if obs["timed_out"] != true {
		t.Errorf("job.ended payload timed_out=%v, want true: %s", obs["timed_out"], ended.Text)
	}
	hint, _ := obs["hint"].(string)
	assertTimeoutDurationInRange(t, hint, 150*time.Millisecond, 10*time.Second)
	var delivered string
	for _, m := range sink.messages() {
		if m.Origin == core.OriginJob && len(m.Content) > 0 && strings.Contains(m.Content[0].Text, `tool="`+toolName+`"`) {
			delivered = m.Content[0].Text
		}
	}
	if delivered == "" {
		t.Fatalf("no delivered job message found for %s", toolName)
	}
	if !strings.Contains(delivered, `"timed_out": true`) {
		t.Errorf("delivered message does not report timed_out: true: %s", delivered)
	}
	if !strings.Contains(delivered, "timed out after ") {
		t.Errorf("delivered message does not report timeout duration: %s", delivered)
	}
}

// TestBashJobTimeoutReportsTimedOutAndDuration verifies that a background bash
// job killed by the session job timeout delivers timed_out: true and the
// elapsed/configured timeout duration to the model.
func TestBashJobTimeoutReportsTimedOutAndDuration(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "bash_to", Name: "bash", Arguments: []byte(`{"command":"sleep 30","background":true}`)}}},
		{text: "timed out"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s-bash-to",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithJobs(core.JobOptions{Timeout: 200 * time.Millisecond}))

	if _, err := s.Prompt(context.Background(), "run slow bash"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	assertTimedOutJobPayload(t, sink, "bash")
}

// TestCLIRegistryJobTimeoutReportsTimedOutAndDuration verifies that a
// backgrounded CLI registry entry tool killed by the session job timeout
// delivers timed_out: true and the timeout duration to the model.
func TestCLIRegistryJobTimeoutReportsTimedOutAndDuration(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "slow")
	if err := os.WriteFile(script, []byte("exec sleep 30\n"), 0o755); err != nil {
		t.Fatalf("writing script: %v", err)
	}
	body, err := json.Marshal(map[string]any{"version": 1, "tools": map[string]any{
		"slow_await": map[string]any{
			"description": "Wait for a long time",
			"command":     []string{pooexec.BashPath(), script},
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
	}})
	if err != nil {
		t.Fatalf("encoding manifest: %v", err)
	}
	manifestDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(manifestDir, "registry.json"), body, 0o600); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	catalog, err := cliregistry.Load(manifestDir)
	if err != nil {
		t.Fatalf("loading registry: %v", err)
	}
	direct := cliregistry.NewCall(catalog).Tools()
	if len(direct) != 1 {
		t.Fatalf("got %d direct tools, want 1", len(direct))
	}

	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "cli_to", Name: "slow_await", Arguments: []byte(`{"background":true}`)}}},
		{text: "timed out"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"slow_await": direct[0]},
		ToolOrder:  []string{"slow_await"},
		Sink:       sink,
		SessionID:  "s-cli-to",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithJobs(core.JobOptions{Timeout: 200 * time.Millisecond}))

	if _, err := s.Prompt(context.Background(), "run slow cli"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	assertTimedOutJobPayload(t, sink, "slow_await")
}
