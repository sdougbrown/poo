package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// writeUserFeedsManifest isolates the user config dir and writes a feed
// manifest into <userConfigDir>/poo/feeds/<filename>.
func writeUserFeedsManifest(t *testing.T, filename string, feeds map[string]any) string {
	t.Helper()
	pootest.IsolateUserConfigDirT(t, t.TempDir())
	userDir, err := config.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	feedsDir := filepath.Join(userDir, "feeds")
	if err := os.MkdirAll(feedsDir, 0o700); err != nil {
		t.Fatalf("mkdir user feeds dir: %v", err)
	}
	body, err := json.Marshal(map[string]any{"version": 1, "feeds": feeds})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	path := filepath.Join(feedsDir, filename)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return userDir
}

func readOnlyTools() map[string]config.ToolFactory {
	return map[string]config.ToolFactory{
		"read":    func(config.ToolOptions) core.Tool { return read.New() },
		"grep":    func(config.ToolOptions) core.Tool { return grep.New() },
		"history": func(config.ToolOptions) core.Tool { return history.New() },
	}
}

func localExecutors() *exec.Registry {
	reg := bash.NewRegistry()
	reg.Register("local", func(exec.Options) (exec.Executor, error) { return bash.NewLocal(), nil })
	return reg
}

// wireHarness connects a real wire.Serve to an in-process JSON-RPC client and
// records every line the server writes to the wire stream.
type wireHarness struct {
	t              *testing.T
	inW            *io.PipeWriter
	outR           *io.PipeReader
	done           chan error
	lines          chan string
	readErr        chan error
	rawLines       []string
	highestHintRev int64
	reqID          int
	closing        bool
}

func startWireHarness(t *testing.T, srv *server.Server) *wireHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &wireHarness{
		t:       t,
		inW:     inW,
		outR:    outR,
		done:    make(chan error, 1),
		lines:   make(chan string, 256),
		readErr: make(chan error, 1),
	}
	go func() {
		h.done <- wire.Serve(wire.Options{
			In:      inR,
			Out:     outW,
			Factory: srv,
			Build:   protocol.Build{Name: "poo-test", Version: "0.0.1"},
		})
		_ = outW.Close()
	}()
	go func() {
		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for scanner.Scan() {
			h.lines <- scanner.Text()
		}
		h.readErr <- scanner.Err()
		close(h.lines)
	}()
	t.Cleanup(func() {
		h.close()
	})
	return h
}

func (h *wireHarness) close() {
	if h.closing {
		return
	}
	h.closing = true
	_ = h.inW.Close()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		h.t.Errorf("wire.Serve did not exit after client close")
	}
	_ = h.outR.Close()
}

func (h *wireHarness) recordLine(line string) {
	h.rawLines = append(h.rawLines, line)
	var notif struct {
		Method string `json:"method"`
		Params struct {
			Rev int64 `json:"rev"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(line), &notif) == nil && notif.Method == protocol.MethodSessionLiveStateChanged {
		if notif.Params.Rev > h.highestHintRev {
			h.highestHintRev = notif.Params.Rev
		}
	}
}

func (h *wireHarness) call(method string, params any) (json.RawMessage, *protocol.Error) {
	h.t.Helper()
	h.reqID++
	id := h.reqID
	encodedParams, err := json.Marshal(params)
	if err != nil {
		h.t.Fatalf("marshal params for %s: %v", method, err)
	}
	reqLine, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  json.RawMessage(encodedParams),
	})
	if err != nil {
		h.t.Fatalf("marshal request %s: %v", method, err)
	}
	if _, err := h.inW.Write(append(reqLine, '\n')); err != nil {
		h.t.Fatalf("write request %s: %v", method, err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-h.lines:
			if !ok {
				h.t.Fatalf("wire closed while waiting for response to %s", method)
			}
			h.recordLine(line)
			var msg struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *protocol.Error `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				h.t.Fatalf("invalid JSON from wire: %v: %s", err, line)
			}
			if msg.ID != nil && *msg.ID == id {
				return msg.Result, msg.Error
			}
		case <-deadline:
			h.t.Fatalf("timed out waiting for response to %s", method)
		}
	}
}

