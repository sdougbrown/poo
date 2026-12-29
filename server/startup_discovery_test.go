package server_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func jsonStringForTest(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %q: %v", value, err)
	}
	return string(encoded)
}

// startupDiscoveryServer builds the server a connection's handshake serves: a
// declared chat model on an endpoint that is never asked, beside a
// command-backed endpoint no role names, whose CLI the test holds open.
//
// The gate is the file the fake CLI waits for, so the probe runs until the test
// lets it finish.
func startupDiscoveryServer(t *testing.T, gate string) (*server.Server, string) {
	t.Helper()
	fake := buildServerFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_CLAUDE_PROBE_GATE", gate)
	root := t.TempDir()
	t.Setenv(catalog.StateRootEnv, root)
	if err := os.Mkdir(filepath.Join(root, "poo"), 0o700); err != nil {
		t.Fatal(err)
	}
	const stale = `{"version":1,"endpoints":{"claude-agent":{"fetched_at":"2000-01-01T00:00:00Z","shape":"cli","models":{"retired":{"model_id":"retired","context_limit":1024}}}}}`
	if err := os.WriteFile(filepath.Join(root, "poo", "discovery.json"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	document := `{
  "version": 1,
  "profile": "` + search.Name + `",
  "session": {"mode": "logged"},
  "endpoints": {
    "hosted": {"endpoint": "http://127.0.0.1:1/v1", "skip_probe": true},
    "claude-agent": {"command": ` + jsonStringForTest(t, fake) + `}
  },
  "models": {"chat-model": {"endpoint": "hosted", "model_id": "chat-model", "ops": ["chat"], "context_limit": 32768}},
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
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
		t.Fatalf("building the server: %v", err)
	}
	return srv, state
}

// TestStartupDiscoveryDoesNotBlockTheCatalog covers the handshake's contract:
// the deferred probe runs while the catalog stays readable, and the model it
// reports is one a session may switch to once it lands.
//
// The probe is held open, so the read below happens while the CLI is still
// being asked. A read that waited for the probe would never return; one that
// saw the catalog without the CLI's model would be the stale list this feature
// exists to avoid serving only after the probe. The adopted model proves the
// second half: a model a probe reports is a model a switch resolves.
func TestStartupDiscoveryDoesNotBlockTheCatalog(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "release")
	srv, state := startupDiscoveryServer(t, gate)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type probeResult struct {
		changed bool
		err     error
	}
	probed := make(chan probeResult, 1)
	go func() {
		changed, err := srv.RefreshStartupModels()(ctx)
		probed <- probeResult{changed, err}
	}()
	waitForProbe(t, state)

	// The catalog is read while the probe is blocked in the CLI.
	listed := make(chan []protocol.ModelInfo, 1)
	go func() {
		models, err := srv.Models(context.Background(), false)
		if err != nil {
			t.Errorf("listing the catalog during discovery: %v", err)
		}
		listed <- models
	}()
	var before []protocol.ModelInfo
	select {
	case before = <-listed:
	case <-time.After(5 * time.Second):
		t.Fatal("a catalog read waited for the probe")
	}
	if !hasModel(before, "claude-agent/retired") {
		t.Fatal("missing cached model while discovery is pending")
	}
	for _, model := range before {
		if model.Name == "claude-agent/opus" {
			t.Fatalf("the catalog held the probed model before the probe finished: %v", before)
		}
	}

	if err := os.WriteFile(gate, []byte("go"), 0o644); err != nil {
		t.Fatalf("releasing the probe: %v", err)
	}
	select {
	case got := <-probed:
		if got.err != nil {
			t.Fatalf("the startup refresh: %v", got.err)
		}
		if !got.changed {
			t.Fatal("the startup refresh reported no change, want the probed model")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the startup refresh did not finish")
	}

	models, err := srv.Models(context.Background(), false)
	if err != nil {
		t.Fatalf("listing the adopted catalog: %v", err)
	}
	if hasModel(models, "claude-agent/retired") {
		t.Fatal("a retired CLI model survived discovery")
	}
	if !hasModel(models, "claude-agent/opus") {
		t.Fatalf("the adopted catalog holds %v, want the probed model", names(models))
	}

	// The adopted model is one a session may switch to: the switch resolves
	// through the names the refresh rebuilt, not the ones New built.
	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{Mode: "ephemeral"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating a session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()
	configured, err := srv.Configure(context.Background(), sess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{Chat: "claude-agent/opus"},
	})
	if err != nil {
		t.Fatalf("switching to the probed model: %v", err)
	}
	if configured.Models.Chat != "claude-agent/opus" {
		t.Fatalf("the session runs %q, want the probed model", configured.Models.Chat)
	}
}

// waitForProbe waits until the fake CLI is inside the probe.
func waitForProbe(t *testing.T, state string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(state, "probing")); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the probe never reached the CLI")
}

func hasModel(models []protocol.ModelInfo, name string) bool {
	for _, model := range models {
		if model.Name == name {
			return true
		}
	}
	return false
}

func names(models []protocol.ModelInfo) []string {
	out := make([]string, 0, len(models))
	for _, model := range models {
		out = append(out, model.Name)
	}
	return out
}

// TestStartupDiscoveryRunsOnceForEveryConnection covers the shared factory: a
// second connection asks for the same refresh and reads the same answer, and
// the CLI is asked once.
func TestStartupDiscoveryRunsOnceForEveryConnection(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "release")
	srv, state := startupDiscoveryServer(t, gate)
	if err := os.WriteFile(gate, []byte("go"), 0o644); err != nil {
		t.Fatalf("releasing the probe: %v", err)
	}

	var wg sync.WaitGroup
	results := make([]bool, 4)
	errs := make([]error, 4)
	var work [4]func(context.Context) (bool, error)
	for i := range work {
		work[i] = srv.RefreshStartupModels()
	}
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = work[i](t.Context())
		}(i)
	}
	wg.Wait()
	if srv.RefreshStartupModels() != nil {
		t.Fatal("late connection scheduled redundant discovery")
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
		if !results[i] {
			t.Fatalf("caller %d read no change, want the one probe's answer", i)
		}
	}
	launches, err := os.ReadFile(filepath.Join(state, "launches.jsonl"))
	if err != nil {
		t.Fatalf("reading the CLI's launches: %v", err)
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(launches)), "\n") {
		if line != "" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the CLI launched %d times, want once for four connections", count)
	}
}

// TestTheHandshakeAsksNoCLI covers what New may not cost: a server built over a
// command-backed endpoint answers its handshake without launching the CLI, and
// the deferred refresh reads no change when the cache already holds what the
// endpoint serves. That is a session whose build asks the CLI for a launch role
// and finds it.
func TestTheHandshakeAsksNoCLI(t *testing.T) {
	fake := buildServerFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv(catalog.StateRootEnv, t.TempDir())
	// The cache is fresh and names the role's model, so the build resolves the
	// role without asking, and the deferred probe has nothing to add.
	document := `{
  "version": 1,
  "profile": "` + search.Name + `",
  "session": {"mode": "logged"},
  "endpoints": {
    "hosted": {"endpoint": "http://127.0.0.1:1/v1", "skip_probe": true},
    "claude-agent": {"command": ` + jsonStringForTest(t, fake) + `}
  },
  "models": {"chat-model": {"endpoint": "hosted", "model_id": "chat-model", "ops": ["chat"], "context_limit": 32768}},
  "roles": {"chat": "chat-model"}
}`
	settings, err := config.Parse([]byte(document), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	// The catalog is primed so the deferred probe finds a fresh answer.
	prime := catalog.New(settings.CatalogOptions())
	if err := prime.RefreshCommandBacked(context.Background()); err != nil {
		t.Fatalf("priming the cache: %v", err)
	}
	primed := countLaunches(t, state)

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
		t.Fatalf("building the server: %v", err)
	}
	if got := countLaunches(t, state); got != primed {
		t.Fatalf("building the server launched the CLI %d times, want none", got-primed)
	}
	changed, err := srv.RefreshStartupModels()(t.Context())
	if err != nil {
		t.Fatalf("the deferred refresh: %v", err)
	}
	if changed {
		t.Fatal("the deferred refresh reported a change the cache already held")
	}
}

// countLaunches returns how many times the fake CLI recorded a launch.
func countLaunches(t *testing.T, state string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "launches.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("reading the CLI's launches: %v", err)
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			count++
		}
	}
	return count
}

// TestACancelledProbeIsRetriedForTheNextConnection covers the handoff: the
// connection that started the probe goes away, and the next one still gets the
// refresh instead of a cancelled probe's empty answer — without waiting for it
// forever.
func TestACancelledProbeIsRetriedForTheNextConnection(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "release")
	srv, state := startupDiscoveryServer(t, gate)
	abandoned, cancel := context.WithCancel(context.Background())
	type probeResult struct {
		changed bool
		err     error
	}
	first := make(chan probeResult, 1)
	go func() {
		changed, err := srv.RefreshStartupModels()(abandoned)
		first <- probeResult{changed, err}
	}()
	waitForProbe(t, state)

	// The connection goes away while the CLI is still being asked.
	cancel()
	select {
	case got := <-first:
		if got.err == nil {
			t.Fatalf("the cancelled caller read (%v, %v), want its cancellation", got.changed, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled caller did not return")
	}

	// A second connection asks, and the probe it inherits reaches the CLI and
	// adopts what it reports.
	second := make(chan probeResult, 1)
	go func() {
		changed, err := srv.RefreshStartupModels()(t.Context())
		second <- probeResult{changed, err}
	}()
	waitForProbe(t, state)
	if err := os.WriteFile(gate, []byte("go"), 0o644); err != nil {
		t.Fatalf("releasing the probe: %v", err)
	}
	select {
	case got := <-second:
		if got.err != nil {
			t.Fatalf("the second connection's refresh: %v", got.err)
		}
		if !got.changed {
			t.Fatal("the second connection read no change, want the probe's answer")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the second connection never got an answer")
	}
	if !hasModel(mustModels(t, srv), "claude-agent/opus") {
		t.Fatal("the retried probe did not adopt the model it reported")
	}
}

func mustModels(t *testing.T, srv *server.Server) []protocol.ModelInfo {
	t.Helper()
	models, err := srv.Models(context.Background(), false)
	if err != nil {
		t.Fatalf("listing the catalog: %v", err)
	}
	return models
}
