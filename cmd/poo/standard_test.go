package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestServeAndStandardEmbedderOfferTheSameProfilesAndTools(t *testing.T) {
	cli := buildTheBinary(t, nil)
	embedder := build(t, "./testdata/standard", nil)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range config.EnvOverrideNames {
		t.Setenv(name, "")
	}
	// Manifest generators are operator commands and keep the host environment.
	// The session's tool executor would scrub these declared credential names.
	t.Setenv(config.EnvCredentialEnv, strings.Join([]string{"FIXTURE_REGISTRY", "FIXTURE_FEEDS"}, string(os.PathListSeparator)))
	t.Setenv("FIXTURE_REGISTRY", `{"version":1,"tools":{"fixture-ping":{"description":"A fixture tool","command":["true"],"inputSchema":{"type":"object","properties":{},"additionalProperties":false}}}}`)
	t.Setenv("FIXTURE_FEEDS", `{"version":1,"feeds":{"fixture-feed":{"description":"A fixture feed","command":["true"],"optional":true}}}`)
	settings := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settings, []byte(standardSettings), 0o600); err != nil {
		t.Fatal(err)
	}
	cliResult := standardOffering(t, dir, cli, "serve", "--settings", settings, "--working-dir", dir)
	embedderResult := standardOffering(t, dir, embedder, settings, dir)
	for _, result := range []struct {
		name string
		got  standardOffer
	}{{"cli", cliResult}, {"embedder", embedderResult}} {
		t.Run(result.name, func(t *testing.T) {
			got := result.got
			if got.defaultProfile != "review" {
				t.Errorf("default profile = %q, want review", got.defaultProfile)
			}
			if hasOfferedTool(got.defaults, "bash") || !hasOfferedTool(got.explicit, "bash") {
				t.Errorf("review should omit bash and interactive should offer it: %v / %v", got.defaults, got.explicit)
			}
			if hasOfferedTool(got.defaults, "fixture-ping") || !hasOfferedTool(got.explicit, "fixture-ping") {
				t.Errorf("only interactive should offer the command-generated tool: %v / %v", got.defaults, got.explicit)
			}
			if !strings.Contains(got.prompt, "fixture-feed") {
				t.Error("interactive's prompt did not advertise the command-generated feed")
			}
		})
	}
	if !slices.Equal(cliResult.defaults, embedderResult.defaults) || !slices.Equal(cliResult.explicit, embedderResult.explicit) {
		t.Errorf("tool offers differ: CLI %v / %v; embedder %v / %v", cliResult.defaults, cliResult.explicit, embedderResult.defaults, embedderResult.explicit)
	}
}

type standardOffer struct {
	defaultProfile string
	defaults       []protocol.ToolInfo
	explicit       []protocol.ToolInfo
	prompt         string
}

func standardOffering(t *testing.T, dir, binary string, args ...string) standardOffer {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	conn := client.Start(stdout, stdin)
	defer func() {
		_ = stdin.Close()
		timer := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		<-conn.Done()
		if err := cmd.Wait(); err != nil {
			t.Errorf("%s: %v", binary, err)
		}
	}()
	var hello protocol.InitializeResult
	if err := conn.Call(protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersions: []int{1}}, &hello); err != nil {
		t.Fatalf("initialize %s: %v", binary, err)
	}
	create := func(profile string) protocol.SessionInfo {
		var info protocol.SessionInfo
		params := protocol.CreateParams{Profile: profile, WorkingDir: dir, SessionDir: filepath.Join(dir, "sessions")}
		if err := conn.Call(protocol.MethodSessionCreate, params, &info); err != nil {
			t.Fatalf("%s session/create profile %q: %v", binary, profile, err)
		}
		return info
	}
	defaults, explicit := create(""), create("interactive")
	var state protocol.GetResult
	if err := conn.Call(protocol.MethodSessionGet, protocol.GetParams{SessionID: explicit.SessionID}, &state); err != nil {
		t.Fatalf("%s session/get: %v", binary, err)
	}
	return standardOffer{hello.DefaultProfile, defaults.Tools, explicit.Tools, state.Prompt.Text}
}

func hasOfferedTool(tools []protocol.ToolInfo, name string) bool {
	return slices.ContainsFunc(tools, func(tool protocol.ToolInfo) bool { return tool.Name == name })
}

const standardSettings = `
version: 1
endpoints:
  fixture:
    endpoint: http://127.0.0.1:1/v1
models:
  inert:
    endpoint: fixture
    model_id: inert
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
roles:
  chat: inert
profile: review
profiles:
  review:
    base: search
  interactive:
    base: code
    cli_registry_commands:
      - [sh, -c, 'printf "%s" "$FIXTURE_REGISTRY"']
    feeds_commands:
      - [sh, -c, 'printf "%s" "$FIXTURE_FEEDS"']
`