func (h *wireHarness) waitLiveState(sessionID string, pred func(protocol.LiveState) bool) protocol.LiveState {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		raw, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{SessionID: sessionID})
		if rerr != nil {
			h.t.Fatalf("session/live_state error: %+v", rerr)
		}
		var res protocol.LiveStateResult
		if err := json.Unmarshal(raw, &res); err != nil {
			h.t.Fatalf("decode LiveStateResult: %v", err)
		}
		if pred(res.State) {
			return res.State
		}
		if h.highestHintRev > res.State.Rev {
			continue
		}
		select {
		case line, ok := <-h.lines:
			if !ok {
				h.t.Fatalf("wire closed while waiting for live state")
			}
			h.recordLine(line)
		case <-deadline:
			h.t.Fatalf("timed out waiting for live state; last feeds: %+v", res.State.Feeds)
		}
	}
}

// TestAViewOnlyBinaryNeedsNoExecutorWithoutNegotiation verifies that a binary
// with no linked executor builds and opens a session cleanly when only user
// view feeds exist and the client does not negotiate live_state.
func TestAViewOnlyBinaryNeedsNoExecutorWithoutNegotiation(t *testing.T) {
	writeUserFeedsManifest(t, "view.json", map[string]any{
		"status": map[string]any{
			"description": "View-only status feed.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"ok":true}}\n'`},
			"kind":        "state",
			"target":      "view",
		},
	})
	srv, err := server.New(server.Options{
		Settings:       servedSettings(t, search.Name, `{"chat":"chat-model"}`),
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      nil,
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New failed for view-only binary without executor: %v", err)
	}
	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
		Mode: "ephemeral",
	}, wire.FactoryEnv{LiveState: false})
	if err != nil {
		t.Fatalf("Create failed without negotiation: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_ = info.Release()
	}()
	if _, exists := sess.LiveState().Feeds[string(core.FeedOrigin("status"))]; exists {
		t.Errorf("view feed was activated on non-negotiated opening: %+v", sess.LiveState().Feeds)
	}
}

