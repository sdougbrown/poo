package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

func observerHome(t *testing.T) string {
	t.Helper()
	// The Unix socket path includes the platform's config directory suffix.
	home, err := os.MkdirTemp("/tmp", "obs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	root, err := config.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// longObserverHome points the configuration directory deep enough that a
// Unix socket under observe/ exceeds the platform's sun_path limit, so the
// observer bind fails deterministically on Linux and macOS.
func longObserverHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", strings.Repeat("o", 80))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	root, err := config.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestServerObserveBindFailureDoesNotStopSessionCreate covers runServer's
// warn-and-continue path when the observer bind fails: the warning is logged
// and the server still answers session/create with no observer artifacts.
func TestServerObserveBindFailureDoesNotStopSessionCreate(t *testing.T) {
	root := longObserverHome(t)
	dir := t.TempDir()
	settings := theSettings(t, dir, newFakeEndpoint(t, "").URL+"/v1")
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, append(body, `
profiles:
  visible:
    base: base
    observe: {enabled: true}
`...), 0600); err != nil {
		t.Fatal(err)
	}
	path, _, logs := startTestServerWithSettings(t, dir, filepath.Join(socketDir(t), "s"), settings)
	if joined := strings.Join(logs, "\n"); !strings.Contains(joined, "poo server: warning: observe disabled:") {
		t.Fatalf("stderr did not report the disabled observer:\n%s", joined)
	}
	c, _ := dialTestServer(t, path)
	var info protocol.SessionInfo
	serverCall(t, c, protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: dir, Profile: "visible", Mode: "ephemeral"}, &info)
	if info.SessionID == "" {
		t.Fatal("session/create returned no session")
	}
	paths, err := filepath.Glob(filepath.Join(root, "observe", "*", "wire.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 0 {
		t.Fatalf("unexpected observe sockets after a failed bind: %v", paths)
	}
	assertNoObserverTempDir(t, root)
}

// TestObserveBindFailureDoesNotHangSessionCreate covers a failed observer
// socket bind: observation is best-effort, so serve logs the failure and
// keeps serving sessions without a socket instead of leaving session/create
// unanswered.
func TestObserveBindFailureDoesNotHangSessionCreate(t *testing.T) {
	root := longObserverHome(t)
	dir := t.TempDir()
	settings := theSettings(t, dir, newFakeEndpoint(t, "").URL+"/v1")
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, append(body, `
profiles:
  visible:
    base: base
    observe: {enabled: true}
`...), 0600); err != nil {
		t.Fatal(err)
	}
	c := startServe(t, "--settings", settings, "--session-dir", dir)
	c.out.SetReadDeadline(time.Now().Add(20 * time.Second))
	result(t, c.call(t, "poo/initialize", map[string]any{"protocol_versions": []int{1}, "client": map[string]any{"name": "test", "version": "test"}}))
	created := result(t, c.call(t, "session/create", map[string]any{"working_dir": dir, "profile": "visible", "mode": "ephemeral"}))
	if created["session_id"] == "" {
		t.Fatalf("session/create returned no session: %v", created)
	}
	paths, err := filepath.Glob(filepath.Join(root, "observe", "*", "wire.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 0 {
		t.Fatalf("unexpected observe sockets after a failed bind: %v", paths)
	}
	assertNoObserverTempDir(t, root)
}

// assertNoObserverTempDir asserts observe/ is absent or empty, so no
// per-process temp directory survives a failed bind while the shared parent
// remains untouched.
func assertNoObserverTempDir(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "observe"))
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("observer temp directories left behind after a failed bind: %v", entries)
	}
}

// TestObserveFeedSocketDegradesToEmptyOnBindFailure covers a feed referencing
// session:observe_socket after a failed observer bind: feedSocket logs a single
// warning and returns ("", nil) so the feed runs without an observer socket
// rather than failing on every attempt.
func TestObserveFeedSocketDegradesToEmptyOnBindFailure(t *testing.T) {
	root := longObserverHome(t)
	o := &observeSocket{fleet: wire.NewFleet()}
	defer o.Close()

	var stderr bytes.Buffer
	resolve := o.feedSocket("poo serve", &stderr)
	for i := range 2 {
		path, err := resolve()
		if err != nil {
			t.Fatalf("call %d returned error %v, want nil so the feed runs without the socket", i+1, err)
		}
		if path != "" {
			t.Fatalf("call %d returned path %q, want empty", i+1, path)
		}
	}
	got := stderr.String()
	if !strings.Contains(got, "poo serve: warning: observe disabled:") {
		t.Fatalf("stderr did not report the disabled observer: %q", got)
	}
	if n := strings.Count(got, "warning: observe disabled:"); n != 1 {
		t.Fatalf("stderr logged %d warnings, want 1:\n%s", n, got)
	}
	assertNoObserverTempDir(t, root)
}

