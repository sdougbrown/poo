package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/base"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/sqlite"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// servedSettings returns the settings a served session is built from:
// the named profile, a logged session, and the models the tests pick
// between.
//
// Every endpoint's URL carries credentials, so a header that writes a
// catalog model as it stands is visible.
func servedSettings(t *testing.T, profile, roles string) *config.Settings {
	t.Helper()
	document := `{
  "version": 1,
  "profile": "` + profile + `",
  "session": {"mode": "logged"},
  "endpoints": {
    "grace": {"endpoint": "http://user:secret@grace:4000/v1", "api_key_env": "POO_TEST_KEY"}
  },
  "models": {
    "chat-model": {"endpoint": "grace", "model_id": "chat-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "inputs": ["text"], "context_limit": 32768},
    "decider-model": {"endpoint": "grace", "model_id": "decider-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat", "systemone", "decisions"], "inputs": ["text"], "context_limit": 8192},
    "other-decider": {"endpoint": "grace", "model_id": "other-decider", "api": "chat_completions", "tools_mode": "native", "ops": ["chat", "systemone", "decisions"], "inputs": ["text"], "context_limit": 8192}
  },
  "roles": ` + roles + `
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return settings
}

// newServer builds the server the tests create sessions on.
func newServer(t *testing.T, settings *config.Settings) *server.Server {
	t.Helper()
	srv, err := server.New(testServerOptions(t, settings))
	if err != nil {
		t.Fatalf("building the server: %v", err)
	}
	return srv
}

func testServerOptions(t *testing.T, settings *config.Settings) server.Options {
	t.Helper()
	return server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools: map[string]config.ToolFactory{
			"read":    func(config.ToolOptions) core.Tool { return read.New() },
			"grep":    func(config.ToolOptions) core.Tool { return grep.New() },
			"history": func(config.ToolOptions) core.Tool { return history.New() },
		},
		Profiles: []profile.Profile{search.Profile()},
		Build:    core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	}
}

func TestCreatingWithHandshakeProfileReusesLaunchTools(t *testing.T) {
	opts := testServerOptions(t, servedSettings(t, "", `{"chat":"chat-model"}`))
	builds := 0
	opts.SessionTools = func(*config.Runtime) error {
		builds++
		return nil
	}
	srv, err := server.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	sess, _, err := srv.Create(t.Context(), protocol.CreateParams{Profile: srv.DefaultProfile(), Mode: "ephemeral"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if builds != 1 {
		t.Fatalf("session tools installed %d times, want once", builds)
	}
}

// silentClient is a wire client that is connected but answers nothing:
// it did not declare the permission_answers capability, so the asker
// chain never asks it.
type silentClient struct{}

func (silentClient) Connected() bool { return true }
func (silentClient) PermissionAnswers() bool {
	return false
}
func (silentClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	return perm.DecisionDefer, nil
}

// answeringClient is a wire client that declared the permission_answers
// capability.
type answeringClient struct{}

func (answeringClient) Connected() bool { return true }
func (answeringClient) PermissionAnswers() bool {
	return true
}
func (answeringClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	return perm.DecisionDefer, nil
}

// TestAServedSessionTellsAClientThatCannotAnswerWhyItsAsksFallBack
// covers the session warning a served factory builds: a client that is
// connected but did not declare the permission_answers capability reads
// one warning with its session, and a client that declared it reads
// none.
func TestAServedSessionTellsAClientThatCannotAnswerWhyItsAsksFallBack(t *testing.T) {
	tests := []struct {
		name     string
		client   perm.Client
		wantAsks bool
	}{
		{
			name:     "a client that did not declare the capability",
			client:   silentClient{},
			wantAsks: true,
		},
		{
			name:     "a client that declared the capability",
			client:   answeringClient{},
			wantAsks: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
			// The policy asks about every side-effecting call, so the
			// chain's wire asker is what would answer it.
			ask := "ask"
			settings.Permission.Unmatched = &ask
			srv := newServer(t, settings)
			sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
				Mode:       "logged",
				SessionDir: t.TempDir(),
			}, wire.FactoryEnv{Client: test.client})
			if err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			defer func() {
				if err := sess.Close(); err != nil {
					t.Errorf("closing the session: %v", err)
				}
				if err := info.Release(); err != nil {
					t.Errorf("releasing the store: %v", err)
				}
			}()

			if got := len(info.Warnings); (test.wantAsks && got != 1) || (!test.wantAsks && got != 0) {
				t.Fatalf("the session carried %d warnings (%v), want %d", got, info.Warnings, map[bool]int{true: 1, false: 0}[test.wantAsks])
			}
			if test.wantAsks {
				warning := info.Warnings[0]
				if !strings.Contains(warning, "permission_answers") {
					t.Errorf("the warning is %q, want it to name the capability", warning)
				}
			}
		})
	}
}

// TestALoadedSessionTellsAClientThatCannotAnswerWhyItsAsksFallBack
// covers the load path's session warning: a client that is connected
// but did not declare the permission_answers capability reads the
// warning with the session it loads, too.
func TestALoadedSessionTellsAClientThatCannotAnswerWhyItsAsksFallBack(t *testing.T) {
	ctx := context.Background()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	// The policy asks about every side-effecting call, so the chain's
	// wire asker is what would answer it.
	ask := "ask"
	settings.Permission.Unmatched = &ask
	srv := newServer(t, settings)
	dir := t.TempDir()
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
	}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	loaded, info, err := srv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	defer func() {
		if err := loaded.Close(); err != nil {
			t.Errorf("closing the loaded session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()

	if got := len(info.Warnings); got != 1 {
		t.Fatalf("the loaded session carried %d warnings (%v), want one", got, info.Warnings)
	}
	if warning := info.Warnings[0]; !strings.Contains(warning, "permission_answers") {
		t.Errorf("the warning is %q, want it to name the capability", warning)
	}
}

// TestALoadInTheEphemeralModeRefusesARecordedSession covers the process
// that serves no recorded session: a load in the ephemeral mode answers
// the unsupported-mode refusal, not the store's not-found failure.
func TestALoadInTheEphemeralModeRefusesARecordedSession(t *testing.T) {
	ctx := context.Background()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	srv := newServer(t, settings)
	dir := t.TempDir()
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	mode := "ephemeral"
	settings.Session.Mode = &mode
	ephemeral := newServer(t, settings)
	_, _, err = ephemeral.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
	if errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("the ephemeral load of a recorded session is %v, want the unsupported-mode refusal", err)
	}
	var failure *config.Error
	if !errors.As(err, &failure) || failure.Code != config.CodeUnsupported {
		t.Fatalf("the ephemeral load of a recorded session is %v, want the unsupported-mode refusal", err)
	}
	if failure.Field != "session.mode" {
		t.Errorf("the refusal's field is %q, want session.mode", failure.Field)
	}
}

// TestALoadOfAMissingDirectoryCreatesNothing covers the load's read-only
// failure: a directory that holds no session is the store's not-found
// failure, and the load does not create the directory.
func TestALoadOfAMissingDirectoryCreatesNothing(t *testing.T) {
	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	dir := filepath.Join(t.TempDir(), "not-there")
	_, _, err := srv.Load(context.Background(), protocol.LoadParams{SessionID: "s1", SessionDir: dir}, wire.FactoryEnv{})
	if !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("the load of a missing directory is %v, want %v", err, session.ErrSessionNotFound)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the load created the missing directory: %v", err)
	}
}

// TestALoadOfADirectoryItCannotStatCarriesTheStoreFailure covers the
// load's probe failure: a directory path that runs through a regular
// file is the store's own failure, not the internal one, so the wire
// carries the store's code for it.
func TestALoadOfADirectoryItCannotStatCarriesTheStoreFailure(t *testing.T) {
	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	_, _, err := srv.Load(context.Background(), protocol.LoadParams{
		SessionID:  "s1",
		SessionDir: filepath.Join(file, "sub"),
	}, wire.FactoryEnv{})
	code, _ := session.CodeOf(err)
	if code != session.CodeStoreError {
		t.Fatalf("the load of an unstattable directory is %v, want the store failure", err)
	}
}

// TestALoadRefusesAnInvalidSessionID covers the load's validation: an id
// that would name outside the session's directory is refused before any
// store is opened.
func TestALoadRefusesAnInvalidSessionID(t *testing.T) {
	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	dir := filepath.Join(t.TempDir(), "not-there")
	_, _, err := srv.Load(context.Background(), protocol.LoadParams{SessionID: "../x", SessionDir: dir}, wire.FactoryEnv{})
	if !errors.Is(err, session.ErrInvalidSessionID) {
		t.Errorf("the load of an invalid id is %v, want %v", err, session.ErrInvalidSessionID)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the load opened a store for an invalid id: %v", err)
	}
}

// TestACreateInAModeTheProcessDoesNotServe covers the create's refusal:
// a mode the process does not serve carries the unsupported-mode
// failure, the same refusal the load gives, not the internal one.
func TestACreateInAModeTheProcessDoesNotServe(t *testing.T) {
	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	_, _, err := srv.Create(context.Background(), protocol.CreateParams{Mode: "quantum"}, wire.FactoryEnv{})
	var failure *config.Error
	if !errors.As(err, &failure) || failure.Code != config.CodeUnsupported {
		t.Fatalf("the create in an unserved mode is %v, want the unsupported-mode refusal", err)
	}
	if failure.Field != "session.mode" {
		t.Errorf("the refusal's field is %q, want session.mode", failure.Field)
	}
}

// The handshake names the default profile, and it is the profile a
// session whose params name none runs under.
func TestTheHandshakeNamesTheDefaultProfile(t *testing.T) {
	// The settings name no profile, so the binary's own default runs.
	srv := newServer(t, servedSettings(t, "", `{"chat": "chat-model"}`))
	if got := srv.DefaultProfile(); got == "" {
		t.Fatal("the server names no default profile")
	}
	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
		Mode:       "logged",
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()

	meta, err := session.MetadataOf(info.SessionDir, sess.ID())
	if err != nil {
		t.Fatalf("reading the header: %v", err)
	}
	if got := srv.DefaultProfile(); got != meta.Profile {
		t.Errorf("the default profile is %q, want the %q profile the session ran under", got, meta.Profile)
	}
}

// TestTheServedHeaderRecordsTheDeciderTheSessionRunsWith covers the
// header a served logged session writes: it names the decision model
// the session runs with, whether the settings named it or the request
// did, and it names it the way the log names a model.
func TestTheServedHeaderRecordsTheDeciderTheSessionRunsWith(t *testing.T) {
	settingsRoles := `{"chat": "chat-model", "decider": "decider-model"}`
	tests := []struct {
		name   string
		roles  string
		models *protocol.ModelRoles
		want   string
	}{
		{
			name:  "the settings' decider",
			roles: settingsRoles,
			want:  "decider-model",
		},
		{
			name:   "the request's decider",
			roles:  settingsRoles,
			models: &protocol.ModelRoles{Decider: "other-decider"},
			want:   "other-decider",
		},
		{
			name:  "no decider",
			roles: `{"chat": "chat-model"}`,
			want:  "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newServer(t, servedSettings(t, search.Name, test.roles))
			sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
				Mode:       "logged",
				SessionDir: t.TempDir(),
				Models:     test.models,
			}, wire.FactoryEnv{})
			if err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			defer func() {
				if err := sess.Close(); err != nil {
					t.Errorf("closing the session: %v", err)
				}
				if err := info.Release(); err != nil {
					t.Errorf("releasing the store: %v", err)
				}
			}()

			meta, err := session.MetadataOf(info.SessionDir, sess.ID())
			if err != nil {
				t.Fatalf("reading the header: %v", err)
			}
			used, hasDecider := sess.DeciderModel()
			if test.want == "" {
				if hasDecider {
					t.Fatalf("the session runs with the %q decider, want none", used.Name)
				}
				if meta.Roles.Decider != nil {
					t.Fatalf("the header records the %q decider, want none", meta.Roles.Decider.Name)
				}
				return
			}
			if !hasDecider {
				t.Fatalf("the session runs with no decider, want %q", test.want)
			}
			if used.Name != test.want {
				t.Fatalf("the session runs with the %q decider, want %q", used.Name, test.want)
			}
			if meta.Roles.Decider == nil {
				t.Fatalf("the header records no decider, want %q", test.want)
			}
			if got := meta.Roles.Decider.Name; got != test.want {
				t.Errorf("the header records the %q decider, want %q", got, test.want)
			}
			if got := info.Models.Decider; got != test.want {
				t.Errorf("the wire reports the %q decider, want %q", got, test.want)
			}
			// The endpoint's URL carries credentials, and the header is
			// a file a consumer reads.
			if endpoint := meta.Roles.Decider.Endpoint; strings.Contains(endpoint, "secret") {
				t.Errorf("the header writes the decider's endpoint with its credentials: %q", endpoint)
			}
		})
	}
}

// TestAServedLoggedSessionWithADeciderLoads covers the restore readers: a
// header the server wrote is the header a later serve reads back, and the
// session keeps the decider it recorded.
func TestAServedLoggedSessionWithADeciderLoads(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		models *protocol.ModelRoles
		want   string
	}{
		{
			name: "the settings' decider",
			want: "decider-model",
		},
		{
			name:   "the request's decider",
			models: &protocol.ModelRoles{Decider: "other-decider"},
			want:   "other-decider",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model", "decider": "decider-model"}`))
			dir := t.TempDir()
			sess, info, err := srv.Create(ctx, protocol.CreateParams{
				Mode:       "logged",
				SessionDir: dir,
				Models:     test.models,
			}, wire.FactoryEnv{})
			if err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			id := sess.ID()
			recorded, err := session.MetadataOf(dir, id)
			if err != nil {
				t.Fatalf("reading the header: %v", err)
			}
			if recorded.Roles.Decider == nil || recorded.Roles.Decider.Name != test.want {
				t.Fatalf("the header records the %v decider, want %q", recorded.Roles.Decider, test.want)
			}
			if err := sess.Close(); err != nil {
				t.Fatalf("closing the session: %v", err)
			}
			if err := info.Release(); err != nil {
				t.Fatalf("releasing the store: %v", err)
			}

			loaded, info, err := srv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
			if err != nil {
				t.Fatalf("loading the session: %v", err)
			}
			defer func() {
				if err := loaded.Close(); err != nil {
					t.Errorf("closing the loaded session: %v", err)
				}
				if err := info.Release(); err != nil {
					t.Errorf("releasing the store: %v", err)
				}
			}()

			used, hasDecider := loaded.DeciderModel()
			if !hasDecider || used.Name != test.want {
				t.Errorf("the loaded session runs with the %q decider, want %q", used.Name, test.want)
			}
			if got := info.Models.Decider; got != test.want {
				t.Errorf("the loaded wire reports the %q decider, want %q", got, test.want)
			}
		})
	}
}

