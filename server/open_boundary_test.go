package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestServerCreatePreservesFamilyWarningWithOverrides checks that session
// construction records prompt.FamilyWarning before applying WithPrompt
// overrides, so replacing or removing the family section still reports the
// warning through sess.StartWarnings() and info.Warnings.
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
			"read":    func(config.ToolOptions) core.Tool { return read.New() },
			"grep":    func(config.ToolOptions) core.Tool { return grep.New() },
			"history": func(config.ToolOptions) core.Tool { return history.New() },
		},
		Profiles: []profile.Profile{search.Profile()},
		Build:    core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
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
			foundInSession := false
			for _, w := range sess.StartWarnings() {
				if strings.Contains(w, "unknown-family-variant") {
					foundInSession = true
					break
				}
			}
			if !foundInSession {
				t.Fatalf("sess.StartWarnings() = %v, want family warning mentioning unknown-family-variant", sess.StartWarnings())
			}
		})
	}
}

type deciderAskingTool struct{}

func (deciderAskingTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "ask_decider",
		Description: "asks the session's decider",
		Class:       core.ClassReadOnly,
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (deciderAskingTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return servedPrepared{}, nil
}

func (deciderAskingTool) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if env.Decider != nil {
		_, _ = env.Decider.Decide(ctx, "state", "check", []decide.Question{{
			ID:           "q1",
			Instructions: "allow?",
			Kind:         decide.Predicate{True: "yes", False: "no"},
		}})
	}
	return core.ToolResult{Text: "asked"}, nil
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
	build := core.BuildInfo{Name: "poo-test", Version: "0.0.1"}

	createSrv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: prof.Name,
		Tools: map[string]config.ToolFactory{
			"ask_decider": func(config.ToolOptions) core.Tool { return deciderAskingTool{} },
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
	if err := store.Append(ctx, &core.JobEndedRecord{
		RecordMeta: core.NewRecordMeta("job.ended"),
		JobID:      "j1",
		Handle:     "h1",
		Tool:       "ask_decider",
		RunID:      "r-prev",
		InputID:    sessionID + "-ji1",
		Outcome:    core.OutcomeOK,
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
			"ask_decider": func(config.ToolOptions) core.Tool { return deciderAskingTool{} },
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

type countingStartHook struct {
	calls *atomic.Int32
}

func (h countingStartHook) SessionStart(core.HookContext) (core.StartDecision, error) {
	h.calls.Add(1)
	return core.StartDecision{}, nil
}

// TestServerCreateInvalidPromptOverridesStartsNoProducer checks that invalid
// prompt overrides on Create fail before any session construction or declared
// feed producer activates.
func TestServerCreateInvalidPromptOverridesStartsNoProducer(t *testing.T) {
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	var feedStarted atomic.Bool
	var attachCalls atomic.Int32
	var attachClosed atomic.Int32
	var sessionStartCalls atomic.Int32
	srv, err := server.New(server.Options{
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
		SessionTools: func(r *config.Runtime) error {
			r.Options.SessionAttach = func(context.Context, *core.Attach) (func() error, error) {
				attachCalls.Add(1)
				return func() error {
					attachClosed.Add(1)
					return nil
				}, nil
			}
			r.Options.SessionStart = append(r.Options.SessionStart, countingStartHook{calls: &sessionStartCalls})
			r.Options.Feeds = append(r.Options.Feeds, core.FeedSpec{
				Name:   "inbox",
				OnIdle: core.OnIdleHold,
				Run: func(ctx context.Context, _ core.FeedIO) error {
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
		attachCalls.Store(0)
		attachClosed.Store(0)
		sessionStartCalls.Store(0)
		sessionDir := t.TempDir()
		_, _, err := srv.Create(context.Background(), protocol.CreateParams{
			Mode:       "logged",
			SessionDir: sessionDir,
			PromptOverrides: &protocol.PromptOverrides{
				BaseFile: filepath.Join(t.TempDir(), "does-not-exist.md"),
			},
		}, wire.FactoryEnv{})
		var cfgErr *config.Error
		if !errors.As(err, &cfgErr) || cfgErr.Code != config.CodeInvalid {
			t.Fatalf("Create error = %v, want config.Error(invalid)", err)
		}
		// Synchronous probes: ApplyPromptOverrides fails before OpenStore or
		// CreateSession, so no store files are created and attach never runs.
		entries, err := os.ReadDir(sessionDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", sessionDir, err)
		}
		if len(entries) != 0 {
			t.Errorf("sessionDir has %d entries despite invalid base_file, want 0", len(entries))
		}
		if got := attachCalls.Load(); got != 0 {
			t.Errorf("SessionAttach called %d times despite invalid base_file, want 0", got)
		}
		if got := sessionStartCalls.Load(); got != 0 {
			t.Errorf("SessionStart called %d times despite invalid base_file, want 0", got)
		}
		if feedStarted.Load() {
			t.Error("declared feed started despite invalid base_file")
		}
	})

	t.Run("unrenderable_section", func(t *testing.T) {
		var subFeedStarted atomic.Bool
		var subAttachCalls atomic.Int32
		var subAttachClosed atomic.Int32
		var subSessionStartCalls atomic.Int32
		brokenTmpl := prompt.MustCompile("broken.md", "{{index .Tools 99}}", nil)
		renderSrv, err := server.New(server.Options{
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
			SessionTools: func(r *config.Runtime) error {
				// Add an unrenderable template section after config.Build's
				// CheckPrompt so Create reaches poo.New and fails there via
				// PromptRenderError.
				r.Options.Prompt = append(r.Options.Prompt, func(b *prompt.Builder) {
					b.SetTemplate("broken", brokenTmpl)
				})
				r.Options.SessionAttach = func(context.Context, *core.Attach) (func() error, error) {
					subAttachCalls.Add(1)
					return func() error {
						subAttachClosed.Add(1)
						return nil
					}, nil
				}
				r.Options.SessionStart = append(r.Options.SessionStart, countingStartHook{calls: &subSessionStartCalls})
				r.Options.Feeds = append(r.Options.Feeds, core.FeedSpec{
					Name:   "inbox",
					OnIdle: core.OnIdleHold,
					Run: func(ctx context.Context, _ core.FeedIO) error {
						subFeedStarted.Store(true)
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

		// Direct Create verifies config.PromptRenderError wrapping and
		// synchronous rollback before session start hooks or feed activation.
		_, _, err = renderSrv.Create(context.Background(), protocol.CreateParams{
			Mode:       "logged",
			SessionDir: t.TempDir(),
			PromptOverrides: &protocol.PromptOverrides{
				Append: "trigger render",
			},
		}, wire.FactoryEnv{})
		var cfgErr *config.Error
		if !errors.As(err, &cfgErr) || cfgErr.Code != config.CodeInvalid || cfgErr.Field != "system_prompt" {
			t.Fatalf("Create error = %v, want config.PromptRenderError(invalid_value, system_prompt)", err)
		}
		if !errors.Is(err, core.ErrPromptRender) {
			t.Fatalf("Create error = %v, want ErrPromptRender", err)
		}
		if got := subSessionStartCalls.Load(); got != 0 {
			t.Errorf("SessionStart called %d times despite unrenderable section, want 0", got)
		}
		if got, want := subAttachClosed.Load(), subAttachCalls.Load(); got != want || want != 1 {
			t.Errorf("attach rollback closed=%d calls=%d, want 1/1", got, want)
		}
		if subFeedStarted.Load() {
			t.Error("declared feed started despite unrenderable section")
		}

		// Wire session/create maps the wrapped PromptRenderError to invalid_settings.
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- wire.Serve(wire.Options{
				In:      inR,
				Out:     outW,
				Factory: renderSrv,
			})
			_ = outW.Close()
		}()
		t.Cleanup(func() {
			_ = inW.Close()
			_ = outR.Close()
			<-serveDone
		})

		scanner := bufio.NewScanner(outR)
		send := func(id int, method string, params any) protocol.Response {
			t.Helper()
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatalf("marshal %s params: %v", method, err)
			}
			line, err := json.Marshal(struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      int             `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}{
				JSONRPC: "2.0",
				ID:      id,
				Method:  method,
				Params:  raw,
			})
			if err != nil {
				t.Fatalf("marshal %s request: %v", method, err)
			}
			if _, err := inW.Write(append(line, '\n')); err != nil {
				t.Fatalf("write %s: %v", method, err)
			}
			if !scanner.Scan() {
				t.Fatalf("read %s response: %v", method, scanner.Err())
			}
			var resp protocol.Response
			if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal %s response: %v", method, err)
			}
			return resp
		}

		initResp := send(1, protocol.MethodInitialize, protocol.InitializeParams{
			ProtocolVersions: []int{protocol.Version},
			Client:           protocol.Client{Name: "test", Version: "0.1"},
		})
		if initResp.Error != nil {
			t.Fatalf("initialize error: %+v", initResp.Error)
		}
		createResp := send(2, protocol.MethodSessionCreate, protocol.CreateParams{
			Mode:       "logged",
			WorkingDir: t.TempDir(),
			SessionDir: t.TempDir(),
			PromptOverrides: &protocol.PromptOverrides{
				Append: "trigger render",
			},
		})
		if createResp.Error == nil || createResp.Error.Data == nil || createResp.Error.Data.Code != protocol.DataInvalidSettings {
			t.Fatalf("wire session/create error = %+v, want data.code=%q", createResp.Error, protocol.DataInvalidSettings)
		}
		if got := subSessionStartCalls.Load(); got != 0 {
			t.Errorf("SessionStart called %d times after wire create failure, want 0", got)
		}
		if got, want := subAttachClosed.Load(), subAttachCalls.Load(); got != want || want != 2 {
			t.Errorf("attach rollback after wire create closed=%d calls=%d, want 2/2", got, want)
		}
		if subFeedStarted.Load() {
			t.Error("declared feed started after wire create failure")
		}
	})
}

// TestServerLoadUnbuildableRecordedDeciderStartsNoProducer checks that Load
// refuses an unbuildable recorded decider before any feed producer or wake run
// starts.
func TestServerLoadUnbuildableRecordedDeciderStartsNoProducer(t *testing.T) {
	ctx := context.Background()
	roles := `{"chat": "chat-model", "decider": "decider-model"}`
	build := core.BuildInfo{Name: "poo-test", Version: "0.0.1"}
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
	if err := store.Append(ctx, &core.JobEndedRecord{
		RecordMeta: core.NewRecordMeta("job.ended"),
		JobID:      "j1",
		Handle:     "h1",
		Tool:       "read",
		RunID:      "r-prev",
		InputID:    sessionID + "-ji1",
		Outcome:    core.OutcomeOK,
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
	var attachCalls atomic.Int32
	tr := pootest.NewTransport(pootest.Turn{Text: "should not run"})
	degradedSrv, err := server.New(server.Options{
		Settings:       degraded,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools: map[string]config.ToolFactory{
			"read":    func(config.ToolOptions) core.Tool { return read.New() },
			"grep":    func(config.ToolOptions) core.Tool { return grep.New() },
			"history": func(config.ToolOptions) core.Tool { return history.New() },
		},
		Profiles: []profile.Profile{search.Profile()},
		Build:    build,
		SessionTools: func(r *config.Runtime) error {
			r.Options.Transport = tr
			r.Options.SessionAttach = func(context.Context, *core.Attach) (func() error, error) {
				attachCalls.Add(1)
				return func() error { return nil }, nil
			}
			r.Options.Feeds = append(r.Options.Feeds, core.FeedSpec{
				Name:   "inbox",
				OnIdle: core.OnIdleHold,
				Run: func(ctx context.Context, _ core.FeedIO) error {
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
	if !errors.Is(err, core.ErrSessionIncompatible) {
		t.Fatalf("Load error = %v, want ErrSessionIncompatible", err)
	}
	// Synchronous probe: DeciderFor fails before ResumeSession, so attach
	// never runs and the store gains no run.started record.
	if got := attachCalls.Load(); got != 0 {
		t.Errorf("SessionAttach called %d times despite unbuildable recorded decider, want 0", got)
	}
	checkStore, err := session.NewStore(dir, session.WithBuild(build))
	if err != nil {
		t.Fatalf("NewStore (check): %v", err)
	}
	loaded, err := checkStore.Load(ctx, sessionID)
	_ = checkStore.Close()
	if err != nil {
		t.Fatalf("checkStore.Load: %v", err)
	}
	for _, rec := range loaded.Records {
		if rec.Meta().Record == "run.started" {
			t.Errorf("store gained run.started record despite unbuildable recorded decider: %+v", rec)
		}
	}
	if feedStarted.Load() {
		t.Error("declared feed started despite unbuildable recorded decider")
	}
	if got := len(tr.Requests()); got != 0 {
		t.Errorf("transport called %d times despite unbuildable recorded decider", got)
	}
}
