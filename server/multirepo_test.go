package server_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/cliregistry"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func projectFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func projectSettings(t *testing.T, dir, name string) {
	t.Helper()
	projectFile(t, filepath.Join(dir, ".poo", "settings.yaml"), fmt.Sprintf(`version: 1
session: {mode: logged, dir: %q}
cli_registry: {paths: [.poo/cli-registry]}
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  %[2]s: {endpoint: local, model_id: %[2]s, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
  %[2]s-alt: {endpoint: local, model_id: %[2]s-alt, api: chat_completions, tools_mode: native, ops: [chat, decisions, systemone], inputs: [text], context_limit: 8192}
  %[2]s-judge: {endpoint: local, model_id: %[2]s-judge, api: chat_completions, tools_mode: native, ops: [chat, decisions, systemone], inputs: [text], context_limit: 8192}
roles: {chat: %[2]s}
`, filepath.Join(dir, "sessions"), name))
}
func repo(t *testing.T, name string) string {
	dir := t.TempDir()
	projectSettings(t, dir, name)
	projectFile(t, filepath.Join(dir, ".agents", "skills", name, "SKILL.md"), fmt.Sprintf("---\nname: %s\ndescription: Test skill\n---\nInstructions\n", name))
	projectFile(t, filepath.Join(dir, ".poo", "cli-registry", "tools.json"), fmt.Sprintf(`{"version":1,"tools":{"%s":{"description":"command","command":[%s],"inputSchema":{"type":"object","properties":{},"additionalProperties":false}}}}`, name, commandJSON(t)))
	return dir
}
func sharedOptions(t *testing.T) server.Options {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(config.EnvSettings, "")
	a := repo(t, "alpha")
	t.Chdir(a)
	settings, err := config.Load(filepath.Join(a, ".poo", "settings.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	opts := testServerOptions(t, settings)
	opts.WorkingDir = a
	opts.DiscoverPerWorkingDir = true
	opts.RootIndexPath = filepath.Join(t.TempDir(), "state", "roots.json")
	opts.Executors = bash.NewRegistry()
	opts.Executors.Register("local", func(exec.Options) (exec.Executor, error) { return bash.NewLocal(), nil })
	opts.Tools["call_cli"] = func(o config.ToolOptions) core.Tool {
		return cliregistry.NewCall(o.Registry).WithSearch(o.Search).WithExecutor(o.Executor)
	}
	opts.Tools["find_tool"] = func(o config.ToolOptions) core.Tool { return cliregistry.NewFind(o.Offered) }
	return opts
}
func startShared(t *testing.T, opts server.Options) *server.Server {
	t.Helper()
	s, err := server.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func releaseOpening(t *testing.T, s *core.Session, i *wire.Info) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if err := i.Release(); err != nil {
		t.Error(err)
	}
}
func TestMultiRepoDuplicateLoad(t *testing.T) {
	opts := sharedOptions(t)
	s := startShared(t, opts)
	ctx := t.Context()
	sess, i, err := s.Create(ctx, protocol.CreateParams{WorkingDir: repo(t, "beta")}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	p := protocol.LoadParams{SessionID: sess.ID(), SessionDir: i.SessionDir}
	releaseOpening(t, sess, i)
	copyDir := t.TempDir()
	if err := os.CopyFS(copyDir, os.DirFS(p.SessionDir)); err != nil {
		t.Fatal(err)
	}
	sess, i, err = s.Load(ctx, p, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	reg := s.RegistryFor(sess.ID())
	p.SessionDir = copyDir
	_, _, err = s.Load(ctx, p, wire.FactoryEnv{})
	if !errors.Is(err, session.ErrSessionLocked) || s.RegistryFor(sess.ID()) != reg {
		t.Errorf("duplicate disturbed binding: %v", err)
	}
	releaseOpening(t, sess, i)
	sess, i, err = s.Load(ctx, p, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	releaseOpening(t, sess, i)
	if raw, err := os.ReadFile(opts.RootIndexPath); err != nil || strings.Contains(string(raw), copyDir) {
		t.Fatalf("explicit LoadParams.SessionDir polluted root index: %v %s", err, raw)
	}
}

func TestMultiRepoDurableLoad(t *testing.T) {
	opts := sharedOptions(t)
	mode := "durable"
	opts.Settings.Session.Mode = &mode
	s := startShared(t, opts)
	dir := repo(t, "beta")
	ctx := t.Context()
	path := filepath.Join(dir, ".poo", "settings.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settings := strings.Replace(string(data), "mode: logged", "mode: durable, durable: {lease_ttl_s: 600, store: file}", 1)
	projectFile(t, path, strings.Replace(settings, "store: file", "store: sqlite", 1))
	p := protocol.CreateParams{WorkingDir: dir}
	var unsupported *config.Error
	if _, _, err := s.Create(ctx, p, wire.FactoryEnv{}); !errors.As(err, &unsupported) || unsupported.Field != "session.durable.store" {
		t.Errorf("backend mismatch: %v", err)
	}
	projectFile(t, path, settings)
	sess, i, err := s.Create(ctx, p, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	id := sess.ID()
	releaseOpening(t, sess, i)
	sess, i, err = s.Load(ctx, protocol.LoadParams{SessionID: id}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	if held, err := session.LeaseLocked(session.LeasePath(i.SessionDir, id), time.Now().Add(9*time.Minute)); err != nil || !held {
		releaseOpening(t, sess, i)
		t.Fatalf("expected project lease: %v", err)
	}
	releaseOpening(t, sess, i)
	projectFile(t, path, strings.Replace(settings, "store: file", "store: sqlite", 1))
	if _, _, err := s.Load(ctx, protocol.LoadParams{SessionID: id}, wire.FactoryEnv{}); !errors.As(err, &unsupported) || unsupported.Field != "session.durable.store" {
		t.Errorf("load backend mismatch: %v", err)
	}
}

func TestMultiRepoCatalogLayers(t *testing.T) {
	opts := sharedOptions(t)
	var base *config.Runtime
	opts.SessionTools = func(r *config.Runtime) error {
		if base == nil {
			base = r
			return nil
		}
		if r.SessionDir == base.SessionDir {
			if r.Catalog != base.Catalog {
				t.Error("identical inputs lost the live catalog")
			}
		} else if _, err := r.Catalog.Resolve("extra/qwen"); err != nil || r.Catalog == base.Catalog {
			t.Errorf("project models file not isolated: %v", err)
		}
		return nil
	}
	s := startShared(t, opts)
	b := repo(t, "alpha")
	projectFile(t, filepath.Join(b, ".poo", "models.json"), `{"providers":{"extra":{"baseUrl":"http://localhost:1234/v1","models":[{"id":"qwen"}]}}}`)
	for _, dir := range []string{opts.WorkingDir, b} {
		sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: dir}, wire.FactoryEnv{})
		if err != nil {
			t.Fatal(err)
		}
		releaseOpening(t, sess, info)
	}
	if _, err := base.Catalog.Resolve("extra/qwen"); err == nil {
		t.Fatal("project models leaked into base")
	}
}

func TestMultiRepoIsolationAndReload(t *testing.T) {
	opts := sharedOptions(t)
	b := repo(t, "beta")
	s := startShared(t, opts)
	params := protocol.CreateParams{WorkingDir: b}
	sess, info, err := s.Create(t.Context(), params, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpening(t, sess, info)
	if info.Models.Chat != "beta" || len(info.Skills) != 1 || info.Skills[0].Name != "beta" || s.Roles().Chat != "alpha" {
		t.Fatalf("roles=%v base=%v skills=%v", info.Models, s.Roles(), info.Skills)
	}
	if got := s.RegistryFor(sess.ID()).Names(); len(got) != 1 || got[0] != "beta" {
		t.Fatal(got)
	}
	projectSettings(t, b, "gamma")
	next, ni, err := s.Create(t.Context(), params, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpening(t, next, ni)
	if ni.Models.Chat != "gamma" {
		t.Fatal(ni.Models)
	}
	params.Models = &protocol.ModelRoles{Chat: "alpha"}
	if _, _, err := s.Create(t.Context(), params, wire.FactoryEnv{}); err == nil {
		t.Fatal("accepted base-only model")
	}
	result, err := s.Configure(t.Context(), sess, protocol.ConfigureParams{Models: &protocol.ModelRoles{Chat: "local/beta-alt"}})
	if err != nil || result.Models.Chat != "beta-alt" {
		t.Fatalf("existing opening: %v %v", result, err)
	}
}
func TestMultiRepoRestartConfigureFork(t *testing.T) {
	opts := sharedOptions(t)
	b := repo(t, "beta")
	s := startShared(t, opts)
	ctx := t.Context()
	sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: b, Models: &protocol.ModelRoles{Chat: "beta", Decider: "beta-judge"}}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	id := sess.ID()
	releaseOpening(t, sess, info)
	if s.RegistryFor(id) != s.Registry() {
		t.Fatal("released opening still bound")
	}
	s = startShared(t, opts)
	list, err := s.ListSessions(ctx, protocol.ListParams{Limit: 10})
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].SessionID != id || list.Sessions[0].WorkingDir != b {
		t.Fatalf("%v %v", list, err)
	}
	loaded, li, err := s.Load(ctx, protocol.LoadParams{SessionID: id}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	if li.Models.Decider != "beta-judge" || li.SessionDir != filepath.Join(b, "sessions") {
		t.Fatalf("%v %s", li.Models, li.SessionDir)
	}
	result, err := s.Configure(ctx, loaded, protocol.ConfigureParams{Models: &protocol.ModelRoles{Chat: "beta-alt", Decider: "beta-alt"}})
	if err != nil || result.Models.Chat != "beta-alt" || result.Models.Decider != "beta-alt" {
		t.Fatalf("%v %v", result, err)
	}
	releaseOpening(t, loaded, li)
	// Fork cuts only at a settled run. Supply one without contacting a provider.
	store, err := session.NewStore(li.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(ctx, id); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: "beta-alt", ToolsMode: "native"},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	fork, fi, err := s.Fork(ctx, protocol.ForkParams{SessionID: id}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpening(t, fork, fi)
	if _, ok := s.RegistryFor(fork.ID()).Lookup("beta"); !ok || fi.Models.Chat != "beta-alt" {
		t.Fatalf("fork: %v", fi.Models)
	}
}

func TestMultiRepoSerializesSessionTools(t *testing.T) {
	opts := sharedOptions(t)
	var inFlight atomic.Int32
	var overlap atomic.Bool
	calls := 0
	opts.SessionTools = func(*config.Runtime) error {
		if inFlight.Add(1) > 1 {
			overlap.Store(true)
		}
		calls++
		inFlight.Add(-1)
		return nil
	}
	s := startShared(t, opts)
	b := repo(t, "beta")
	const workers = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: b}, wire.FactoryEnv{})
			if err != nil {
				errs <- err
				return
			}
			releaseOpening(t, sess, info)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if overlap.Load() {
		t.Fatal("SessionTools ran concurrently across projectRuntime calls")
	}
	if calls < workers+1 {
		t.Fatalf("SessionTools calls = %d, want at least %d", calls, workers+1)
	}
}

func TestMultiRepoProfileSkillsDefaultsFalseSkipsProjectSkills(t *testing.T) {
	opts := sharedOptions(t)
	b := repo(t, "beta")
	projectFile(t, filepath.Join(b, ".poo", "settings.yaml"), fmt.Sprintf(`version: 1
session: {mode: logged, dir: %q}
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  beta: {endpoint: local, model_id: beta, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: beta}
profiles:
  quiet:
    base: search
    skills_defaults: false
`, filepath.Join(b, "sessions")))
	s := startShared(t, opts)
	sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: b, Profile: "quiet"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpening(t, sess, info)
	if len(info.Skills) != 0 {
		t.Fatalf("skills_defaults: false offered project skills: %+v", info.Skills)
	}
}

func TestMultiRepoUnknownProfileAndModelSentinels(t *testing.T) {
	opts := sharedOptions(t)
	s := startShared(t, opts)
	b := repo(t, "beta")
	if _, _, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: b, Profile: "no-such-profile"}, wire.FactoryEnv{}); !errors.Is(err, core.ErrUnknownProfile) {
		t.Fatalf("unknown profile err = %v, want core.ErrUnknownProfile", err)
	}
	if _, _, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: b, Models: &protocol.ModelRoles{Chat: "no-such-model"}}, wire.FactoryEnv{}); !errors.Is(err, core.ErrUnknownModel) {
		t.Fatalf("unknown model err = %v, want core.ErrUnknownModel", err)
	}
}

func TestMultiRepoAllowsLoggedProjectOnDurableBase(t *testing.T) {
	opts := sharedOptions(t)
	durable := "durable"
	opts.Settings.Session.Mode = &durable
	s := startShared(t, opts)
	b := repo(t, "beta") // project uses logged mode
	sess, info, err := s.Create(t.Context(), protocol.CreateParams{WorkingDir: b}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("logged project on durable base failed: %v", err)
	}
	if info.Mode != string(session.ModeLogged) {
		t.Fatalf("mode = %q, want logged", info.Mode)
	}
	releaseOpening(t, sess, info)
}
