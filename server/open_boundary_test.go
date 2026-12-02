package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/decide"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/profile"
	"github.com/sdougbrown/poo/profile/search"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestServerCreatePreservesFamilyWarningWithOverrides checks that Create
// computes prompt.FamilyWarning before applying client PromptOverrides, so a
// replace or removal of the family section still reports the warning in
// info.Warnings as on main.
func TestServerCreatePreservesFamilyWarningWithOverrides(t *testing.T) {
	document := `{
  "version": 1,
  "profile": "family-test",
  "profiles": {
    "family-test": {"base": "search", "model_family": true}
  },
  "session": {"mode": "ephemeral"},
  "endpoints": {
    "grace": {"endpoint": "http://grace:4000/v1", "api_key_env": "POO_TEST_KEY"}
  },
  "models": {
    "chat-model": {
      "endpoint": "grace",
      "model_id": "chat-model",
      "api": "chat_completions",
      "tools_mode": "native",
      "ops": ["chat"],
      "inputs": ["text"],
      "context_limit": 32768,
      "prompt_variant": "unknown-family-variant"
    }
  },
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	srv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools: map[string]config.ToolFactory{
			"read":    func(config.ToolOptions) poo.Tool { return read.New() },
			"grep":    func(config.ToolOptions) poo.Tool { return grep.New() },
			"history": func(config.ToolOptions) poo.Tool { return history.New() },
		},
		Profiles: []profile.Profile{search.Profile()},
		Build:    poo.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	cases := []struct {
		name      string
		overrides *protocol.PromptOverrides
	}{
		{
			name:      "remove_family_section",
			overrides: &protocol.PromptOverrides{Remove: []string{"family"}},
		},
		{
			name:      "replace_prompt",
			overrides: &protocol.PromptOverrides{Replace: "custom system prompt"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
				Mode:            "ephemeral",
				PromptOverrides: tc.overrides,
			}, wire.FactoryEnv{})
			if err != nil {
				t.Fatalf("Create failed: %v", err)
			}
			defer func() {
				_ = sess.Close()
				_ = info.Release()
			}()
			found := false
			for _, w := range info.Warnings {
				if strings.Contains(w, "unknown-family-variant") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("info.Warnings = %v, want family warning mentioning unknown-family-variant", info.Warnings)
			}
		})
	}
}

type deciderAskingTool struct{}

func (deciderAskingTool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:        "ask_decider",
		Description: "asks the session's decider",
		Class:       poo.ClassReadOnly,
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (deciderAskingTool) Prepare(json.RawMessage, poo.PrepareEnv) (poo.Prepared, error) {
	return servedPrepared{}, nil
}

func (deciderAskingTool) Call(ctx context.Context, _ poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	if env.Decider != nil {
		_, _ = env.Decider.Decide(ctx, "state", "check", []decide.Question{{
			ID:           "q1",
			Instructions: "allow?",
			Kind:         decide.Bool{True: "yes", False: "no"},
		}})
	}
	return poo.ToolResult{Text: "asked"}, nil
}

// TestServerLoadWokenRunUsesRecordedDeciderNotDefault checks that a loaded
// session whose wake policy immediately starts a run sends its first decider
// ask to the recorded decider from the session header, never to the settings'
// default decider.
func TestServerLoadWokenRunUsesRecordedDeciderNotDefault(t *testing.T) {
	var mu sync.Mutex
	var askedModels []string
	firstAsk := make(chan struct{})
	var firstOnce sync.Once

	deciderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		askedModels = append(askedModels, body.Model)
		mu.Unlock()
		firstOnce.Do(func() { close(firstAsk) })
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"systemone","id":"d1","results":{}}`))
	}))
	defer deciderSrv.Close()

	document := `{
  "version": 1,
  "profile": "ask-profile",
  "session": {"mode": "logged"},
  "jobs": {"on_idle": "wake"},
  "endpoints": {
    "grace": {"endpoint": "` + deciderSrv.URL + `/v1", "api_key_env": "POO_TEST_KEY"}
  },
  "models": {
    "chat-model": {"endpoint": "grace", "model_id": "chat-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "inputs": ["text"], "context_limit": 32768},
    "decider-model": {"endpoint": "grace", "model_id": "decider-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat", "systemone", "decisions"], "inputs": ["text"], "context_limit": 8192},
    "other-decider": {"endpoint": "grace", "model_id": "other-decider", "api": "chat_completions", "tools_mode": "native", "ops": ["chat", "systemone", "decisions"], "inputs": ["text"], "context_limit": 8192}
  },
  "roles": {"chat": "chat-model", "decider": "decider-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("parse settings: %v", err)
	}
	prof := profile.Profile{
		Name:  "ask-profile",
		Tools: []string{"ask_decider"},
	}
	dir := t.TempDir()
	build := poo.BuildInfo{Name: "poo-test", Version: "0.0.1"}

	createSrv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: prof.Name,
		Tools: map[string]config.ToolFactory{
			"ask_decider": func(config.ToolOptions) poo.Tool { return deciderAskingTool{} },
		},
		Profiles: []profile.Profile{prof},
		Build:    build,
	})
	if err != nil {
		t.Fatalf("server.New (create): %v", err)
	}

	ctx := context.Background()
	sess, info, err := createSrv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
		Models:     &protocol.ModelRoles{Decider: "other-decider"},
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sessionID := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// Append an undelivered job result directly so Load's wake policy starts
	// a run immediately during activation.
	store, err := session.NewStore(dir, session.WithBuild(build))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.Load(ctx, sessionID); err != nil {
		_ = store.Close()
		t.Fatalf("store.Load: %v", err)
	}
	if err := store.Append(ctx, &poo.JobEndedRecord{
		RecordMeta: poo.NewRecordMeta("job.ended"),
		JobID:      "j1",
		Handle:     "h1",
		Tool:       "ask_decider",
		RunID:      "r-prev",
		InputID:    sessionID + "-ji1",
		Outcome:    poo.OutcomeOK,
		Text:       "done",
	}); err != nil {
		_ = store.Close()
		t.Fatalf("store.Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	tr := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{ID: "c1", Name: "ask_decider", Arguments: json.RawMessage(`{}`)}}},
		pootest.Turn{Text: "finished"},
	)
	loadSrv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: prof.Name,
		Tools: map[string]config.ToolFactory{
			"ask_decider": func(config.ToolOptions) poo.Tool { return deciderAskingTool{} },
		},
		Profiles: []profile.Profile{prof},
		Build:    build,
		SessionTools: func(r *config.Runtime) error {
			r.Options.Transport = tr
			return nil
		},
	})
	if err != nil {
		t.Fatalf("server.New (load): %v", err)
	}

	loaded, loadInfo, err := loadSrv.Load(ctx, protocol.LoadParams{
		SessionID:  sessionID,
		SessionDir: dir,
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer func() {
		_ = loaded.Close()
		_ = loadInfo.Release()
	}()

	select {
	case <-firstAsk:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for woken run to ask decider (tr.Requests=%d, live=%+v)", len(tr.Requests()), loaded.LiveState())
	}

	mu.Lock()
	got := append([]string(nil), askedModels...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatal("no decider request recorded")
	}
	if got[0] != "other-decider" {
		t.Fatalf("first decider ask reached %q, want recorded decider %q (all=%v)", got[0], "other-decider", got)
	}
	for _, m := range got {
		if m == "decider-model" {
			t.Errorf("decider ask reached settings default %q instead of recorded decider (all=%v)", m, got)
		}
	}
}

// TestServerCreateInvalidPromptOverridesStartsNoProducer checks that invalid
// prompt overrides on Create fail before any declared feed producer starts.
func TestServerCreateInvalidPromptOverridesStartsNoProducer(t *testing.T) {
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	var feedStarted atomic.Bool
	srv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools: map[string]config.ToolFactory{
			"read":    func(config.ToolOptions) poo.Tool { return read.New() },
			"grep":    func(config.ToolOptions) poo.Tool { return grep.New() },
			"history": func(config.ToolOptions) poo.Tool { return history.New() },
		},
		Profiles: []profile.Profile{search.Profile()},
		Build:    poo.BuildInfo{Name: "poo-test", Version: "0.0.1"},
		SessionTools: func(r *config.Runtime) error {
			r.Options.Feeds = append(r.Options.Feeds, poo.FeedSpec{
				Name:   "inbox",
				OnIdle: poo.OnIdleHold,
				Run: func(ctx context.Context, _ poo.FeedIO) error {
					feedStarted.Store(true)
					<-ctx.Done()
					return ctx.Err()
				},
			})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	t.Run("missing_base_file", func(t *testing.T) {
		feedStarted.Store(false)
		_, _, err := srv.Create(context.Background(), protocol.CreateParams{
			Mode:       "logged",
			SessionDir: t.TempDir(),
			PromptOverrides: &protocol.PromptOverrides{
				BaseFile: filepath.Join(t.TempDir(), "does-not-exist.md"),
			},
		}, wire.FactoryEnv{})
		var cfgErr *config.Error
		if !errors.As(err, &cfgErr) || cfgErr.Code != config.CodeInvalid {
			t.Fatalf("Create error = %v, want config.Error(invalid)", err)
		}
		if feedStarted.Load() {
			t.Error("declared feed started despite invalid base_file")
		}
	})
}

// TestServerLoadUnbuildableRecordedDeciderStartsNoProducer checks that Load
// refuses an unbuildable recorded decider before any feed producer or wake run
// starts.
func TestServerLoadUnbuildableRecordedDeciderStartsNoProducer(t *testing.T) {
	ctx := context.Background()
	roles := `{"chat": "chat-model", "decider": "decider-model"}`
	build := poo.BuildInfo{Name: "poo-test", Version: "0.0.1"}
	dir := t.TempDir()

	srv := newServer(t, servedSettings(t, search.Name, roles))
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
		Models:     &protocol.ModelRoles{Decider: "other-decider"},
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sessionID := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// Append an undelivered job result so wake would start a run if Load
	// reached activation.
	store, err := session.NewStore(dir, session.WithBuild(build))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.Load(ctx, sessionID); err != nil {
		_ = store.Close()
		t.Fatalf("store.Load: %v", err)
	}
	if err := store.Append(ctx, &poo.JobEndedRecord{
		RecordMeta: poo.NewRecordMeta("job.ended"),
		JobID:      "j1",
		Handle:     "h1",
		Tool:       "read",
		RunID:      "r-prev",
		InputID:    sessionID + "-ji1",
		Outcome:    poo.OutcomeOK,
		Text:       "output",
	}); err != nil {
		_ = store.Close()
		t.Fatalf("store.Append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	degraded := servedSettings(t, search.Name, roles)
	wake := "wake"
	degraded.Jobs.OnIdle = &wake
	m := degraded.Models["other-decider"]
	m.Ops = []string{"chat"}
	degraded.Models["other-decider"] = m

	var feedStarted atomic.Bool
	tr := pootest.NewTransport(pootest.Turn{Text: "should not run"})
	degradedSrv, err := server.New(server.Options{
		Settings:       degraded,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools: map[string]config.ToolFactory{
			"read":    func(config.ToolOptions) poo.Tool { return read.New() },
			"grep":    func(config.ToolOptions) poo.Tool { return grep.New() },
			"history": func(config.ToolOptions) poo.Tool { return history.New() },
		},
		Profiles: []profile.Profile{search.Profile()},
		Build:    build,
		SessionTools: func(r *config.Runtime) error {
			r.Options.Transport = tr
			r.Options.Feeds = append(r.Options.Feeds, poo.FeedSpec{
				Name:   "inbox",
				OnIdle: poo.OnIdleHold,
				Run: func(ctx context.Context, _ poo.FeedIO) error {
					feedStarted.Store(true)
					<-ctx.Done()
					return ctx.Err()
				},
			})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("server.New (degraded): %v", err)
	}

	_, _, err = degradedSrv.Load(ctx, protocol.LoadParams{
		SessionID:  sessionID,
		SessionDir: dir,
	}, wire.FactoryEnv{})
	if !errors.Is(err, poo.ErrSessionIncompatible) {
		t.Fatalf("Load error = %v, want ErrSessionIncompatible", err)
	}
	if feedStarted.Load() {
		t.Error("declared feed started despite unbuildable recorded decider")
	}
	if got := len(tr.Requests()); got != 0 {
		t.Errorf("transport called %d times despite unbuildable recorded decider", got)
	}
}