// TestAServedSessionWhoseRecordedDeciderThisBuildCannotBuildIsIncompatible
// covers the load path's decider failure: the settings still name the model
// the header recorded, and it can no longer answer a question, so the session
// does not fit this build. A failed load leaves the session loadable.
func TestAServedSessionWhoseRecordedDeciderThisBuildCannotBuildIsIncompatible(t *testing.T) {
	ctx := context.Background()
	roles := `{"chat": "chat-model", "decider": "decider-model"}`
	srv := newServer(t, servedSettings(t, search.Name, roles))
	dir := t.TempDir()
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
		Models:     &protocol.ModelRoles{Decider: "other-decider"},
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	// The same settings, with the recorded model still named but no longer
	// serving the operation a decider needs.
	degraded := servedSettings(t, search.Name, roles)
	model := degraded.Models["other-decider"]
	model.Ops = []string{"chat"}
	degraded.Models["other-decider"] = model
	degradedSrv := newServer(t, degraded)
	_, _, err = degradedSrv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
	if !errors.Is(err, core.ErrSessionIncompatible) {
		t.Fatalf("loading the session: %v, want %v", err, core.ErrSessionIncompatible)
	}
	// The client reads which decider the session ran with, and the settings'
	// endpoint URL carries credentials.
	if !strings.Contains(err.Error(), "other-decider") {
		t.Errorf("the load failure does not name the recorded decider: %v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("the load failure carries the endpoint's credentials: %v", err)
	}

	// The store the failed load opened is released, so the session loads
	// from the settings that can still build its decider.
	loaded, info, err := srv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("loading the session after the failed load: %v", err)
	}
	defer func() {
		if err := loaded.Close(); err != nil {
			t.Errorf("closing the loaded session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()
	if used, ok := loaded.DeciderModel(); !ok || used.Name != "other-decider" {
		t.Errorf("the loaded session runs with the %q decider, want %q", used.Name, "other-decider")
	}
}

// TestTheHandshakeProfilesWriteTheTimerToolsForAToollessProfile covers the
// profile list's core tools: a profile that offers no tool of its own still
// writes the timer's job and subscribe tools.
func TestTheHandshakeProfilesWriteTheTimerToolsForAToollessProfile(t *testing.T) {
	settings := servedSettings(t, base.Name, `{"chat": "chat-model"}`)
	srv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: base.Name,
		Profiles:       []profile.Profile{base.Profile()},
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("building the server: %v", err)
	}
	encoded, err := json.Marshal(srv.Profiles())
	if err != nil {
		t.Fatalf("encoding the profiles: %v", err)
	}
	want := `[{"name":"base","tools":[{"name":"jobs","class":"read_only","background":""},{"name":"cancel_job","class":"read_only","background":""},{"name":"subscribe_feed","class":"read_only","background":""}]}]`
	if got := string(encoded); got != want {
		t.Errorf("the profiles encode as %s, want %s", got, want)
	}
}

// askingProfile is the profile a served session runs under when its
// model calls the side-effecting tool: the profile offers that tool
// alone, and every side-effecting call is asked about.
var askingProfile = profile.Profile{
	Name:      "asking",
	Tools:     []string{"test"},
	Unmatched: "ask",
}

// servedTool is a side-effecting tool the scripted model calls.
type servedTool struct{}

// Spec describes the tool.
func (servedTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "test",
		Description: "a tool the tests call",
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Class:       core.ClassSideEffecting,
	}
}

// Prepare validates the call's arguments.
func (servedTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	return servedPrepared{}, nil
}

// Call runs the tool.
func (servedTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "the tool ran"}, nil
}