// TestANegotiatedOpeningWithoutAnExecutorFaultsItsViewFeeds verifies that a
// negotiated opening on a binary with no executor succeeds with its view feed
// rows faulted and last_error naming the missing executor, without mutating
// the cached default runtime.
func TestANegotiatedOpeningWithoutAnExecutorFaultsItsViewFeeds(t *testing.T) {
	writeUserFeedsManifest(t, "view.json", map[string]any{
		"status": map[string]any{
			"description": "View-only status feed.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"ok":true}}\n'`},
			"kind":        "state",
			"target":      "view",
		},
	})
	srv, err := server.New(server.Options{
		Settings:       servedSettings(t, search.Name, `{"chat":"chat-model"}`),
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      nil,
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}

	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{
		Mode: "ephemeral",
	}, wire.FactoryEnv{LiveState: true})
	if err != nil {
		t.Fatalf("negotiated Create failed without executor: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_ = info.Release()
	}()

	row, ok := sess.LiveState().Feeds[string(core.FeedOrigin("status"))]
	if !ok {
		t.Fatalf("expected faulted view feed row in live state, got %+v", sess.LiveState().Feeds)
	}
	if row.Status != "faulted" {
		t.Errorf("row.Status = %q, want \"faulted\"", row.Status)
	}
	if !strings.Contains(strings.ToLower(row.LastError), "executor") {
		t.Errorf("row.LastError = %q, want it to name the missing executor", row.LastError)
	}
	if row.Kind != "state" || !slices.Equal(row.Target, []string{"view"}) {
		t.Errorf("row kind/target = (%q, %v), want (state, [view])", row.Kind, row.Target)
	}

	// Verify the cached default runtime was not mutated by the negotiated opening.
	sess2, info2, err := srv.Create(context.Background(), protocol.CreateParams{
		Mode: "ephemeral",
	}, wire.FactoryEnv{LiveState: false})
	if err != nil {
		t.Fatalf("second non-negotiated Create failed: %v", err)
	}
	defer func() {
		_ = sess2.Close()
		_ = info2.Release()
	}()
	if _, exists := sess2.LiveState().Feeds[string(core.FeedOrigin("status"))]; exists {
		t.Errorf("cached default runtime leaked view feed into non-negotiated opening")
	}
}

// TestAViewFeedRunsWhenNegotiated verifies that an executor-linked binary with
// no model-facing command tools discovers settings and a mixed manifest, runs
// the view feed when live_state is negotiated, and leaves it off when not.
func TestAViewFeedRunsWhenNegotiated(t *testing.T) {
	t.Setenv(config.EnvSettings, "")
	t.Setenv("POO_TEST_KEY", "test-key")
	userDir := writeUserFeedsManifest(t, "mixed.json", map[string]any{
		"status": map[string]any{
			"description": "View-only status.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"branch":"main","dirty":true}}\n'; exec sleep 60`},
			"kind":        "state",
			"target":      "view",
		},
		"alerts": map[string]any{
			"description": "Model-facing alerts.",
			"command":     []string{"/bin/sh", "-c", `exec sleep 60`},
			"kind":        "messages",
			"target":      "model",
		},
	})
	settingsYAML := `version: 1
profile: search
session:
  mode: ephemeral
endpoints:
  grace:
    endpoint: http://grace:4000/v1
    api_key_env: POO_TEST_KEY
models:
  chat-model:
    endpoint: grace
    model_id: chat-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    inputs: [text]
    context_limit: 32768
roles:
  chat: chat-model
`
	if err := os.WriteFile(filepath.Join(userDir, "settings.yaml"), []byte(settingsYAML), 0o600); err != nil {
		t.Fatalf("write user settings.yaml: %v", err)
	}
	workDir := t.TempDir()
	settingsPath, err := config.FindSettings("", workDir)
	if err != nil {
		t.Fatalf("config.FindSettings: %v", err)
	}
	if settingsPath == "" {
		t.Fatalf("config.FindSettings did not discover settings.yaml in %s", userDir)
	}
	loaded, err := config.Load(settingsPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	srv, err := server.New(server.Options{
		Settings:       loaded,
		WorkingDir:     workDir,
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      localExecutors(),
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// Negotiated wire client: view feed runs and emits immediately.
	h := startWireHarness(t, srv)
	_, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:         "test-tui",
			Version:      "0.1",
			Capabilities: protocol.ClientCapabilities{LiveState: true},
		},
	})
	if rerr != nil {
		t.Fatalf("initialize: %+v", rerr)
	}
	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		Mode:       "ephemeral",
		WorkingDir: workDir,
	})
	if rerr != nil {
		t.Fatalf("session/create: %+v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decode CreateResult: %v", err)
	}
	id := string(core.FeedOrigin("status"))
	state := h.waitLiveState(created.SessionID, func(l protocol.LiveState) bool {
		row, ok := l.Feeds[id]
		return ok && row.ValueRev >= 1
	})
	row := state.Feeds[id]
	if string(row.Value) != `{"branch":"main","dirty":true}` {
		t.Errorf("status value = %s, want {\"branch\":\"main\",\"dirty\":true}", string(row.Value))
	}
	if row.Kind != "state" || !slices.Equal(row.Target, []string{"view"}) {
		t.Errorf("row kind/target = (%q, %v), want (state, [view])", row.Kind, row.Target)
	}

	// Non-negotiated opening on the same server: view feed does not run.
	sessNoNeg, infoNoNeg, err := srv.Create(context.Background(), protocol.CreateParams{
		Mode: "ephemeral",
	}, wire.FactoryEnv{LiveState: false})
	if err != nil {
		t.Fatalf("non-negotiated Create: %v", err)
	}
	defer func() {
		_ = sessNoNeg.Close()
		_ = infoNoNeg.Release()
	}()
	if _, exists := sessNoNeg.LiveState().Feeds[id]; exists {
		t.Errorf("view feed ran on non-negotiated opening")
	}
	if _, exists := sessNoNeg.LiveState().Feeds[string(core.FeedOrigin("alerts"))]; !exists {
		t.Errorf("model feed 'alerts' missing on non-negotiated opening")
	}
}

