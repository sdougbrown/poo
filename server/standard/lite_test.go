package standard_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/lite"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/server/standard"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestLinkedProfilesIncludesLiteWithoutCodegraph(t *testing.T) {
	found, err := profile.Find(standard.LinkedProfiles(), lite.Name)
	if err != nil {
		t.Fatalf("lite is not linked: %v", err)
	}
	want := []string{"bash", "read", "grep", "history", "edit", "write"}
	if !slices.Equal(found.Tools, want) {
		t.Fatalf("lite tools = %v, want %v", found.Tools, want)
	}
	if found.HasTool("codegraph") {
		t.Error("lite offers codegraph, want it omitted")
	}
}

func TestLiteSessionOffersOnlyItsToolsAndCoreTools(t *testing.T) {
	const fixture = `
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
roles:
  chat: test-model
session:
  mode: ephemeral
`
	settings, err := config.Parse([]byte(fixture), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	srv, err := server.New(standard.Options(settings, config.Overrides{}, dir, core.BuildInfo{}))
	if err != nil {
		t.Fatal(err)
	}
	sess, info, err := srv.Create(t.Context(), protocol.CreateParams{
		Profile: lite.Name, Mode: "ephemeral", WorkingDir: dir,
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sess.Close()
		_ = info.Release()
	}()
	got := make([]string, 0, len(info.Tools))
	for _, tool := range info.Tools {
		got = append(got, tool.Name)
	}
	want := []string{"bash", "read", "grep", "history", "edit", "write", "jobs", "cancel_job", "subscribe_feed", "scripts"}
	if !slices.Equal(got, want) {
		t.Fatalf("lite session tools = %v, want %v", got, want)
	}
	for _, gone := range []string{"patch", "fetch", "codemode", "codegraph"} {
		if slices.Contains(got, gone) {
			t.Errorf("lite session offers %s, want it omitted", gone)
		}
	}

	state := sess.PromptState()
	for _, name := range []string{"tools.patch", "tools.fetch", "tools.codemode", "tools.codegraph"} {
		if slices.Contains(state.Sections, name) {
			t.Errorf("lite prompt sections = %v, want %s omitted", state.Sections, name)
		}
	}
	for _, heading := range []string{"Patch:", "Fetch:", "Codemode:", "Codegraph:"} {
		if strings.Contains(state.Text, heading) {
			t.Errorf("lite prompt contains unlinked tool section %q", heading)
		}
	}
	for _, heading := range []string{"Bash:", "Read:", "Grep:", "History:", "Edit:", "Write:"} {
		if !strings.Contains(state.Text, heading) {
			t.Errorf("lite prompt is missing linked tool section %q", heading)
		}
	}
}