// servedPrepared is a validated call of the served tool.
type servedPrepared struct{}

// Summary describes the call.
func (servedPrepared) Summary() string { return "the test tool" }

// askOnlyClient is a wire client that declared the permission_answers
// capability and has no message seam: it answers through its Ask.
type askOnlyClient struct {
	mu sync.Mutex
	// decision is what the client answers.
	decision perm.Decision
	// asks holds the asks the client was given.
	asks []perm.Ask
}

// Connected reports whether a client is connected.
func (c *askOnlyClient) Connected() bool { return true }

// PermissionAnswers reports whether the client declared the capability.
func (c *askOnlyClient) PermissionAnswers() bool { return true }

// Ask answers the ask.
func (c *askOnlyClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asks = append(c.asks, ask)
	return c.decision, nil
}

// Asks returns the asks the client was given.
func (c *askOnlyClient) Asks() []perm.Ask {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]perm.Ask(nil), c.asks...)
}

// TestAServedSessionAsksAnAskOnlyClientThroughItsAsk covers the late
// client's fallback: a served session whose client has no message seam
// is asked through its Ask, and its decision reaches the permission
// answer.
func TestAServedSessionAsksAnAskOnlyClientThroughItsAsk(t *testing.T) {
	client := &askOnlyClient{decision: perm.DecisionAllow}
	srv, err := server.New(server.Options{
		Settings:   servedSettings(t, askingProfile.Name, `{"chat": "chat-model"}`),
		WorkingDir: t.TempDir(),
		Profiles:   []profile.Profile{askingProfile},
		Tools: map[string]config.ToolFactory{
			"test": func(config.ToolOptions) core.Tool { return servedTool{} },
		},
		Build: core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("building the server: %v", err)
	}
	ctx := context.Background()
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{Client: client})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()

	// The session runs on a scripted transport: the model calls the
	// side-effecting tool, then ends the run.
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
		pootest.Turn{Text: "done", Finish: "stop"},
	)
	model := core.ModelInfo{
		Name:         "chat-model",
		ModelID:      "chat-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		Inputs:       []core.Modality{core.ModalityText},
		ContextLimit: 32768,
		Tools:        core.ToolCalling{Mode: core.ToolsNative},
	}
	if _, err := sess.SetModel(model, transport); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if _, err := sess.Prompt(ctx, "hi"); err != nil {
		t.Fatalf("the prompt failed: %v", err)
	}
	if _, err := sess.Wait(ctx); err != nil {
		t.Fatalf("the run failed: %v", err)
	}

	// The client was asked through its Ask, and its allowance answered
	// the ask, so the tool ran.
	asks := client.Asks()
	if len(asks) != 1 {
		t.Fatalf("the client was asked %d times, want once", len(asks))
	}
	if asks[0].Tool != "test" {
		t.Errorf("the ask names the tool %q, want the test tool", asks[0].Tool)
	}
	line := theAnsweredLine(t, info.SessionDir, sess.ID())
	if !strings.Contains(line, `"decision":"allow"`) {
		t.Errorf("the answered record says %s, want the client's allowance", line)
	}
	if strings.Contains(line, `"message"`) {
		t.Errorf("the answered record carries a message: %s", line)
	}
}

