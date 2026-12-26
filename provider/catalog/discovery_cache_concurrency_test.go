package catalog_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
)

// The environment variables that make the test binary act as a discovery
// cache writer helper process.
const (
	helperModeEnv     = "POO_DISCOVERY_CACHE_HELPER"
	helperStateEnv    = "POO_DISCOVERY_CACHE_STATE"
	helperEndpointEnv = "POO_DISCOVERY_CACHE_ENDPOINT"
	helperModelEnv    = "POO_DISCOVERY_CACHE_MODEL"
)

// cliCatalog builds a catalog whose one command-backed endpoint reports the
// named model from its fake probe, so a writer takes the real save path
// without an HTTP server.
func cliCatalog(stateDir, endpoint, model string, limit int) *catalog.Catalog {
	return catalog.New(catalog.Options{
		StateDir: stateDir,
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				endpoint: {Command: "true"},
			},
		},
		ProbeCLI: func(context.Context, catalog.Endpoint) (map[string]catalog.Discovered, error) {
			return map[string]catalog.Discovered{
				model: {ModelID: model, ContextLimit: limit, Tools: core.ToolsAuto},
			}, nil
		},
	})
}

// cacheModels reads the endpoint model ids recorded in discovery.json.
func cacheModels(t *testing.T, stateDir string) map[string]map[string]bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "poo", "discovery.json"))
	if err != nil {
		t.Fatalf("reading discovery.json: %v", err)
	}
	var file struct {
		Endpoints map[string]struct {
			Models map[string]json.RawMessage `json:"models"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("decoding discovery.json: %v", err)
	}
	out := make(map[string]map[string]bool, len(file.Endpoints))
	for endpoint, result := range file.Endpoints {
		models := make(map[string]bool, len(result.Models))
		for id := range result.Models {
			models[id] = true
		}
		out[endpoint] = models
	}
	return out
}

// TestOverlappingRefreshWritersPreserveBothEndpoints holds a full refresh
// after it finishes probing but before it saves, lets a scoped startup merge
// publish a different endpoint, then releases the full refresh. The full
// refresh must merge into the fresh file rather than overwrite it.
func TestOverlappingRefreshWritersPreserveBothEndpoints(t *testing.T) {
	state := t.TempDir()
	full := cliCatalog(state, "alpha", "alpha-model", 32768)
	startup := cliCatalog(state, "beta", "beta-model", 8192)

	paused := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFull := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFull)
	restore := catalog.SetDiscoveryCacheHook(full, func(event string) {
		if event != "after-probe" {
			return
		}
		close(paused)
		<-release
	})
	t.Cleanup(restore)

	fullDone := make(chan error, 1)
	go func() {
		fullDone <- full.Refresh(context.Background())
	}()
	<-paused

	if err := startup.RefreshCommandBacked(context.Background()); err != nil {
		t.Fatalf("the competing startup merge: %v", err)
	}
	releaseFull()
	if err := <-fullDone; err != nil {
		t.Fatalf("the full refresh: %v", err)
	}

	models := cacheModels(t, state)
	if !models["alpha"]["alpha-model"] {
		t.Errorf("alpha/alpha-model is missing from discovery.json: %v", models)
	}
	if !models["beta"]["beta-model"] {
		t.Errorf("the competing writer's beta/beta-model was lost: %v", models)
	}
}

// TestOverlappingStartupWritersPreserveBothEndpoints holds a scoped writer
// after it takes the cache lock, then starts a second scoped writer and waits
// until the second one has reached the lock. The first writer publishes, the
// second then reloads and publishes, and neither endpoint is lost.
func TestOverlappingStartupWritersPreserveBothEndpoints(t *testing.T) {
	state := t.TempDir()
	first := cliCatalog(state, "alpha", "alpha-model", 32768)
	second := cliCatalog(state, "beta", "beta-model", 8192)

	locked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst)
	restoreFirst := catalog.SetDiscoveryCacheHook(first, func(event string) {
		if event != "after-lock" {
			return
		}
		close(locked)
		<-release
	})
	t.Cleanup(restoreFirst)
	trying := make(chan struct{})
	restoreSecond := catalog.SetDiscoveryCacheHook(second, func(event string) {
		if event != "before-lock" {
			return
		}
		close(trying)
	})
	t.Cleanup(restoreSecond)

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- first.RefreshCommandBacked(context.Background())
	}()
	<-locked

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- second.RefreshCommandBacked(context.Background())
	}()
	<-trying
	releaseFirst()
	if err := <-firstDone; err != nil {
		t.Fatalf("the first startup merge: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("the second startup merge: %v", err)
	}

	models := cacheModels(t, state)
	if !models["alpha"]["alpha-model"] {
		t.Errorf("the first writer's alpha/alpha-model was lost: %v", models)
	}
	if !models["beta"]["beta-model"] {
		t.Errorf("the second writer's beta/beta-model is missing: %v", models)
	}
}

// TestFullRefreshRemovesAnEmptyEndpointAndKeepsAConcurrentWritersEndpoint holds
// a full refresh whose endpoint now reports no models after it probes but before
// it saves, lets a scoped startup merge publish a different endpoint, then
// releases the full refresh. The full refresh must delete the emptied endpoint
// while keeping the endpoint the concurrent writer added.
func TestFullRefreshRemovesAnEmptyEndpointAndKeepsAConcurrentWritersEndpoint(t *testing.T) {
	state := t.TempDir()
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	t.Cleanup(empty.Close)

	cachePath := filepath.Join(state, "poo", "discovery.json")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatalf("making the state directory: %v", err)
	}
	seed := `{"version":1,"fetched_at":"2026-01-01T00:00:00Z","endpoints":{"alpha":` +
		`{"fetched_at":"2026-01-01T00:00:00Z","shape":"openai","models":{"alpha-model":{"model_id":"alpha-model"}}}}}`
	if err := os.WriteFile(cachePath, []byte(seed), 0o600); err != nil {
		t.Fatalf("seeding discovery.json: %v", err)
	}

	full := catalog.New(catalog.Options{
		StateDir: state,
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"alpha": {Endpoint: empty.URL + "/v1"},
			},
		},
	})
	startup := cliCatalog(state, "beta", "beta-model", 8192)

	paused := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFull := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFull)
	restore := catalog.SetDiscoveryCacheHook(full, func(event string) {
		if event != "after-probe" {
			return
		}
		close(paused)
		<-release
	})
	t.Cleanup(restore)

	fullDone := make(chan error, 1)
	go func() {
		fullDone <- full.Reprobe(context.Background())
	}()
	<-paused

	if err := startup.RefreshCommandBacked(context.Background()); err != nil {
		t.Fatalf("the competing startup merge: %v", err)
	}
	releaseFull()
	if err := <-fullDone; err != nil {
		t.Fatalf("the full refresh: %v", err)
	}

	models := cacheModels(t, state)
	if _, ok := models["alpha"]; ok {
		t.Errorf("the emptied endpoint is still in discovery.json: %v", models)
	}
	if !models["beta"]["beta-model"] {
		t.Errorf("the competing writer's beta/beta-model was lost: %v", models)
	}
}

// TestAStartupMergeHealsACorruptCache covers a scoped startup writer replacing a
// corrupt cache file instead of skipping the write because it could not be read.
func TestAStartupMergeHealsACorruptCache(t *testing.T) {
	state := t.TempDir()
	cachePath := filepath.Join(state, "poo", "discovery.json")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatalf("making the state directory: %v", err)
	}
	if err := os.WriteFile(cachePath, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("writing the discovery cache: %v", err)
	}
	startup := cliCatalog(state, "alpha", "alpha-model", 32768)
	if err := startup.RefreshCommandBacked(context.Background()); err != nil {
		t.Fatalf("the startup merge: %v", err)
	}
	if models := cacheModels(t, state); !models["alpha"]["alpha-model"] {
		t.Errorf("the startup merge did not heal the corrupt cache: %v", models)
	}
}

// TestDiscoveryCacheWriterHelper is the entry point of a helper process that
// writes one endpoint into a shared discovery cache.
func TestDiscoveryCacheWriterHelper(t *testing.T) {
	mode := os.Getenv(helperModeEnv)
	if mode == "" {
		return
	}
	if err := runDiscoveryCacheWriterHelper(mode); err != nil {
		fmt.Fprintln(os.Stderr, "discovery cache helper:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runDiscoveryCacheWriterHelper(mode string) error {
	cat := cliCatalog(
		os.Getenv(helperStateEnv),
		os.Getenv(helperEndpointEnv),
		os.Getenv(helperModelEnv),
		16384,
	)
	switch mode {
	case "hold":
		restore := catalog.SetDiscoveryCacheHook(cat, func(event string) {
			if event != "after-lock" {
				return
			}
			fmt.Println("locked")
			if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
				fmt.Fprintln(os.Stderr, "reading the release gate:", err)
				os.Exit(1)
			}
		})
		defer restore()
	case "attempt":
		restore := catalog.SetDiscoveryCacheHook(cat, func(event string) {
			if event != "before-lock" {
				return
			}
			fmt.Println("attempting")
		})
		defer restore()
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
	return cat.RefreshCommandBacked(context.Background())
}

type cacheWriterHelper struct {
	cmd    *exec.Cmd
	out    *bufio.Reader
	stdin  io.WriteCloser
	closed bool
}

func startCacheWriterHelper(t *testing.T, mode, state, endpoint, model string, holdStdin bool) *cacheWriterHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDiscoveryCacheWriterHelper$")
	cmd.Env = append(os.Environ(),
		helperModeEnv+"="+mode,
		helperStateEnv+"="+state,
		helperEndpointEnv+"="+endpoint,
		helperModelEnv+"="+model,
	)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("opening the helper's output: %v", err)
	}
	cmd.Stderr = os.Stderr
	var stdin io.WriteCloser
	var stdinReader *os.File
	if holdStdin {
		var pipeOut *os.File
		stdinReader, pipeOut, err = os.Pipe()
		if err != nil {
			t.Fatalf("opening the helper's input: %v", err)
		}
		cmd.Stdin = stdinReader
		stdin = pipeOut
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the helper: %v", err)
	}
	if stdinReader != nil {
		_ = stdinReader.Close()
	}
	helper := &cacheWriterHelper{cmd: cmd, out: bufio.NewReader(out), stdin: stdin}
	t.Cleanup(func() { helper.stop() })
	return helper
}

func (h *cacheWriterHelper) readLine(t *testing.T) string {
	t.Helper()
	line, err := h.out.ReadString('\n')
	if err != nil {
		t.Fatalf("reading the helper's line: %v", err)
	}
	return strings.TrimSpace(line)
}

func (h *cacheWriterHelper) stop() {
	if h.closed {
		return
	}
	h.closed = true
	if h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
	_ = h.cmd.Wait()
}

func (h *cacheWriterHelper) wait(t *testing.T) {
	t.Helper()
	if h.closed {
		return
	}
	h.closed = true
	if err := h.cmd.Wait(); err != nil {
		t.Fatalf("waiting for the helper: %v", err)
	}
}

// TestSeparateProcessWritersPreserveBothEndpoints holds the cross-process
// lock in one helper process, starts another process whose writer reaches the
// lock, releases the first, and checks both endpoints survive in the shared
// discovery.json.
func TestSeparateProcessWritersPreserveBothEndpoints(t *testing.T) {
	state := t.TempDir()
	holder := startCacheWriterHelper(t, "hold", state, "alpha", "alpha-model", true)
	if line := holder.readLine(t); line != "locked" {
		t.Fatalf("the holding helper said %q, want %q", line, "locked")
	}

	attempter := startCacheWriterHelper(t, "attempt", state, "beta", "beta-model", false)
	if line := attempter.readLine(t); line != "attempting" {
		t.Fatalf("the competing helper said %q, want %q", line, "attempting")
	}

	if _, err := io.WriteString(holder.stdin, "\n"); err != nil {
		t.Fatalf("releasing the holding helper: %v", err)
	}
	holder.wait(t)
	attempter.wait(t)

	models := cacheModels(t, state)
	if !models["alpha"]["alpha-model"] {
		t.Errorf("the holding process's alpha/alpha-model was lost: %v", models)
	}
	if !models["beta"]["beta-model"] {
		t.Errorf("the competing process's beta/beta-model was lost: %v", models)
	}
}