// TestAStateFeedValueReachesLiveStateAndNoLog verifies that a state feed's
// value reaches live state and never appears in the event log, the wire
// notification stream, or the session record log.
func TestAStateFeedValueReachesLiveStateAndNoLog(t *testing.T) {
	const sentinel = "view-secret-42"
	writeUserFeedsManifest(t, "state.json", map[string]any{
		"status": map[string]any{
			"description": "View-only status.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"sentinel":"` + sentinel + `"}}\n'; exec sleep 60`},
			"kind":        "state",
			"target":      "view",
		},
	})
	sessionDir := t.TempDir()
	workDir := t.TempDir()
	settings := servedSettings(t, search.Name, `{"chat":"chat-model"}`)
	mode := "logged"
	settings.Session.Mode = &mode
	settings.Session.Dir = &sessionDir

	srv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     workDir,
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      localExecutors(),
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	h := startWireHarness(t, srv)
	_, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:         "test-tui",
			Version:      "0.1",
			Capabilities: protocol.ClientCapabilities{LiveState: true},
		},
	})
	if rerr != nil {
		t.Fatalf("initialize: %+v", rerr)
	}
	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		Mode:       "logged",
		WorkingDir: workDir,
		SessionDir: sessionDir,
	})
	if rerr != nil {
		t.Fatalf("session/create: %+v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decode SessionInfo: %v", err)
	}
	id := string(core.FeedOrigin("status"))
	state := h.waitLiveState(created.SessionID, func(l protocol.LiveState) bool {
		row, ok := l.Feeds[id]
		return ok && row.ValueRev >= 1
	})
	if !strings.Contains(string(state.Feeds[id].Value), sentinel) {
		t.Fatalf("live state value = %s, want sentinel %q", string(state.Feeds[id].Value), sentinel)
	}
	if _, rerr := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: created.SessionID}); rerr != nil {
		t.Fatalf("session/close: %+v", rerr)
	}
	h.close()
	// The harness records the lines it read while a call waited for its
	// answer. Drain what the server wrote after the last one, to EOF, so the
	// scan below reads the whole stream and not a prefix of it.
	for line := range h.lines {
		h.recordLine(line)
	}

	// Check the wire log: no notification (event or hint) may contain the state value.
	for _, line := range h.rawLines {
		var envelope struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal([]byte(line), &envelope)
		if envelope.Method != "" && strings.Contains(line, sentinel) {
			t.Errorf("wire notification (%s) leaked state value: %s", envelope.Method, line)
		}
	}

	// The scan below is only evidence if the session wrote its log at all:
	// one file must hold the header, and the state value must not be in any.
	header := ""
	err = filepath.WalkDir(sessionDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || header != "" {
			return err
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(data), created.SessionID) {
			header = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking sessionDir for the header: %v", err)
	}
	if header == "" {
		t.Fatalf("no record file in %s holds the session header: the scan has nothing to read", sessionDir)
	}

	// Check the record log on disk: no file in sessionDir may contain the state value.
	err = filepath.WalkDir(sessionDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(data), sentinel) {
			t.Errorf("record log file %s leaked state value", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking sessionDir: %v", err)
	}
}

// writeFeedFile writes a feed manifest into a directory of its own and returns
// the file's path.
func writeFeedFile(t *testing.T, dir, name string, feeds map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"version": 1, "feeds": feeds})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return path
}

// mixedFeedFile is one file declaring a view feed and a model feed.
func mixedFeedFile(t *testing.T, dir, prefix string) string {
	t.Helper()
	return writeFeedFile(t, dir, prefix+".json", map[string]any{
		prefix + "-view": map[string]any{
			"description": "A view feed that must not load from here.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"ok":true}}\n'`},
			"kind":        "state",
			"target":      "view",
		},
		prefix + "-model": map[string]any{
			"description": "A model feed in the same file.",
			"command":     []string{"/bin/sh", "-c", `exec sleep 60`},
		},
	})
}