// theAnsweredLine returns the permission.answered line of a session's
// log.
func theAnsweredLine(t *testing.T, dir, sessionID string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, sessionID+".jsonl"))
	if err != nil {
		t.Fatalf("reading the session log: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, `"permission.answered"`) {
			return line
		}
	}
	t.Fatal("the log holds no answered record")
	return ""
}

// TestTheSettingsDocCarriesNoKeys covers the redaction: the settings
// document a wire client reads holds no endpoint key — neither the
// environment variable's value nor a literal the settings or an import
// carry — and the URLs stay redacted too.
func TestTheSettingsDocCarriesNoKeys(t *testing.T) {
	document := servedSettings(t, "search", `{"chat": "chat-model"}`)
	grace := document.Endpoints["grace"]
	grace.APIKey = "literal-key-123"
	document.Endpoints["grace"] = grace
	document.Tools.Env.Set = map[string]string{"POO_TEST_TOOL_TOKEN": "tool-token-456"}
	srv := newServer(t, document)

	doc, err := srv.Settings(context.Background())
	if err != nil {
		t.Fatalf("the settings document failed: %v", err)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding the settings: %v", err)
	}
	if strings.Contains(string(encoded), "literal-key-123") || strings.Contains(string(encoded), "secret") {
		t.Errorf("the settings document carries a key:\n%s", encoded)
	}
	if strings.Contains(string(encoded), "tool-token-456") {
		t.Errorf("the settings document carries a set value:\n%s", encoded)
	}
}

