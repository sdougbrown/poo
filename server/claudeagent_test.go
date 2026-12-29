package server_test

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func buildServerFakeCLI(t *testing.T) string {
	t.Helper()
	name := "fakeclaude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := osexec.Command("go", "build", "-o", binary, "../provider/claudeagent/testdata/fakeclaude")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake CLI: %v\n%s", err, out)
	}
	return binary
}

func TestConfigureSameClaudeModelKeepsTheCLIProcess(t *testing.T) {
	ctx := context.Background()
	fake := buildServerFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_CLAUDE_REPLY", "pong")
	document := "version: 1\n" +
		"endpoints:\n" +
		"  claude-agent:\n" +
		"    command: " + strconv.Quote(fake) + "\n" +
		"    skip_probe: true\n" +
		"models:\n" +
		"  opus:\n" +
		"    endpoint: claude-agent\n" +
		"    model_id: opus\n" +
		"    api: cli_agent\n" +
		"    context_limit: 200000\n" +
		"roles:\n" +
		"  chat: opus\n"
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	srv := newServer(t, settings)
	sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "ephemeral"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing store: %v", err)
		}
	}()

	run := func() {
		t.Helper()
		if _, err := sess.Prompt(ctx, "hello"); err != nil {
			t.Fatalf("prompting: %v", err)
		}
		res, err := sess.Wait(ctx)
		if err != nil {
			t.Fatalf("waiting: %v", err)
		}
		if res.Reason != core.ReasonEndTurn {
			t.Fatalf("settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
		}
	}
	run()
	if _, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{Chat: "opus"},
	}); err != nil {
		t.Fatalf("reconfiguring the same model: %v", err)
	}
	run()

	raw, err := os.ReadFile(filepath.Join(state, "launches.jsonl"))
	if err != nil {
		t.Fatalf("reading launches: %v", err)
	}
	launches := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			launches++
		}
	}
	if launches != 1 {
		t.Errorf("CLI launches = %d, want 1 across both turns", launches)
	}
}