// waitForViewRow waits until the session publishes a first value for the feed
// and checks the row's kind and target.
func waitForViewRow(t *testing.T, sess *core.Session, id string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		state := sess.LiveState()
		if row, exists := state.Feeds[id]; exists && row.ValueRev >= 1 {
			if row.Kind != "state" || !slices.Equal(row.Target, []string{"view"}) {
				t.Errorf("row kind/target = (%q, %v), want (state, [view])", row.Kind, row.Target)
			}
			return
		}
		rev, changed := sess.LiveStateChanged()
		if rev != state.Rev {
			continue
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("the negotiated opening published no view row %q: %+v", id, state.Feeds)
		}
	}
}

// waitForRefusedFeedRow waits until the session refuses the feed's value and
// returns the state the refusal was published in.
func waitForRefusedFeedRow(t *testing.T, sess *core.Session, id string) core.LiveState {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		state := sess.LiveState()
		if row, exists := state.Feeds[id]; exists && row.ValueRefused != "" {
			return state
		}
		rev, changed := sess.LiveStateChanged()
		if rev != state.Rev {
			continue
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("the session refused no value for %q: %+v", id, state.Feeds)
		}
	}
}

// waitForFeedRowToStayRunning watches a running feed's row for a bounded
// moment and fails if the attempt ends: a view feed that failed stays faulted
// with its error, so a status that leaves running, or an error that appears,
// is the feed having given up.
func waitForFeedRowToStayRunning(t *testing.T, sess *core.Session, id string) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		state := sess.LiveState()
		row := state.Feeds[id]
		if row.Status != core.JobRunning || row.LastError != "" {
			t.Fatalf("the feed's row is %q with last error %q, want it still running", row.Status, row.LastError)
		}
		rev, changed := sess.LiveStateChanged()
		if rev != state.Rev {
			continue
		}
		select {
		case <-changed:
		case <-deadline:
			return
		}
	}
}

// TestTheTrustBoundaryHoldsThroughTheConfigLayer verifies that the settings'
// feeds.paths and POO_FEEDS_PATH are untrusted sources for view feeds: a
// negotiated opening runs no view feed from either file, the model feeds in
// the same files still load, and the build's warning names each skipped file.
func TestTheTrustBoundaryHoldsThroughTheConfigLayer(t *testing.T) {
	pootest.IsolateUserConfigDirT(t, t.TempDir())
	settingsFile := mixedFeedFile(t, t.TempDir(), "from-settings")
	envFile := mixedFeedFile(t, t.TempDir(), "from-env")
	t.Setenv(config.EnvFeedsPath, envFile)

	settings := servedSettings(t, search.Name, `{"chat":"chat-model"}`)
	settings.Feeds.Paths = []string{settingsFile}
	srv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      localExecutors(),
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	warning := srv.Warning()
	for _, path := range []string{settingsFile, envFile} {
		if !strings.Contains(warning, path) {
			t.Errorf("the build warning %q does not name the skipped file %q", warning, path)
		}
	}

	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{Mode: "ephemeral"},
		wire.FactoryEnv{LiveState: true})
	if err != nil {
		t.Fatalf("negotiated Create: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_ = info.Release()
	}()
	feeds := sess.LiveState().Feeds
	for _, name := range []string{"from-settings-view", "from-env-view"} {
		if row, exists := feeds[string(core.FeedOrigin(name))]; exists {
			t.Errorf("view feed %q ran from an untrusted file: %+v", name, row)
		}
	}
	for _, name := range []string{"from-settings-model", "from-env-model"} {
		if _, exists := feeds[string(core.FeedOrigin(name))]; !exists {
			t.Errorf("model feed %q in the same file did not load: %+v", name, feeds)
		}
	}
}