// reasonedSettings returns the settings a reasoning test is built from:
// a chat model that takes three levels, a model that takes two it does not
// share, and a model that controls no reasoning.
func reasonedSettings(t *testing.T) *config.Settings {
	t.Helper()
	document := `{
  "version": 1,
  "profile": "` + search.Name + `",
  "session": {"mode": "logged"},
  "endpoints": {"grace": {"endpoint": "http://grace:4000/v1"}},
  "models": {
    "chat-model": {"endpoint": "grace", "model_id": "chat-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "context_limit": 32768,
      "reasoning": {"mode": "effort", "param": "reasoning_effort"}, "reasoning_levels": ["off", "low", "high"]},
    "sharp-model": {"endpoint": "grace", "model_id": "sharp-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "context_limit": 32768,
      "reasoning": {"mode": "effort", "param": "reasoning_effort"}, "reasoning_levels": ["off", "medium"]},
    "plain-model": {"endpoint": "grace", "model_id": "plain-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "context_limit": 32768},
    "budget-model": {"endpoint": "grace", "model_id": "budget-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "context_limit": 32768,
      "reasoning": {"mode": "budget", "param": "budget_tokens"}},
    "toggle-model": {"endpoint": "grace", "model_id": "toggle-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "context_limit": 32768,
      "reasoning": {"mode": "toggle", "param": "enable_thinking"}}
  },
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return settings
}

// TestConfigureTakesTheReasoningLevel covers session/configure's reasoning
// level: the result says what the session runs at, a level the chat model
// does not take is refused with the levels it does, and a switch takes the
// level back to one the new model takes.
func TestConfigureTakesTheReasoningLevel(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t, reasonedSettings(t))
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()

	// A level the chat model takes is the level the session runs at.
	configured, err := srv.Configure(ctx, sess, protocol.ConfigureParams{Reasoning: "high"})
	if err != nil {
		t.Fatalf("setting the level: %v", err)
	}
	if configured.Reasoning != "high" {
		t.Errorf("the configure result names the level %q, want high", configured.Reasoning)
	}

	// A level it does not take is a refusal that names the ones it does.
	_, err = srv.Configure(ctx, sess, protocol.ConfigureParams{Reasoning: "minimal"})
	if err == nil {
		t.Fatal("the configure took a level the model does not take")
	}
	if !strings.Contains(err.Error(), "off, low, high") {
		t.Errorf("the refusal is %q, want it to name the model's levels", err)
	}
	if got := sess.ReasoningLevel(); got != "high" {
		t.Errorf("the refused level left the session at %q, want high", got)
	}

	// The switch takes the level back, because the new model has no high.
	configured, err = srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{Chat: "sharp-model"},
	})
	if err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	if configured.Models.Chat != "sharp-model" {
		t.Errorf("the configure result names the model %q, want sharp-model", configured.Models.Chat)
	}
	if configured.Reasoning != "off" {
		t.Errorf("the switch left the session at the level %q, want off", configured.Reasoning)
	}

	// And the level is now the new model's to check.
	_, err = srv.Configure(ctx, sess, protocol.ConfigureParams{Reasoning: "high"})
	if err == nil {
		t.Fatal("the new model took the old model's level")
	}
	if !strings.Contains(err.Error(), "off, medium") {
		t.Errorf("the refusal is %q, want it to name the new model's levels", err)
	}

	// A combined call checks the level against the model it lands on:
	// medium is sharp-model's, so the same call that switches also
	// takes it.
	configured, err = srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models:    &protocol.ModelRoles{Chat: "sharp-model"},
		Reasoning: "medium",
	})
	if err != nil {
		t.Fatalf("switching to sharp-model at medium: %v", err)
	}
	if configured.Reasoning != "medium" {
		t.Errorf("the combined call left the level at %q, want medium", configured.Reasoning)
	}
	// And the level only the model it leaves took is refused: checked
	// against the pre-switch model, high would have been accepted.
	if _, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models:    &protocol.ModelRoles{Chat: "sharp-model"},
		Reasoning: "high",
	}); err == nil || !strings.Contains(err.Error(), "off, medium") {
		t.Errorf("the combined call's refusal is %v, want the new model's levels", err)
	}
	if got := sess.ReasoningLevel(); got != "medium" {
		t.Errorf("the refused combined call left the level at %q, want medium", got)
	}

	// A model that controls no reasoning takes no level but off.
	configured, err = srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models:    &protocol.ModelRoles{Chat: "plain-model"},
		Reasoning: "off",
	})
	if err != nil {
		t.Fatalf("switching to the plain model: %v", err)
	}
	if configured.Reasoning != "off" {
		t.Errorf("the plain model runs at the level %q, want off", configured.Reasoning)
	}
	if _, err := srv.Configure(ctx, sess, protocol.ConfigureParams{Reasoning: "low"}); err == nil {
		t.Error("the plain model took a level, want a refusal")
	}
}

// TestTheCatalogAnnouncesTheReasoningLevels covers the catalog the wire
// reports: a model's levels are what a client cycles through, and a model
// that declares none reports none.
func TestTheCatalogAnnouncesTheReasoningLevels(t *testing.T) {
	srv := newServer(t, reasonedSettings(t))
	models, err := srv.Models(context.Background(), false)
	if err != nil {
		t.Fatalf("reading the catalog: %v", err)
	}
	byName := map[string]protocol.ModelInfo{}
	for _, model := range models {
		byName[model.Name] = model
	}
	if got := strings.Join(byName["chat-model"].ReasoningLevels, ","); got != "off,low,high" {
		t.Errorf("the catalog announces the levels %q for chat-model, want off,low,high", got)
	}
	if got := byName["plain-model"].ReasoningLevels; len(got) != 0 {
		t.Errorf("the catalog announces the levels %v for a model that declares none", got)
	}
	// The mode is what a client reads to know whether a model without
	// declared levels has anything to cycle: a budget model does not.
	if got := byName["chat-model"].ReasoningMode; got != protocol.ReasoningModeEffort {
		t.Errorf("the catalog announces the mode %q for chat-model, want effort", got)
	}
	if got := byName["plain-model"].ReasoningMode; got != protocol.ReasoningModeNone {
		t.Errorf("the catalog announces the mode %q for a model that controls nothing, want none", got)
	}
	// Every control a client can act on is announced as itself: a budget
	// model reported as none would tell the repl to say the wrong thing.
	if got := byName["budget-model"].ReasoningMode; got != protocol.ReasoningModeBudget {
		t.Errorf("the catalog announces the mode %q for a budget model, want budget", got)
	}
	if got := byName["toggle-model"].ReasoningMode; got != protocol.ReasoningModeToggle {
		t.Errorf("the catalog announces the mode %q for a toggle model, want toggle", got)
	}
}

// TestTheSettingsDocNamesTheModelsFileEndpoints covers what the document describes: the
// endpoints the catalog serves. A models file declares endpoints of its own, and they are
// part of the effective configuration — a client that reads the document to learn where
// this session can send a request must see them, redacted the way the settings' are.
func TestTheSettingsDocNamesTheModelsFileEndpoints(t *testing.T) {
	dir := t.TempDir()
	models := filepath.Join(dir, "models.yaml")
	if err := os.WriteFile(models, []byte(`endpoints:
  away:
    endpoint: http://user:secret@away:4000/v1
    api_key_env: AWAY_KEY
    models:
      spark:
        context_limit: 4096
`), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	document := `{
  "version": 1,
  "profile": "` + search.Name + `",
  "session": {"mode": "logged"},
  "models_file": "` + models + `",
  "endpoints": {"grace": {"endpoint": "http://grace:4000/v1"}},
  "models": {"chat-model": {"endpoint": "grace", "model_id": "chat-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "inputs": ["text"], "context_limit": 32768}},
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("parsing the settings: %v", err)
	}
	srv := newServer(t, settings)
	doc, err := srv.Settings(context.Background())
	if err != nil {
		t.Fatalf("the settings document failed: %v", err)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding the settings: %v", err)
	}
	if !strings.Contains(string(encoded), `"away"`) {
		t.Errorf("the settings document does not name the models file's endpoint:\n%s", encoded)
	}
	if strings.Contains(string(encoded), "secret") || strings.Contains(string(encoded), "user:") {
		t.Errorf("the settings document carries the endpoint's credentials:\n%s", encoded)
	}
}

// TestASessionNamesAModelTheModelsFileDeclares covers the gate a session passes through:
// a model the models file declares is a model a session runs, so naming it must not be
// answered with ErrUnknownModel. The gate reads the catalog, which merges the file,
// rather than the settings' own map, which does not hold it.
func TestASessionNamesAModelTheModelsFileDeclares(t *testing.T) {
	dir := t.TempDir()
	models := filepath.Join(dir, "models.yaml")
	if err := os.WriteFile(models, []byte(`endpoints:
  away:
    endpoint: http://127.0.0.1:1/v1
    api_key_env: AWAY_KEY
    models:
      spark:
        context_limit: 4096
`), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	settings, err := config.Parse([]byte(`{
  "version": 1,
  "profile": "`+search.Name+`",
  "session": {"mode": "logged"},
  "models_file": "`+models+`",
  "endpoints": {"grace": {"endpoint": "http://grace:4000/v1"}},
  "models": {"chat-model": {"endpoint": "grace", "model_id": "chat-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "inputs": ["text"], "context_limit": 32768}},
  "roles": {"chat": "chat-model"}
}`), config.FormatJSON)
	if err != nil {
		t.Fatalf("parsing the settings: %v", err)
	}
	srv := newServer(t, settings)
	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
		Mode:       "ephemeral",
		Models:     &protocol.ModelRoles{Chat: "away/spark"},
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("a session naming the models file's model was refused: %v", err)
	}
	defer func() { _ = sess.Close() }()
	_ = info.Release()
}

// TestARefreshedCatalogIsWhatASessionSwitchesTo covers the list a reprobe reports:
// it is a list of models the session may switch to. The names a switch resolves
// through are built once, when the server is, so a refresh that moved only the
// catalog would show an operator a model and refuse it — the exact model the
// refresh exists to surface.
func TestARefreshedCatalogIsWhatASessionSwitchesTo(t *testing.T) {
	ctx := context.Background()
	var serving atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		list := []string{"chat-model"}
		if serving.Load() {
			list = append(list, "fresh-model")
		}
		data := make([]map[string]any, 0, len(list))
		for _, id := range list {
			data = append(data, map[string]any{"id": id, "max_model_len": 32768})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	document := `{
  "version": 1,
  "session": {"mode": "logged"},
  "endpoints": {"grace": {"endpoint": "` + server.URL + `"}},
  "models": {"chat-model": {"endpoint": "grace", "model_id": "chat-model", "ops": ["chat"], "context_limit": 32768}},
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	srv := newServer(t, settings)
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()

	// The endpoint gains a model, and the refresh reports it.
	serving.Store(true)
	models, err := srv.Models(ctx, true)
	if err != nil {
		t.Fatalf("refreshing the catalog: %v", err)
	}
	names := make([]string, 0, len(models))
	for _, model := range models {
		names = append(names, model.Name)
	}
	if !slices.Contains(names, "grace/fresh-model") {
		t.Fatalf("the refreshed catalog holds %v, want the model the endpoint reports", names)
	}

	// The model the refresh added is one the session switches to.
	configured, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{Chat: "grace/fresh-model"},
	})
	if err != nil {
		t.Fatalf("switching to the model the refresh reported: %v", err)
	}
	if configured.Models.Chat != "grace/fresh-model" {
		t.Errorf("the session runs %q, want the model the refresh reported", configured.Models.Chat)
	}
}

// durableServedSettings returns the settings a durable served session is
// built from: the named profile, the durable mode, and the named store.
func durableServedSettings(t *testing.T, profile, store string) *config.Settings {
	t.Helper()
	document := `{
  "version": 1,
  "profile": "` + profile + `",
  "session": {"mode": "durable", "durable": {"store": "` + store + `"}},
  "endpoints": {
    "grace": {"endpoint": "http://user:secret@grace:4000/v1", "api_key_env": "POO_TEST_KEY"}
  },
  "models": {
    "chat-model": {"endpoint": "grace", "model_id": "chat-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "inputs": ["text"], "context_limit": 32768}
  },
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return settings
}

// TestAServedDurableSqliteSessionLoads covers the load path over a store
// that keeps no log: a durable session lives in the sqlite store, so its
// header is read through that store and the session resumes.
func TestAServedDurableSqliteSessionLoads(t *testing.T) {
	const storeName = "server_test_sqlite"
	// The server tests are the binary that registers the durable store,
	// as poo does: the settings accept only "file" or "sqlite", and the
	// open dispatches on the resolved name.
	if err := config.RegisterStoreBackend(storeName, func(dir string, settings config.DurableSettings, build core.BuildInfo) (session.Store, error) {
		lease := sqlite.LeaseOptions{TTL: settings.LeaseTTL}
		durable := session.DurableOptions{MaxResumptions: settings.MaxResumptions}
		return sqlite.New(filepath.Join(dir, "sessions.db"), sqlite.WithBuild(build), sqlite.WithLeaseOptions(lease), sqlite.WithDurableOptions(durable))
	}); err != nil {
		t.Fatalf("registering the sqlite backend: %v", err)
	}
	settings := durableServedSettings(t, search.Name, "sqlite")
	*settings.Session.Durable.Store = storeName
	srv := newServer(t, settings)
	ctx := context.Background()
	dir := t.TempDir()

	sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "durable", SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if _, err := os.Stat(filepath.Join(dir, id+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("the sqlite session wrote a log: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	loaded, info, err := srv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	defer func() {
		if err := loaded.Close(); err != nil {
			t.Errorf("closing the loaded session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()
	if loaded.ID() != id {
		t.Errorf("the loaded session is %q, want %q", loaded.ID(), id)
	}
	if info.Mode != "durable" {
		t.Errorf("the loaded session's mode is %q, want durable", info.Mode)
	}
	// The sqlite store names its directory, so a client that resumes
	// later keeps it, as it does for a durable file session.
	if info.SessionDir != dir {
		t.Errorf("the loaded session's directory is %q, want %q", info.SessionDir, dir)
	}
}

// TestAFailedForkLeavesNoSession covers the fork whose copy is made and
// cannot be opened: the client hears of no fork, so none is left behind.
func TestAFailedForkLeavesNoSession(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// A session of a profile this binary does not offer: the copy is the
	// store's, and opening it is what fails.
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	model := core.ModelInfo{Name: "chat-model", ModelID: "chat-model", ContextLimit: 32768}
	if _, err := store.Create(ctx, &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    "sess-ghost",
			Mode:         "logged",
			WorkingDir:   dir,
			Profile:      "ghost",
			Roles:        core.ModelRoles{Chat: &model},
			Model:        core.SessionModel{ModelID: "chat-model"},
			ContextLimit: 32768,
			ToolsMode:    "native",
		},
	}); err != nil {
		t.Fatalf("writing the session: %v", err)
	}
	for _, rec := range []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: "chat-model", ToolsMode: "native"},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("writing the session: %v", err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	if _, _, err := srv.Fork(ctx, protocol.ForkParams{SessionID: "sess-ghost", SessionDir: dir}, wire.FactoryEnv{}); err == nil {
		t.Fatal("the fork was served for a profile the binary does not offer")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".jsonl") && entry.Name() != "sess-ghost.jsonl" {
			t.Errorf("the failed fork left %q behind", entry.Name())
		}
	}
}

func TestAServedDurableSqliteSessionIsForked(t *testing.T) {
	const storeName = "server_test_sqlite_fork"
	if err := config.RegisterStoreBackend(storeName, func(dir string, settings config.DurableSettings, build core.BuildInfo) (session.Store, error) {
		lease := sqlite.LeaseOptions{TTL: settings.LeaseTTL}
		durable := session.DurableOptions{MaxResumptions: settings.MaxResumptions}
		return sqlite.New(filepath.Join(dir, "sessions.db"), sqlite.WithBuild(build), sqlite.WithLeaseOptions(lease), sqlite.WithDurableOptions(durable))
	}); err != nil {
		t.Fatalf("registering the sqlite backend: %v", err)
	}
	settings := durableServedSettings(t, search.Name, "sqlite")
	*settings.Session.Durable.Store = storeName
	srv := newServer(t, settings)
	ctx := context.Background()
	dir := t.TempDir()

	sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "durable", SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	store, err := sqlite.New(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loaded, err := store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	appendTurn := func() {
		t.Helper()
		for _, rec := range []core.Record{
			&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: "chat-model", ToolsMode: "native"},
			&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
		} {
			if err := store.Append(ctx, rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	appendTurn()
	fork, branch, err := srv.Fork(ctx, protocol.ForkParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer branch.Release()
	defer fork.Close()
	if fork.ID() == id {
		t.Fatal("fork reused source id")
	}
	meta, err := store.Metadata(ctx, fork.ID())
	if err != nil || meta.Lineage == nil || meta.Lineage.SessionID != id {
		t.Fatalf("fork metadata: %+v, %v", meta, err)
	}
	t.Run("failed load discards the copy", func(t *testing.T) {
		ghost := *loaded.Records[0].(*core.SessionCreatedRecord)
		ghost.SessionID = "sess-ghost"
		ghost.Profile = "ghost"
		if _, err := store.Create(ctx, &ghost); err != nil {
			t.Fatal(err)
		}
		appendTurn()
		if _, _, err := srv.Fork(ctx, protocol.ForkParams{SessionID: ghost.SessionID, SessionDir: dir}, wire.FactoryEnv{}); !errors.Is(err, core.ErrUnknownProfile) {
			t.Fatalf("fork: %v, want unknown profile at load", err)
		}
		if list, err := store.List(ctx); err != nil || len(list) != 3 {
			t.Fatalf("sessions after failed fork: %+v, %v", list, err)
		}
	})
}

// TestAServedSessionPublishesItsPersistenceMode checks that live state names
// the mode the session was opened in: a created session and a loaded one
// read the mode their records name, not an empty identity.
func TestAServedSessionPublishesItsPersistenceMode(t *testing.T) {
	const storeName = "server_test_live_mode"
	if err := config.RegisterStoreBackend(storeName, func(dir string, settings config.DurableSettings, build core.BuildInfo) (session.Store, error) {
		lease := sqlite.LeaseOptions{TTL: settings.LeaseTTL}
		durable := session.DurableOptions{MaxResumptions: settings.MaxResumptions}
		return sqlite.New(filepath.Join(dir, "sessions.db"), sqlite.WithBuild(build), sqlite.WithLeaseOptions(lease), sqlite.WithDurableOptions(durable))
	}); err != nil {
		t.Fatalf("registering the sqlite backend: %v", err)
	}
	settings := durableServedSettings(t, search.Name, "sqlite")
	*settings.Session.Durable.Store = storeName
	srv := newServer(t, settings)
	ctx := context.Background()
	dir := t.TempDir()

	sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "durable", SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if got := sess.LiveState().Session.Mode; got != "durable" {
		t.Errorf("the created session publishes the mode %q, want durable", got)
	}
	id := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	// A request that names no mode gets the process's own, and the session
	// publishes that rather than an empty identity.
	defaulted, info, err := srv.Create(ctx, protocol.CreateParams{SessionDir: t.TempDir()}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating a session in the process's own mode: %v", err)
	}
	if got := defaulted.LiveState().Session.Mode; got != "durable" {
		t.Errorf("a session created without a mode publishes %q, want the process's durable mode", got)
	}
	if err := defaulted.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	// A durable process serves an ephemeral session too, and the session
	// publishes the mode its own header names rather than the process's.
	plain, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "ephemeral"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating an ephemeral session: %v", err)
	}
	if got := plain.LiveState().Session.Mode; got != "ephemeral" {
		t.Errorf("an ephemeral session publishes the mode %q, want ephemeral", got)
	}
	if err := plain.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	loaded, info, err := srv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	defer func() {
		if err := loaded.Close(); err != nil {
			t.Errorf("closing the loaded session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()
	if got := loaded.LiveState().Session.Mode; got != "durable" {
		t.Errorf("the loaded session publishes the mode %q, want the recorded durable mode", got)
	}
}

// The handshake announces the durable mode only when the settings'
// store name has a registered backend: a binary that links no backend
// for the name does not offer the sessions it cannot open.
func TestTheHandshakeAnnouncesDurableOnlyForARegisteredBackend(t *testing.T) {
	// "file" is built in, so a durable process over it offers the mode.
	srv := newServer(t, durableServedSettings(t, search.Name, "file"))
	if !slices.Contains(srv.Capabilities().Persistence, "durable") {
		t.Error("the capabilities do not announce durable for the built-in store")
	}

	// "sqlite" has no backend registered in this binary, so a durable
	// process over it offers no durable mode.
	srv = newServer(t, durableServedSettings(t, search.Name, "sqlite"))
	if slices.Contains(srv.Capabilities().Persistence, "durable") {
		t.Error("the capabilities announce durable for a store with no registered backend")
	}
}
