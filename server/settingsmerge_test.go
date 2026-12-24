package server_test

import (
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// A session's working directory gets the user's settings with its own
// project's merged over them: the project names only a role.
func TestProjectRuntimeMergesUserAndProjectSettings(t *testing.T) {
	opts := sharedOptions(t)
	dir, err := config.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	projectFile(t, filepath.Join(dir, "settings.yaml"), `version: 1
endpoints:
  user: {endpoint: 'http://localhost:4000/v1'}
models:
  from-user: {endpoint: user, model_id: from-user, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
`)
	project := t.TempDir()
	projectFile(t, filepath.Join(project, ".poo", "settings.yaml"), "version: 1\nroles: {chat: from-user}\nsession: {mode: ephemeral}\n")
	s := startShared(t, opts)
	sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: project}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpening(t, sess, info)
	if info.Models.Chat != "from-user" {
		t.Fatalf("chat model %q, want the user's", info.Models.Chat)
	}
}