// TestAnExplicitUserFeedsPathLoadsItsViewFeedWithDefaultsOff covers a session
// whose settings turn the default feeds directory off and name one file in it:
// the path is inside the user feeds directory, so its view feed is trusted and
// a negotiated opening publishes the row.
func TestAnExplicitUserFeedsPathLoadsItsViewFeedWithDefaultsOff(t *testing.T) {
	userDir := writeUserFeedsManifest(t, "view.json", map[string]any{
		"status": map[string]any{
			"description": "View-only status feed.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"ok":true}}\n'; exec sleep 60`},
			"kind":        "state",
			"target":      "view",
		},
	})
	settings := servedSettings(t, search.Name, `{"chat":"chat-model"}`)
	off := false
	settings.Feeds.Defaults = &off
	settings.Feeds.Paths = []string{filepath.Join(userDir, "feeds", "view.json")}

	srv, err := server.New(server.Options{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      localExecutors(),
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{Mode: "ephemeral"},
		wire.FactoryEnv{LiveState: true})
	if err != nil {
		t.Fatalf("negotiated Create: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_ = info.Release()
	}()

	id := string(core.FeedOrigin("status"))
	waitForViewRow(t, sess, id)
}

// TestAViewOnlyConfigSessionKeepsTheFeedOutOfTheRequest builds sessions
// through the config layer from a user view-only manifest: a negotiated
// opening runs the feed once, and the model's request carries neither the feed
// nor a job for it. The job tools themselves belong to the core's timer, which
// every session offers.
func TestAViewOnlyConfigSessionKeepsTheFeedOutOfTheRequest(t *testing.T) {
	writeUserFeedsManifest(t, "view.json", map[string]any{
		"status": map[string]any{
			"description": "View-only status feed.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"ok":true}}\n'; exec sleep 60`},
			"kind":        "state",
			"target":      "view",
		},
	})
	srv, err := server.New(server.Options{
		Settings:       servedSettings(t, search.Name, `{"chat":"chat-model"}`),
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      localExecutors(),
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ctx := context.Background()
	id := string(core.FeedOrigin("status"))

	t.Run("negotiated", func(t *testing.T) {
		sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "ephemeral"}, wire.FactoryEnv{LiveState: true})
		if err != nil {
			t.Fatalf("negotiated Create: %v", err)
		}
		defer func() {
			_ = sess.Close()
			_ = info.Release()
		}()
		waitForViewRow(t, sess, id)
	})

	t.Run("non_negotiated", func(t *testing.T) {
		sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "ephemeral"}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		defer func() {
			_ = sess.Close()
			_ = info.Release()
		}()
		if row, exists := sess.LiveState().Feeds[id]; exists {
			t.Errorf("a non-negotiated opening ran the view feed: %+v", row)
		}
		transport := pootest.NewTransport(pootest.Turn{Text: "done"})
		chat := core.ModelInfo{
			Name: "chat-model", ModelID: "chat-model", API: core.APIChatCompletions,
			Ops: []core.Op{core.OpChat}, Inputs: []core.Modality{core.ModalityText},
			ContextLimit: 32768, Tools: core.ToolCalling{Mode: core.ToolsNative},
		}
		if _, err := sess.SetModel(chat, transport); err != nil {
			t.Fatalf("SetModel: %v", err)
		}
		if _, err := sess.Prompt(ctx, "hello"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if _, err := sess.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		requests := transport.Requests()
		if len(requests) == 0 {
			t.Fatal("the session made no provider request")
		}
		prompt := ""
		for _, message := range requests[0].Messages {
			if message.Role == core.RoleSystem {
				prompt += message.Text()
			}
		}
		if strings.Contains(prompt, "status") || strings.Contains(prompt, "View-only status feed.") {
			t.Errorf("the system prompt names the view feed:\n%s", prompt)
		}
		for _, tool := range requests[0].Tools {
			offered := tool.Name + " " + tool.Description + " " + string(tool.Schema)
			if strings.Contains(offered, "status") || strings.Contains(offered, "View-only status feed.") {
				t.Errorf("the tool %q names the view feed: %s", tool.Name, offered)
			}
		}
		for _, job := range sess.Jobs() {
			if job.JobID == id {
				t.Errorf("Jobs() lists the view feed as %+v", job)
			}
		}
	})
}

// TestTheSeventeenthStateFeedValueIsRefusedWithoutEndingTheAttempt verifies
// the 16-value bound through the feed runner: a session that declares 17
// state feeds carries a value for the first 16, the 17th feed's first value
// is refused with the reason on its own row, and the refusal does not fail
// the feed's attempt: the feed keeps running.
func TestTheSeventeenthStateFeedValueIsRefusedWithoutEndingTheAttempt(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "go")
	feeds := map[string]any{}
	for i := range 16 {
		feeds[fmt.Sprintf("feed-%02d", i)] = map[string]any{
			"description": "A state feed that takes a value slot at once.",
			"command":     []string{"/bin/sh", "-c", `printf '{"data":{"n":1}}\n'; exec sleep 60`},
			"kind":        "state",
			"target":      "view",
		}
	}
	feeds["feed-16"] = map[string]any{
		"description": "A state feed that asks for a slot after the other sixteen.",
		"command":     []string{"/bin/sh", "-c", fmt.Sprintf(`while [ ! -f %s ]; do sleep 0.05; done; printf '{"data":{"n":1}}\n'; exec sleep 60`, markerPath)},
		"kind":        "state",
		"target":      "view",
	}
	writeUserFeedsManifest(t, "seventeen.json", feeds)
	srv, err := server.New(server.Options{
		Settings:       servedSettings(t, search.Name, `{"chat":"chat-model"}`),
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      localExecutors(),
		Build:          core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	sess, info, err := srv.Create(context.Background(), protocol.CreateParams{Mode: "ephemeral"},
		wire.FactoryEnv{LiveState: true})
	if err != nil {
		t.Fatalf("negotiated Create: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_ = info.Release()
	}()

	// The first sixteen feeds take the value slots, one after another, and
	// feed-16 holds its value back until the marker exists: its first emit
	// is the one that asks for a slot after the session is full. A feed
	// that already holds a value keeps its slot, so a 17th emit from a
	// carried feed is not the refusal this test reaches.
	for i := range 16 {
		waitForViewRow(t, sess, string(core.FeedOrigin(fmt.Sprintf("feed-%02d", i))))
	}
	if err := os.WriteFile(markerPath, []byte("go"), 0o600); err != nil {
		t.Fatalf("touch the marker: %v", err)
	}
	id := string(core.FeedOrigin("feed-16"))
	snapshot := waitForRefusedFeedRow(t, sess, id)

	row := snapshot.Feeds[id]
	if len(row.Value) != 0 {
		t.Errorf("the refused feed carries %s, want no value", row.Value)
	}
	if row.ValueRev != 0 {
		t.Errorf("the refused feed's value revision is %d, want 0", row.ValueRev)
	}
	if row.Status != core.JobRunning {
		t.Errorf("the refused feed's status is %q, want running", row.Status)
	}
	if row.LastError != "" {
		t.Errorf("the refused value failed the attempt: last error %q", row.LastError)
	}
	const refusedMessage = "the session carries at most 16 state feed values"
	if row.ValueRefused != refusedMessage {
		t.Errorf("the refused feed's row says %q, want %q", row.ValueRefused, refusedMessage)
	}
	if snapshot.FeedsTruncated != 1 {
		t.Errorf("feeds_truncated is %d after one refusal, want 1", snapshot.FeedsTruncated)
	}

	// A moment past the refusal, the row still runs: the refusal is the
	// session's own, so the feed's attempt carries on rather than ending
	// with the value it could not publish.
	waitForFeedRowToStayRunning(t, sess, id)
	row = sess.LiveState().Feeds[id]
	if row.ValueRefused != refusedMessage {
		t.Errorf("a moment past the refusal the feed's row says %q, want %q", row.ValueRefused, refusedMessage)
	}
}
