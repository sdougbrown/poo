package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// reasoningModel returns a chat model that takes the low and high effort
// levels.
func reasoningModel(id string) config.Model {
	return config.Model{
		Endpoint:        "grace",
		ModelID:         id,
		API:             "chat_completions",
		ToolsMode:       "native",
		Ops:             []string{"chat"},
		Inputs:          []string{"text"},
		ContextLimit:    32768,
		Reasoning:       &core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"low", "high"},
	}
}

// writeServerRolesFile writes a roles file for the server tests.
func writeServerRolesFile(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "roles.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestServedRolesFollowTheExactProfileAndTheWireModel covers profile
// selection: the roles file's entry for the requested profile applies,
// another profile does not get it, and the wire's model override sits
// above both.
func TestServedRolesFollowTheExactProfileAndTheWireModel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	settings.Models["other-model"] = reasoningModel("other-model")
	settings.Profiles = map[string]config.ProfileSettings{
		"reviewer": {Base: search.Name},
	}
	settings.RolesFile = writeServerRolesFile(t, dir, `roles:
  chat: chat-model
profiles:
  search:
    roles:
      chat: other-model
  reviewer:
    roles:
      chat: decider-model
`)
	srv := newServer(t, settings)

	create := func(t *testing.T, params protocol.CreateParams) *core.Session {
		t.Helper()
		params.WorkingDir = dir
		params.SessionDir = t.TempDir()
		sess, info, err := srv.Create(ctx, params, wire.FactoryEnv{Client: silentClient{}})
		if err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		t.Cleanup(func() {
			_ = sess.Close()
			_ = info.Release()
		})
		return sess
	}

	if got := create(t, protocol.CreateParams{Profile: "reviewer"}).ChatModel().Name; got != "decider-model" {
		t.Errorf("the reviewer's chat model is %q, want the profile entry", got)
	}
	if got := create(t, protocol.CreateParams{Profile: search.Name}).ChatModel().Name; got != "other-model" {
		t.Errorf("the search profile's chat model is %q, want its own entry", got)
	}
	if got := create(t, protocol.CreateParams{
		Profile: "reviewer",
		Models:  &protocol.ModelRoles{Chat: "chat-model"},
	}).ChatModel().Name; got != "chat-model" {
		t.Errorf("the wire's chat model is %q, want the request's model above the profile", got)
	}
}

// TestAChangedRolesFileDoesNotSwitchAResumedSession covers the recorded
// launch: the session keeps the chat model and reasoning level it started
// with, even after the roles file names another model and level.
func TestAChangedRolesFileDoesNotSwitchAResumedSession(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	settings.Models["chat-model"] = reasoningModel("chat-model")
	settings.Models["other-model"] = reasoningModel("other-model")
	rolesPath := writeServerRolesFile(t, dir, `roles:
  chat: chat-model
reasoning:
  chat: low
`)
	settings.RolesFile = rolesPath
	first := newServer(t, settings)

	sess, info, err := first.Create(ctx, protocol.CreateParams{
		Profile:    search.Name,
		WorkingDir: dir,
		SessionDir: dir,
	}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if got := sess.ChatModel().Name; got != "chat-model" {
		t.Fatalf("the new session's chat model is %q, want the roles file's", got)
	}
	if got := sess.ReasoningLevel(); got != "low" {
		t.Fatalf("the new session's reasoning is %q, want the roles file's", got)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	if err := info.Release(); err != nil {
		t.Fatal(err)
	}

	writeServerRolesFile(t, dir, `roles:
  chat: other-model
reasoning:
  chat: high
`)
	second := newServer(t, settings)
	resumed, resumedInfo, err := second.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("resuming the session: %v", err)
	}
	defer resumedInfo.Release()
	defer resumed.Close()
	if got := resumed.ChatModel().Name; got != "chat-model" {
		t.Errorf("the resumed session's chat model is %q, want the recorded one", got)
	}
	if got := resumed.ReasoningLevel(); got != "low" {
		t.Errorf("the resumed session's reasoning is %q, want the recorded one", got)
	}
}

func TestLoadRestoresLastChatSwitch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	settings := servedSettings(t, search.Name, `{"chat":"chat-model"}`)
	requests := make(chan string, 1)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		select {
		case requests <- r.URL.Path + " " + body.Model:
		default:
			t.Error("unexpected extra request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer endpoint.Close()
	settings.Endpoints["grace"] = config.Endpoint{Endpoint: endpoint.URL + "/opening/v1"}
	settings.Endpoints["other"] = config.Endpoint{Endpoint: endpoint.URL + "/selected/v1"}
	settings.Models["second"] = reasoningModel("second")
	last := reasoningModel("last")
	last.Endpoint = "other"
	settings.Models["last"] = last
	first := newServer(t, settings)
	env := wire.FactoryEnv{Client: silentClient{}}
	sess, info, err := first.Create(ctx, protocol.CreateParams{Profile: search.Name, WorkingDir: dir, SessionDir: dir}, env)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"second", "last"} {
		if _, err := first.Configure(ctx, sess, protocol.ConfigureParams{Models: &protocol.ModelRoles{Chat: name}}); err != nil {
			t.Fatal(err)
		}
	}
	params := protocol.LoadParams{SessionID: sess.ID(), SessionDir: dir}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	if err := info.Release(); err != nil {
		t.Fatal(err)
	}
	resumed, loaded, err := newServer(t, settings).Load(ctx, params, env)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Release()
	defer resumed.Close()
	if got := resumed.ChatModel(); got.Name != "last" || got.ModelID != "last" || loaded.Models.Chat != "last" {
		t.Fatalf("resumed %q (%q), advertised %q; want last", got.Name, got.ModelID, loaded.Models.Chat)
	}
	if _, err := resumed.Prompt(ctx, "again"); err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-requests:
		if got != "/selected/v1/chat/completions last" {
			t.Fatalf("unexpected resumed request: %s", got)
		}
	default:
		t.Fatal("no resumed request")
	}
}

// TestANewSessionUnderAProfileGetsThatProfilesRoles covers the server's
// per-profile runtime: a session created under a profile builds with the
// profile's roles file entry, not the default runtime's.
func TestANewSessionUnderAProfileGetsThatProfilesRoles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	settings.Models["other-model"] = reasoningModel("other-model")
	settings.Profiles = map[string]config.ProfileSettings{
		"reviewer": {Base: search.Name},
	}
	rolesPath := writeServerRolesFile(t, dir, `roles:
  chat: chat-model
profiles:
  reviewer:
    roles:
      chat: other-model
`)
	settings.RolesFile = rolesPath
	srv := newServer(t, settings)
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Profile:    "reviewer",
		WorkingDir: dir,
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer info.Release()
	defer sess.Close()
	if got := sess.ChatModel().Name; got != "other-model" {
		t.Errorf("the reviewer's chat model is %q, want the profile's entry", got)
	}
}
