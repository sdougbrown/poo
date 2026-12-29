package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/wire/protocol"
)

func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "poo-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestServerMissingSocketParents(t *testing.T) {
	dir := socketDir(t)
	s, err := listenServer(filepath.Join(dir, ".local/state/poo/s"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.release()
	for _, part := range []string{".local", ".local/state", ".local/state/poo"} {
		info, err := os.Stat(filepath.Join(dir, part))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
			t.Errorf("%s mode = %o, want 0700", part, info.Mode().Perm())
		}
	}
}

func TestServerSocketOwnership(t *testing.T) {
	dir := socketDir(t)
	if runtime.GOOS == "windows" {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !serverOwned(dir, info) || !serverDirPrivate(dir, info) {
			t.Fatal("the temporary directory belongs to the current user, want it accepted")
		}
		if serverOwned(filepath.Join(dir, "missing"), info) {
			t.Fatal("a missing path was accepted as owned by the current user")
		}
	}
	path := filepath.Join(dir, "s")
	refuse := func(path string) {
		t.Helper()
		if s, err := listenServer(path); err == nil {
			s.release()
			t.Fatalf("accepted %s", path)
		}
	}
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	refuse(path)
	if b, err := os.ReadFile(path); err != nil || string(b) != "keep" {
		t.Fatal("lost file", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
	} else {
		refuse(filepath.Join(link, "sub", "s"))
		refuse(link)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0777); err != nil {
			t.Fatal(err)
		}
		refuse(path)
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0777 {
			t.Fatal("changed directory permissions", err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	other, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	other.SetUnlinkOnClose(false)
	refuse(path)
	other.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	s, err := listenServer(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Error("wrong socket mode", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Error("wrong socket mode")
	}
	s.Close()
	refuse(path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.release(); err == nil {
		t.Error("did not report socket replacement")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func startTestServer(t *testing.T, bodies ...string) (string, func()) {
	t.Helper()
	dir := socketDir(t)
	endpoint := newFakeEndpointSequence(t, bodies)
	settingsFile := filepath.Join(dir, "settings.yaml")
	settings := fmt.Sprintf(`version: 1
session: {mode: logged, dir: %q}
permission: {unmatched: ask}
endpoints:
  local: {endpoint: '%s/v1'}
models:
  test: {endpoint: local, model_id: test, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: test}
`, filepath.Join(dir, "sessions"), endpoint.URL)
	if err := os.WriteFile(settingsFile, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	path, stop, logs := startTestServerWithSettings(t, dir, filepath.Join(dir, "s"), settingsFile)
	for _, line := range logs {
		t.Log(line)
	}
	return path, stop
}

// startTestServerWithSettings runs runServer with the given working directory,
// listen socket path, and settings file, returning the socket path, stop
// function, and stderr lines printed before the listener was ready.
func startTestServerWithSettings(t *testing.T, workingDir, listenPath, settingsFile string) (string, func(), []string) {
	t.Helper()
	path := listenPath
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var o serverOptions
	o.workingDir = workingDir
	o.listen = path
	o.settingsFile = settingsFile
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	r, w := io.Pipe()
	defer r.Close()
	go func() { done <- runServer(ctx, o, w); w.Close() }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(40 * time.Second):
			t.Error("server did not stop")
		}
	})
	t.Cleanup(stop)
	var logs []string
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		line := lines.Text()
		if line == "listening on "+path {
			return path, stop, logs
		}
		logs = append(logs, line)
	}
	t.Fatal("server not ready")
	return "", nil, nil
}

func serverCall(t *testing.T, c *client.Conn, method string, params, result any) {
	t.Helper()
	if err := c.Call(method, params, result); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}
func dialTestServer(t *testing.T, path string) (*client.Conn, func()) {
	t.Helper()
	in, out, closeSocket, err := client.Dial(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	c := client.Start(out, in)
	disconnect := sync.OnceFunc(func() {
		in.Close()
		select {
		case <-c.Done():
		case <-time.After(10 * time.Second):
			t.Error("client not drained")
		}
		closeSocket()
	})
	t.Cleanup(disconnect)
	serverCall(t, c, protocol.MethodInitialize, protocol.InitializeParams{ProtocolVersions: []int{protocol.Version}, Client: protocol.Client{Name: "test", Capabilities: protocol.ClientCapabilities{PermissionAnswers: true}}}, nil)
	return c, disconnect
}
func newServerSession(t *testing.T, c *client.Conn, path string) string {
	t.Helper()
	var info protocol.SessionInfo
	serverCall(t, c, protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: filepath.Dir(path)}, &info)
	return info.SessionID
}
func serverRows(t *testing.T, path string) []protocol.SessionRow {
	t.Helper()
	code, stderr, out := runCLIWithStdout(t, "server", "ps", "--server", path, "--json")
	var rows []protocol.SessionRow
	if code != 0 || json.Unmarshal([]byte(out), &rows) != nil {
		t.Fatalf("ps: %d %s %s", code, stderr, out)
	}
	return rows
}
func TestServerCommands(t *testing.T) {
	path, _ := startTestServer(t)
	t.Setenv(client.EnvServer, path)
	for _, args := range [][]string{
		{"server", "kill"},
		{"server", "kill", "one", "two"},
		{"server", "ps", "extra"},
		{"server", "--listen", path, "ps"},
		{"server", "--working-dir", t.TempDir(), "ps"},
		{"server", "--listen", path, "kill", "s1"},
		{"server", "--working-dir", t.TempDir(), "kill", "s1"},
	} {
		if code, stderr := runCLI(t, args...); code != usageExitCode {
			t.Fatalf("%v: %d %s", args, code, stderr)
		}
	}
	if code, stderr := runCLI(t, "server", "--listen", path); code == 0 || !strings.Contains(stderr, "server already running") {
		t.Fatal(code, stderr)
	}
	if code, stderr, out := runCLIWithStdout(t, "server", "ps"); code != 0 || strings.TrimSpace(out) != "No live sessions." {
		t.Fatal(code, stderr, out)
	}
	if code, stderr := runCLI(t, "server", "kill", "missing"); code == 0 {
		t.Fatal("unexpected success", stderr)
	}
}

func TestServerPaginatedPS(t *testing.T) {
	path, _ := startTestServer(t)
	c, _ := dialTestServer(t, path)
	ids := map[string]bool{}
	for range protocol.DefaultSessionListLimit + 1 {
		ids[newServerSession(t, c, path)] = true
	}
	for _, row := range serverRows(t, path) {
		if !ids[row.SessionID] || !row.Live || row.Attachments != 1 {
			t.Fatalf("unexpected session: %+v", row)
		}
		delete(ids, row.SessionID)
	}
	if len(ids) > 0 {
		t.Errorf("missing %v", ids)
	}
}
func TestServerRootIndex(t *testing.T) {
	path, _ := startTestServer(t)
	c, _ := dialTestServer(t, path)
	// Only non-default session roots are indexed.
	settings := filepath.Join(filepath.Dir(path), "settings.yaml")
	data, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(strings.Replace(string(data), "/sessions", "/other", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	serverCall(t, c, protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: t.TempDir()}, &protocol.SessionInfo{})
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "poo", "session-roots.json")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "session-roots.json")); !os.IsNotExist(err) {
		t.Errorf("expected no session index beside socket, stat returned %v", err)
	}
}

func TestServerShutdown(t *testing.T) {
	path, stop := startTestServer(t)
	c, _ := dialTestServer(t, path)
	id := newServerSession(t, c, path)
	store, err := session.NewStore(filepath.Join(filepath.Dir(path), "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Load(t.Context(), id); err == nil {
		t.Fatal("session not locked")
	}
	stop()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("connection not closed")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("socket still present", err)
	}
	if _, err := store.Load(t.Context(), id); err != nil {
		t.Fatal(err)
	}
}
func TestServerFanoutAndKill(t *testing.T) {
	path, _ := startTestServer(t, backgroundCall("echo $$ > pid; exec sleep 120"), answer("done"))
	a, disconnect := dialTestServer(t, path)
	b, detach := dialTestServer(t, path)
	id := newServerSession(t, a, path)
	serverCall(t, b, protocol.MethodSessionAttach, protocol.AttachParams{SessionID: id}, nil)
	serverCall(t, a, protocol.MethodRunPrompt, protocol.PromptParams{SessionID: id, Text: "run"}, nil)
	ask := func(c *client.Conn) client.Ask {
		select {
		case q := <-c.Asks():
			return q
		case <-time.After(10 * time.Second):
			t.Fatal("no ask")
		}
		return client.Ask{}
	}
	first, second := ask(a), ask(b)
	if err := a.Answer(first.ID, protocol.AskResult{Decision: protocol.DecisionAllow}); err != nil {
		t.Fatal(err)
	}
	event := func(c *client.Conn, kind string) protocol.Event {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case ev, ok := <-c.Events():
				if !ok {
					t.Fatal(c.Err())
				}
				if ev.Type == kind {
					return ev
				}
			case <-timeout:
				t.Fatalf("no %s", kind)
			}
		}
	}
	event(b, "permission.answered")
	if err := b.Answer(second.ID, protocol.AskResult{Decision: protocol.DecisionDeny}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*client.Conn{a, b} {
		if ev := event(c, "message.delta"); !strings.Contains(fmt.Sprint(ev.Payload), "done") {
			t.Fatal(ev)
		}
	}
	pid := pootest.WaitNewPid(t, filepath.Join(filepath.Dir(path), "pid"), 0)
	disconnect()
	serverCall(t, b, protocol.MethodSessionGet, protocol.GetParams{SessionID: id}, nil)
	detach()
	if rows := serverRows(t, path); len(rows) != 1 || rows[0].ActiveJobs != 1 || rows[0].ActiveFeeds != 0 || rows[0].Attachments != 0 {
		t.Fatalf("ps: %+v", rows)
	}
	code, stderr, out := runCLIWithStdout(t, "server", "kill", id, "--server", path)
	if code != 0 || !strings.Contains(out, id) {
		t.Fatal(code, stderr, out)
	}
	pootest.WaitGone(t, "background job", pid)
	if rows := serverRows(t, path); len(rows) != 0 {
		t.Fatalf("sessions after kill: %+v", rows)
	}
}

func TestSocketPathValidationParity(t *testing.T) {
	cases := []struct {
		raw   string
		valid bool
	}{
		{"/tmp/poo.sock", true},
		{"unix:///tmp/poo.sock", true},
		{"/" + strings.Repeat("a", client.MaxUnixSocketPathLen-1), true},
		{"relative/poo.sock", false},
		{"unix://relative.sock", false},
		{"/", false},
		{"unix:///", false},
		{"/tmp/../poo.sock", false},
		{"/tmp/foo/..", false},
		{"/tmp/.. /poo.sock", false},
		{"/tmp/.../poo.sock", false},
		{"/tmp/. /poo.sock", false},
		{"/tmp/a\x00b.sock", false},
		{"/" + strings.Repeat("a", client.MaxUnixSocketPathLen), false},
	}
	for _, tc := range cases {
		_, clientErr := client.ValidateSocketPath(tc.raw)
		rawJSON, err := json.Marshal(map[string]any{"version": 1, "server": map[string]any{"socket": tc.raw}})
		if err != nil {
			t.Fatal(err)
		}
		_, configErr := config.Parse(rawJSON, config.FormatJSON)
		if (clientErr == nil) != tc.valid {
			t.Errorf("client.ValidateSocketPath(%q) err = %v, want valid=%t", tc.raw, clientErr, tc.valid)
		}
		if (configErr == nil) != tc.valid {
			t.Errorf("config.Parse(%q) err = %v, want valid=%t", tc.raw, configErr, tc.valid)
		}
	}
}

func TestServerUsageExitCodes(t *testing.T) {
	cases := [][]string{
		{"server", "--listen", "relative/sock"},
		{"server", "--settings", filepath.Join(t.TempDir(), "missing.yaml")},
		{"server", "ps", "--server", "relative/sock"},
		{"server", "kill", "s1", "--server", "relative/sock"},
	}
	for _, args := range cases {
		code, stderr, _ := runCLIWithStdout(t, args...)
		if code != usageExitCode {
			t.Errorf("poo %v exit = %d, want %d (stderr: %s)", args, code, usageExitCode, stderr)
		}
	}
}
