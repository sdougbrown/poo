package config_test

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

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
)

// buildFakeCLI builds the scripted Claude Code double the cli_agent
// seam runs against. The fake is a binary because the seam's whole job
// is to own a process: the test proves what the build composes, not
// what a function returns.
func buildFakeCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "fakeclaude")
	cmd := osexec.Command("go", "build", "-o", binary, "../provider/claudeagent/testdata/fakeclaude")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake CLI: %v\n%s", err, out)
	}
	return binary
}

// sink is the smallest record sink a session test runs with.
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

// TestACLIAgentModelRunsAgainstATestBinary covers the seam end to end:
// the settings name a model on the cli_agent API whose endpoint carries
// the executable's path, the build composes the CLI transport for it,
// and a session through that transport settles the run on the CLI's
// answer. The executable is the scripted fake, so the test needs no
// real CLI and no login.
func TestACLIAgentModelRunsAgainstATestBinary(t *testing.T) {
	fake := buildFakeCLI(t)
	settingsYAML := "version: 1\n" +
		"endpoints:\n" +
		"  claude:\n" +
		"    endpoint: " + fake + "\n" +
		"    skip_probe: true\n" +
		"models:\n" +
		"  cli-agent:\n" +
		"    endpoint: claude\n" +
		"    model_id: opus\n" +
		"    api: cli_agent\n" +
		"    ops: [chat]\n" +
		"    context_limit: 32768\n" +
		"roles:\n" +
		"  chat: cli-agent\n"
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	tr, err := runtime.Transport(model)
	if err != nil {
		t.Fatalf("building the transport: %v", err)
	}

	rec := &sink{}
	s, err := core.New(core.Options{
		Transport:    tr,
		Sink:         rec,
		SessionID:    "s1",
		Model:        model,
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
	for i := 0; i < 250 && !rec.contains("I have seen 1 of your messages"); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !rec.contains("I have seen 1 of your messages") {
		t.Error("the session log holds no answer from the CLI")
	}
}

// TestTheEntrypointEnvironmentOverridesTheEndpointPath covers the seam's
// precedence: POO_CLAUDE_PATH wins over the endpoint's executable path,
// which is how an operator retargets every cli_agent model at once.
func TestTheEntrypointEnvironmentOverridesTheEndpointPath(t *testing.T) {
	fake := buildFakeCLI(t)
	t.Setenv("POO_CLAUDE_PATH", fake)
	settingsYAML := "version: 1\n" +
		"endpoints:\n" +
		"  claude:\n" +
		"    endpoint: /no/such/binary\n" +
		"    skip_probe: true\n" +
		"models:\n" +
		"  cli-agent:\n" +
		"    endpoint: claude\n" +
		"    model_id: opus\n" +
		"    api: cli_agent\n" +
		"    ops: [chat]\n" +
		"    context_limit: 32768\n" +
		"roles:\n" +
		"  chat: cli-agent\n"
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	tr, err := runtime.Transport(model)
	if err != nil {
		t.Fatalf("building the transport: %v", err)
	}
	r, _, err := tr.Stream(context.Background(), core.ChatRequest{
		SessionID: "s1",
		Messages: []core.Message{{
			Role:    "user",
			Content: []core.ContentBlock{{Kind: core.ContentText, Text: "hello"}},
		}},
	})
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	if got := textOfDrain(t, r); got != "I have seen 1 of your messages" {
		t.Errorf("the answer is %q, want the fake's reply through the env override", got)
	}
}

// textOfDrain reads a stream to its end and joins its text deltas.
func textOfDrain(t *testing.T, r core.StreamReader) string {
	t.Helper()
	var parts []string
	for {
		item, err := r.Next()
		if err != nil {
			r.Close()
			return strings.Join(parts, "")
		}
		if item.Kind == "delta" && item.Delta != nil && item.Delta.Kind == "text" {
			parts = append(parts, item.Delta.Text)
		}
	}
}