func TestServeDoesNotListenForObserversByDefault(t *testing.T) {
	root := observerHome(t)
	settings := theSettings(t, t.TempDir(), newFakeEndpoint(t, "").URL+"/v1")
	c := startServe(t, "--settings", settings)
	c.out.SetReadDeadline(time.Now().Add(20 * time.Second))
	result(t, c.call(t, "poo/initialize", map[string]any{"protocol_versions": []int{1}, "client": map[string]any{"name": "test", "version": "test"}}))
	if _, err := os.Stat(filepath.Join(root, "observe")); !os.IsNotExist(err) {
		t.Fatalf("unexpected observer directory: %v", err)
	}
}

func TestObserveProfileVisibility(t *testing.T) {
	root := observerHome(t)
	dir := t.TempDir()
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"choices":[{"index":0,"delta":{"content":"secret answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(endpoint.Close)
	settings := theSettings(t, dir, endpoint.URL+"/v1")
	body, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, append(body, `
profiles:
  shared:
    base: base
    observe: {enabled: true}
  visible:
    base: shared
  hidden:
    base: shared
    observe: {enabled: false}
`...), 0600); err != nil {
		t.Fatal(err)
	}
	c := startServe(t, "--settings", settings, "--session-dir", dir)
	t.Cleanup(finish)
	c.out.SetReadDeadline(time.Now().Add(20 * time.Second))
	result(t, c.call(t, "poo/initialize", map[string]any{"protocol_versions": []int{1}, "client": map[string]any{"name": "test", "version": "test"}}))
	create := func(profile string) any {
		return result(t, c.call(t, "session/create", map[string]any{"working_dir": dir, "profile": profile, "mode": "ephemeral"}))["session_id"]
	}
	create("base")
	create("hidden")
	paths, err := filepath.Glob(filepath.Join(root, "observe", "*", "wire.sock"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("observe sockets: %v %v", paths, err)
	}
	conn, err := net.Dial("unix", paths[0])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	dec := json.NewDecoder(conn)
	next := func(n int) []map[string]any {
		t.Helper()
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		var msg struct {
			Method string
			Params struct{ Sessions []map[string]any }
		}
		if err := dec.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.Method != "observe/update" || (n >= 0 && len(msg.Params.Sessions) != n) {
			t.Fatalf("unexpected observation: %+v", msg)
		}
		return msg.Params.Sessions
	}
	next(0)
	create("hidden")
	inspections, err := inspectProcesses(t.Context(), filepath.Join(root, "inspect"), inspectQuery{})
	if err != nil || len(inspections) != 1 || len(inspections[0].Sessions) != 3 {
		t.Fatalf("private sessions before and after observer attachment: %+v %v", inspections, err)
	}
	id := create("visible")
	row := next(1)[0]
	if row["session_id"] != id || row["admission"] != "open" || row["working_dir"] != dir {
		t.Fatalf("visible session: %v", row)
	}
	result(t, c.call(t, "session/rename", map[string]any{"session_id": id, "name": "Visible"}))
	if next(1)[0]["name"] != "Visible" {
		t.Fatal("missing rename")
	}
	run := result(t, c.call(t, "run/prompt", map[string]any{"session_id": id, "text": "secret prompt"}))
	for {
		row = next(1)[0]
		for key := range row {
			switch key {
			case "session_id", "name", "working_dir", "admission", "model", "pending_permissions", "run_id", "phase":
			default:
				t.Fatalf("unexpected observer field: %s", key)
			}
		}
		if row["phase"] == "active" {
			break
		}
	}
	second, err := net.Dial("unix", paths[0])
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	rows, err := client.NewObserver(second).Next()
	if err != nil || len(rows) != 1 || rows[0].RunID != run["run_id"] || rows[0].Admission != "busy" {
		t.Fatalf("late join: %+v, %v", rows, err)
	}
	if err := json.NewEncoder(second).Encode(map[string]any{
		"jsonrpc": "2.0", "method": "session/close", "id": 1, "params": map[string]any{"session_id": id},
	}); err != nil {
		t.Fatal(err)
	}
	second.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := second.Read(make([]byte, 1)); err != io.EOF && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("observer request: expected disconnect, got %v", err)
	}
	finish()
	for next(1)[0]["admission"] != "open" {
	}
	result(t, c.call(t, "session/close", map[string]any{"session_id": id}))
	// A closing snapshot can precede removal.
	for rows := next(-1); len(rows) > 0; rows = next(-1) {
		if len(rows) != 1 || rows[0]["admission"] != "closing" {
			t.Fatalf("unexpected closing snapshot: %v", rows)
		}
	}
}
