package remote_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/codegraph"
	"github.com/sdougbrown/poo/tool/edit"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/patch"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

const integrationCredEnv = "POO_S6_CREDENTIAL_ENV"
const integrationCredential = "poo-remote-credential-secret-0123456789"

func remoteSessionTools() map[string]core.Tool {
	return map[string]core.Tool{
		"read":      read.New(),
		"write":     write.New(),
		"edit":      edit.New(),
		"grep":      grep.New(),
		"patch":     patch.New(),
		"codegraph": codegraph.New(),
		"bash":      bash.New(),
	}
}

func remoteHostTools() map[string]core.Tool {
	return map[string]core.Tool{
		"read":      read.New(),
		"write":     write.New(),
		"edit":      edit.New(),
		"grep":      grep.New(),
		"patch":     patch.New(),
		"codegraph": codegraph.New(),
	}
}

var remoteToolOrder = []string{"read", "write", "edit", "grep", "patch", "codegraph", "bash"}

func remoteSessionEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "LANG=C"}
}

// shortSocketDir returns a uniquely named directory for a test socket and
// removes it when the test ends. The suffix path below the directory is part
// of the socket address budget. testing.T.TempDir embeds the test name, which
// can push a Unix socket address past the platform length limit under a long
// temporary directory.
func shortSocketDir(t *testing.T, suffix ...string) string {
	t.Helper()
	const budget = 100
	for _, root := range []string{os.TempDir(), "/tmp"} {
		dir, err := os.MkdirTemp(root, "poo-ws-")
		if err != nil {
			continue
		}
		socket := filepath.Join(append(append([]string{dir}, suffix...), "ws.sock")...)
		if len(socket) <= budget {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
	}
	t.Fatal("no short temporary directory for a workspace socket")
	return ""
}

// startIntegrationHost starts a real workspace host serving the full remote tool set,
// including Bash, over the given listen address (unix when empty).
func startIntegrationHost(t *testing.T, listen, root, credentialName, credential string, edit func(*host.Config)) *host.Host {
	t.Helper()
	if listen == "" {
		if runtime.GOOS == "windows" {
			listen = startupListen(runtime.GOOS, "")
		} else {
			listen = startupListen(runtime.GOOS, filepath.Join(shortSocketDir(t), "ws.sock"))
		}
	}
	cfg := host.Config{
		Listen:        listen,
		Root:          root,
		CredentialEnv: credentialName,
		LookupEnv: func(name string) (string, bool) {
			if name == credentialName {
				return credential, true
			}
			return "", false
		},
	}
	if edit != nil {
		edit(&cfg)
	}
	h, err := host.New(cfg)
	if err != nil {
		if errors.Is(err, host.ErrContainmentUnavailable) {
			skipOrFailContainment(t, err)
		}
		t.Fatalf("host.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("host Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("host Serve did not stop")
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = h.Close(closeCtx)
	})
	return h
}

func integrationDialer(credEnv, credential string) *remote.Dialer {
	return dialerFor(lookupEnv(map[string]string{credEnv: credential}))
}

func integrationOptions(t *testing.T, tr core.ChatTransport, sink core.RecordSink, dir string, ws *core.WorkspaceOptions, dialer core.WorkspaceDialer) core.Options {
	t.Helper()
	return core.Options{
		Transport:       tr,
		Tools:           remoteSessionTools(),
		ToolOrder:       append([]string(nil), remoteToolOrder...),
		Sink:            sink,
		SessionID:       "integration-" + strings.ReplaceAll(t.Name(), "/", "-"),
		Model:           core.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
		SystemPrompt:    "the system prompt",
		WorkingDir:      dir,
		Env:             remoteSessionEnv(),
		Workspaces:      ws,
		WorkspaceDialer: dialer,
	}
}

func startIntegrationSession(t *testing.T, opts core.Options) *core.Session {
	t.Helper()
	s, err := core.New(opts)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func runIntegrationSession(t *testing.T, s *core.Session, prompt string) core.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, prompt); err != nil {
		t.Fatalf("Prompt(%q): %v", prompt, err)
	}
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait(%q): %v", prompt, err)
	}
	return res
}

func integrationCall(id, name string, args any) pootest.Call {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return pootest.Call{Name: name, Arguments: raw, ID: id}
}

func integrationTurns(calls ...pootest.Call) []pootest.Turn {
	turns := make([]pootest.Turn, 0, len(calls)+4)
	for _, call := range calls {
		turns = append(turns, pootest.Turn{Calls: []pootest.Call{call}})
	}
	for range 4 {
		turns = append(turns, pootest.Turn{Text: "done"})
	}
	return turns
}

func integrationTransport(turns ...pootest.Turn) *pootest.Transport {
	return pootest.NewTransport(turns...)
}

func integrationResults(sink *pootest.Sink, tool string) []*core.ToolResultRecord {
	var out []*core.ToolResultRecord
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == tool {
			out = append(out, r)
		}
	}
	return out
}

func integrationCallRecords(sink *pootest.Sink, tool string) []*core.ToolCallRecord {
	var out []*core.ToolCallRecord
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolCallRecord); ok && r.Tool == tool {
			out = append(out, r)
		}
	}
	return out
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(data)
}

func TestRemoteWorkspaceEditThenBashTestsSeeEdit(t *testing.T) {
	hostRoot := t.TempDir()
	writeTestFile(t, filepath.Join(hostRoot, "app.txt"), "value=old\n")
	localDir := t.TempDir()
	writeTestFile(t, filepath.Join(localDir, "app.txt"), "LOCAL-POISON-SENTINEL")
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
	}}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "edit", map[string]any{
			"workspace": "api", "path": "app.txt", "old": "value=old", "new": "value=new",
		}),
		integrationCall("c2", "bash", map[string]any{
			"workspace": "api", "command": "cat app.txt",
		}),
	)...)
	sink := pootest.NewSink()
	s := startIntegrationSession(t, integrationOptions(t, tr, sink, localDir, ws, integrationDialer(integrationCredEnv, integrationCredential).Dial))
	runIntegrationSession(t, s, "edit then test")

	editResults := integrationResults(sink, "edit")
	if len(editResults) != 1 || editResults[0].IsError {
		t.Fatalf("edit result = %+v", editResults)
	}
	bashResults := integrationResults(sink, "bash")
	if len(bashResults) != 1 || bashResults[0].IsError || !strings.Contains(bashResults[0].Text, "value=new") {
		t.Fatalf("bash result = %+v, want the edit visible on the host", bashResults)
	}
	if got := readTestFile(t, filepath.Join(hostRoot, "app.txt")); got != "value=new\n" {
		t.Errorf("host app.txt = %q, want the edit", got)
	}
	if got := readTestFile(t, filepath.Join(localDir, "app.txt")); got != "LOCAL-POISON-SENTINEL" {
		t.Errorf("local app.txt = %q, want the poisoned local tree untouched", got)
	}
}

// captureTransport counts and captures the HTTP traffic sent to a real
// host while still reaching the host over its own address.
type captureTransport struct {
	base     *http.Transport
	mu       sync.Mutex
	infoReqs int
	callReqs int
	requests []protocol.CallRequest
}

func newCaptureTransport(t *testing.T, hostAddr string) *captureTransport {
	t.Helper()
	addr, err := protocol.ParseAddress(hostAddr)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", hostAddr, err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	base := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if addr.Scheme == "unix" {
				return dialer.DialContext(ctx, "unix", addr.Target)
			}
			return dialer.DialContext(ctx, "tcp", addr.Target)
		},
	}
	return &captureTransport{base: base}
}

func (c *captureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case protocol.RouteInfo:
		c.mu.Lock()
		c.infoReqs++
		c.mu.Unlock()
	case protocol.RouteCall:
		record := func(body []byte) {
			var call protocol.CallRequest
			decoded := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &call) == nil
			c.mu.Lock()
			c.callReqs++
			if decoded {
				c.requests = append(c.requests, call)
			}
			c.mu.Unlock()
		}
		r.Body = newRecordingRequestBody(r.Body, r.ContentLength, record)
	}
	return c.base.RoundTrip(r)
}

// recordingRequestBody records a request body as the underlying transport
// streams it, so wrapping transports preserve Expect: 100-continue gating.
type recordingRequestBody struct {
	inner    io.ReadCloser
	expected int64
	mu       sync.Mutex
	buf      bytes.Buffer
	fired    bool
	onDone   func([]byte)
}

func newRecordingRequestBody(inner io.ReadCloser, expected int64, onDone func([]byte)) *recordingRequestBody {
	return &recordingRequestBody{inner: inner, expected: expected, onDone: onDone}
}

func (b *recordingRequestBody) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		b.mu.Lock()
		b.buf.Write(p[:n])
		var data []byte
		if !b.fired && b.expected > 0 && int64(b.buf.Len()) >= b.expected {
			b.fired = true
			data = append([]byte(nil), b.buf.Bytes()...)
		}
		b.mu.Unlock()
		if data != nil {
			b.onDone(data)
		}
	}
	if err == io.EOF {
		b.mu.Lock()
		var data []byte
		if !b.fired {
			b.fired = true
			data = append([]byte(nil), b.buf.Bytes()...)
		}
		b.mu.Unlock()
		if data != nil {
			b.onDone(data)
		}
	}
	return n, err
}

func (b *recordingRequestBody) Close() error { return b.inner.Close() }

func (c *captureTransport) close() { c.base.CloseIdleConnections() }

func (c *captureTransport) callRequests() []protocol.CallRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.CallRequest(nil), c.requests...)
}

func (c *captureTransport) infoRequestCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.infoReqs
}

func (c *captureTransport) requestTools() []string {
	requests := c.callRequests()
	out := make([]string, len(requests))
	for i, req := range requests {
		out[i] = req.Tool
	}
	return out
}

// dialCapture records the workspace targets a test dialer receives and the
// protocol traffic sent to each target address. Every address gets its own
// transport, so traffic reaches the address the target selected instead of a
// fixed host.
type dialCapture struct {
	mu      sync.Mutex
	targets []core.WorkspaceTarget
	byAddr  map[string]*captureTransport
}

func newDialCapture() *dialCapture {
	return &dialCapture{byAddr: map[string]*captureTransport{}}
}

func (c *dialCapture) recordTarget(target core.WorkspaceTarget) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.targets = append(c.targets, target)
}

func (c *dialCapture) targetsSnapshot() []core.WorkspaceTarget {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]core.WorkspaceTarget(nil), c.targets...)
}

func (c *dialCapture) transportFor(t *testing.T, address string) *captureTransport {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ct, ok := c.byAddr[address]; ok {
		return ct
	}
	ct := newCaptureTransport(t, address)
	c.byAddr[address] = ct
	t.Cleanup(ct.close)
	return ct
}

func (c *dialCapture) captureAt(address string) *captureTransport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byAddr[address]
}

// capturingDialer builds a workspace dialer that records each target and
// routes it to that target's own address over a capturing transport.
func capturingDialer(t *testing.T, credentials map[string]string, capture *dialCapture) core.WorkspaceDialer {
	t.Helper()
	return func(ctx context.Context, target core.WorkspaceTarget) (core.WorkspaceClient, error) {
		capture.recordTarget(target)
		d := &remote.Dialer{LookupEnv: lookupEnv(credentials)}
		if _, err := protocol.ParseAddress(target.Address); err == nil {
			remote.SetTestTransport(d, capture.transportFor(t, target.Address))
		}
		return d.Dial(ctx, target)
	}
}

func integrationDialerWithTransport(t *testing.T, hostAddr, credEnv, credential string) (core.WorkspaceDialer, *captureTransport) {
	t.Helper()
	capture := newDialCapture()
	ct := capture.transportFor(t, hostAddr)
	d := capturingDialer(t, map[string]string{credEnv: credential}, capture)
	return d, ct
}

func TestRemoteWorkspaceBashThenReadSeesFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listen string
	}{
		{"unix", ""},
		{"loopback tcp", "tcp://127.0.0.1:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostRoot := t.TempDir()
			localDir := t.TempDir()
			writeTestFile(t, filepath.Join(localDir, "local-only.txt"), "LOCAL-POISON-SENTINEL")
			h := startIntegrationHost(t, tc.listen, hostRoot, integrationCredEnv, integrationCredential, nil)
			ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
				"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
			}}
			tr := integrationTransport(integrationTurns(
				integrationCall("c1", "bash", map[string]any{
					"workspace": "api", "command": "printf '%s\\n' generated-content > generated.txt",
				}),
				integrationCall("c2", "read", map[string]any{"workspace": "api", "path": "generated.txt"}),
			)...)
			sink := pootest.NewSink()
			s := startIntegrationSession(t, integrationOptions(t, tr, sink, localDir, ws, integrationDialer(integrationCredEnv, integrationCredential).Dial))
			runIntegrationSession(t, s, "bash then read")

			bashResults := integrationResults(sink, "bash")
			if len(bashResults) != 1 || bashResults[0].IsError {
				t.Fatalf("bash result = %+v", bashResults)
			}
			readResults := integrationResults(sink, "read")
			if len(readResults) != 1 || readResults[0].IsError || !strings.Contains(readResults[0].Text, "generated-content") {
				t.Fatalf("read result = %+v, want the file bash created on the host", readResults)
			}
			if got := readTestFile(t, filepath.Join(hostRoot, "generated.txt")); got != "generated-content\n" {
				t.Errorf("host generated.txt = %q", got)
			}
			if _, err := os.Stat(filepath.Join(localDir, "generated.txt")); !os.IsNotExist(err) {
				t.Errorf("local generated.txt exists (err %v), want the local tree untouched", err)
			}
			if got := readTestFile(t, filepath.Join(localDir, "local-only.txt")); got != "LOCAL-POISON-SENTINEL" {
				t.Errorf("local-only.txt = %q", got)
			}
		})
	}
}

func TestSessionUsesLocalAndRemoteWorkspacesTogether(t *testing.T) {
	hostRoot := t.TempDir()
	localDir := t.TempDir()
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
	}}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "workspaces", map[string]any{"action": "save", "name": "local", "path": localDir}),
		integrationCall("c2", "write", map[string]any{"workspace": "local", "path": "only-local.txt", "content": "local-content"}),
		integrationCall("c3", "write", map[string]any{"workspace": "api", "path": "only-remote.txt", "content": "remote-content"}),
		integrationCall("c4", "read", map[string]any{"workspace": "local", "path": "only-local.txt"}),
		integrationCall("c5", "read", map[string]any{"workspace": "api", "path": "only-remote.txt"}),
		integrationCall("c6", "read", map[string]any{"workspace": "local", "path": "only-remote.txt"}),
		integrationCall("c7", "read", map[string]any{"workspace": "api", "path": "only-local.txt"}),
		integrationCall("c8", "bash", map[string]any{"workspace": "local", "command": "cat only-local.txt"}),
		integrationCall("c9", "bash", map[string]any{"workspace": "api", "command": "cat only-remote.txt"}),
		integrationCall("c10", "workspaces", map[string]any{"action": "list"}),
	)...)
	sink := pootest.NewSink()
	s := startIntegrationSession(t, integrationOptions(t, tr, sink, localDir, ws, integrationDialer(integrationCredEnv, integrationCredential).Dial))
	runIntegrationSession(t, s, "local and remote together")

	writes := integrationResults(sink, "write")
	if len(writes) != 2 || writes[0].IsError || writes[1].IsError {
		t.Fatalf("write results = %+v", writes)
	}
	reads := integrationResults(sink, "read")
	if len(reads) != 4 {
		t.Fatalf("read results = %d, want 4", len(reads))
	}
	if reads[0].IsError || !strings.Contains(reads[0].Text, "local-content") {
		t.Errorf("local read = %+v", reads[0])
	}
	if reads[1].IsError || !strings.Contains(reads[1].Text, "remote-content") {
		t.Errorf("remote read = %+v", reads[1])
	}
	if !reads[2].IsError {
		t.Errorf("local read of the remote-only file succeeded: %+v", reads[2])
	}
	if !reads[3].IsError {
		t.Errorf("remote read of the local-only file succeeded: %+v", reads[3])
	}
	bash := integrationResults(sink, "bash")
	if len(bash) != 2 || bash[0].IsError || !strings.Contains(bash[0].Text, "local-content") ||
		bash[1].IsError || !strings.Contains(bash[1].Text, "remote-content") {
		t.Fatalf("bash results = %+v", bash)
	}
	lists := integrationResults(sink, "workspaces")
	if len(lists) != 2 || lists[0].IsError || lists[1].IsError {
		t.Fatalf("workspaces results = %+v", lists)
	}
	for _, want := range []string{"local", "api", "remote"} {
		if !strings.Contains(lists[1].Text, want) {
			t.Errorf("workspaces list = %q, want %q", lists[1].Text, want)
		}
	}
	if got := readTestFile(t, filepath.Join(localDir, "only-local.txt")); got != "local-content" {
		t.Errorf("local only-local.txt = %q", got)
	}
	if got := readTestFile(t, filepath.Join(hostRoot, "only-remote.txt")); got != "remote-content" {
		t.Errorf("host only-remote.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(localDir, "only-remote.txt")); !os.IsNotExist(err) {
		t.Errorf("local tree has the remote file (err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(hostRoot, "only-local.txt")); !os.IsNotExist(err) {
		t.Errorf("host tree has the local file (err %v)", err)
	}
}

func TestSessionDefaultRemoteWithExplicitLocalWorkspace(t *testing.T) {
	hostRoot := t.TempDir()
	localDir := t.TempDir()
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv}},
		Default: "api",
	}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "workspaces", map[string]any{"action": "save", "name": "local", "path": localDir}),
		integrationCall("c2", "write", map[string]any{"path": "default.txt", "content": "default-remote"}),
		integrationCall("c3", "read", map[string]any{"path": "default.txt"}),
		integrationCall("c4", "write", map[string]any{"workspace": "local", "path": "explicit.txt", "content": "explicit-local"}),
		integrationCall("c5", "read", map[string]any{"workspace": "local", "path": "explicit.txt"}),
		integrationCall("c6", "bash", map[string]any{"command": "cat default.txt"}),
	)...)
	sink := pootest.NewSink()
	s := startIntegrationSession(t, integrationOptions(t, tr, sink, localDir, ws, integrationDialer(integrationCredEnv, integrationCredential).Dial))
	runIntegrationSession(t, s, "default remote explicit local")

	writes := integrationResults(sink, "write")
	if len(writes) != 2 || writes[0].IsError || writes[1].IsError {
		t.Fatalf("write results = %+v", writes)
	}
	reads := integrationResults(sink, "read")
	if len(reads) != 2 || reads[0].IsError || !strings.Contains(reads[0].Text, "default-remote") ||
		reads[1].IsError || !strings.Contains(reads[1].Text, "explicit-local") {
		t.Fatalf("read results = %+v", reads)
	}
	bash := integrationResults(sink, "bash")
	if len(bash) != 1 || bash[0].IsError || !strings.Contains(bash[0].Text, "default-remote") {
		t.Fatalf("bash result = %+v, want the remote default", bash)
	}
	if got := readTestFile(t, filepath.Join(hostRoot, "default.txt")); got != "default-remote" {
		t.Errorf("host default.txt = %q", got)
	}
	if got := readTestFile(t, filepath.Join(localDir, "explicit.txt")); got != "explicit-local" {
		t.Errorf("local explicit.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(localDir, "default.txt")); !os.IsNotExist(err) {
		t.Errorf("local tree has the default remote file (err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(hostRoot, "explicit.txt")); !os.IsNotExist(err) {
		t.Errorf("host tree has the explicit local file (err %v)", err)
	}
}

func TestRemoteWorkspaceSavedScriptRunsOnHost(t *testing.T) {
	hostRoot := t.TempDir()
	localDir := t.TempDir()
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
	}}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "scripts", map[string]any{
			"action": "save", "name": "emit", "command": `printf 'rev1:%s' "$1" | tee script.out`,
		}),
		integrationCall("c2", "scripts", map[string]any{
			"action": "save", "name": "emit", "command": `printf 'rev2:%s:%s' "$1" "$2" | tee script.out`,
		}),
		integrationCall("c3", "bash", map[string]any{
			"workspace": "api", "saved": "emit", "args": []string{"a b", "$(echo bad)"},
		}),
		integrationCall("c4", "read", map[string]any{"workspace": "api", "path": "script.out"}),
	)...)
	sink := pootest.NewSink()
	s := startIntegrationSession(t, integrationOptions(t, tr, sink, localDir, ws, integrationDialer(integrationCredEnv, integrationCredential).Dial))
	runIntegrationSession(t, s, "saved script on host")

	bash := integrationResults(sink, "bash")
	if len(bash) != 1 {
		t.Fatalf("bash results = %+v, want one; scriptResults=%+v", bash, integrationResults(sink, "scripts"))
	}
	if bash[0].IsError || !strings.Contains(bash[0].Text, "rev2:a b:$(echo bad)") {
		t.Fatalf("bash result = %+v text=%q scriptResults=%+v, want the saved script output", bash[0], bash[0].Text, integrationResults(sink, "scripts"))
	}
	reads := integrationResults(sink, "read")
	if len(reads) != 1 || reads[0].IsError || !strings.Contains(reads[0].Text, "rev2:a b:$(echo bad)") {
		t.Fatalf("read result = %+v", reads)
	}
	if got := readTestFile(t, filepath.Join(hostRoot, "script.out")); got != "rev2:a b:$(echo bad)" {
		t.Errorf("host script.out = %q", got)
	}
	if _, err := os.Stat(filepath.Join(localDir, "script.out")); !os.IsNotExist(err) {
		t.Errorf("local script.out exists (err %v), want the script to run on the host", err)
	}
	def, err := s.ResolveScript(core.ScriptEngineBash, "emit")
	if err != nil {
		t.Fatalf("ResolveScript(emit): %v", err)
	}
	calls := integrationCallRecords(sink, "bash")
	if len(calls) != 1 || calls[0].Script == nil {
		t.Fatalf("bash call records = %+v, want a script reference", calls)
	}
	ref := calls[0].Script
	if ref.Name != "emit" || ref.Revision != 2 || ref.Engine != core.ScriptEngineBash || ref.Sha256 != def.Sha256 {
		t.Errorf("script reference = %+v, want emit revision 2 with hash %s", ref, def.Sha256)
	}
}

func TestProtectedRemotePathRefusedThroughSession(t *testing.T) {
	hostRoot := t.TempDir()
	sentinel := "PROTECTED-VAULT-SENTINEL-0123456789"
	writeTestFile(t, filepath.Join(hostRoot, "vault", "secret.txt"), sentinel+"\n")
	writeTestFile(t, filepath.Join(hostRoot, "vault", "secret.go"), "package vault\n\nfunc ProtectedDecl() {}\n")
	writeTestFile(t, filepath.Join(hostRoot, "public.txt"), "PUBLIC-CONTENT\n")
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, func(cfg *host.Config) {
		cfg.ProtectedPaths = []string{filepath.Join(hostRoot, "vault")}
	})
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
	}}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "read", map[string]any{"workspace": "api", "path": "vault/secret.txt"}),
		integrationCall("c2", "write", map[string]any{"workspace": "api", "path": "vault/added.txt", "content": "new"}),
		integrationCall("c3", "edit", map[string]any{"workspace": "api", "path": "vault/secret.txt", "old": "NONMATCH", "new": "changed"}),
		integrationCall("c4", "patch", map[string]any{"workspace": "api", "patch": "*** Begin Patch\n*** Add File: vault/added.txt\n+new\n"}),
		integrationCall("c5", "grep", map[string]any{"workspace": "api", "pattern": "SENTINEL", "path": "vault"}),
		integrationCall("c6", "codegraph", map[string]any{"workspace": "api", "verb": "defs", "symbol": "ProtectedDecl", "path": "vault/secret.go"}),
		integrationCall("c7", "read", map[string]any{"workspace": "api", "path": "public.txt"}),
	)...)
	sink := pootest.NewSink()
	s := startIntegrationSession(t, integrationOptions(t, tr, sink, t.TempDir(), ws, integrationDialer(integrationCredEnv, integrationCredential).Dial))
	runIntegrationSession(t, s, "protected remote path")

	reads := integrationResults(sink, "read")
	if len(reads) != 2 || !reads[0].IsError || reads[1].IsError || !strings.Contains(reads[1].Text, "PUBLIC-CONTENT") {
		t.Fatalf("read results = %+v, want a protected refusal then the public file", reads)
	}
	if strings.Contains(reads[0].Text, sentinel) || strings.Contains(reads[0].Text, "ProtectedDecl") {
		t.Errorf("read result exposes protected content: %s", reads[0].Text)
	}
	for _, tool := range []string{"write", "edit", "patch", "codegraph"} {
		results := integrationResults(sink, tool)
		if len(results) != 1 || !results[0].IsError {
			t.Errorf("%s result = %+v, want a protected-path refusal", tool, results)
			continue
		}
		if strings.Contains(results[0].Text, sentinel) || strings.Contains(results[0].Text, "ProtectedDecl") {
			t.Errorf("%s result exposes protected content: %s", tool, results[0].Text)
		}
	}
	grep := integrationResults(sink, "grep")
	if len(grep) != 1 || strings.Contains(grep[0].Text, sentinel) || strings.Contains(grep[0].Text, "ProtectedDecl") {
		t.Errorf("grep result = %+v, want no protected source", grep)
	}
	if got := readTestFile(t, filepath.Join(hostRoot, "vault", "secret.txt")); got != sentinel+"\n" {
		t.Errorf("protected file changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(hostRoot, "vault", "added.txt")); !os.IsNotExist(err) {
		t.Errorf("protected target was created (err %v)", err)
	}
	for _, rec := range sink.Records() {
		data, _ := json.Marshal(rec)
		if strings.Contains(string(data), sentinel) {
			t.Errorf("record %s exposes protected source", rec.Meta().Record)
		}
	}
}

func TestRemoteRestrictToWorkingDirMatchesLocal(t *testing.T) {
	type tree struct {
		root    string
		outside string
	}
	makeTree := func(t *testing.T) tree {
		t.Helper()
		root := t.TempDir()
		outside := t.TempDir()
		writeTestFile(t, filepath.Join(outside, "outside.txt"), "OUTSIDE-RESTRICT-SENTINEL\n")
		writeTestFile(t, filepath.Join(root, "inside.txt"), "INSIDE-CONTENT\n")
		writeTestFile(t, filepath.Join(root, "editable.txt"), "before\n")
		if err := os.Symlink(filepath.Join(outside, "outside.txt"), filepath.Join(root, "escape.txt")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		return tree{root: root, outside: outside}
	}
	localTree := makeTree(t)
	hostTree := makeTree(t)
	h := startIntegrationHost(t, "", hostTree.root, integrationCredEnv, integrationCredential, func(cfg *host.Config) {
		cfg.RestrictRead = true
		cfg.RestrictGrep = true
		cfg.RestrictEdit = true
		cfg.RestrictWrite = true
		cfg.RestrictPatch = true
	})
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
	}}
	localCalls := []pootest.Call{}
	remoteCalls := []pootest.Call{}
	add := func(id, tool string, args map[string]any) {
		localCalls = append(localCalls, integrationCall(id, tool, args))
		remoteArgs := map[string]any{}
		for k, v := range args {
			remoteArgs[k] = v
		}
		remoteArgs["workspace"] = "api"
		remoteCalls = append(remoteCalls, integrationCall(id+"-remote", tool, remoteArgs))
	}
	add("1", "read", map[string]any{"path": "inside.txt"})
	add("2", "read", map[string]any{"path": "escape.txt"})
	add("3", "write", map[string]any{"path": "escape.txt", "content": "changed\n"})
	add("4", "edit", map[string]any{"path": "escape.txt", "old": "OUTSIDE-RESTRICT-SENTINEL", "new": "changed"})
	add("5", "grep", map[string]any{"pattern": "OUTSIDE-RESTRICT-SENTINEL", "path": "escape.txt"})
	add("6", "patch", map[string]any{"patch": "*** Begin Patch\n*** Update File: escape.txt\n@@\n-OUTSIDE-RESTRICT-SENTINEL\n+changed\n"})
	add("7", "write", map[string]any{"path": "created.txt", "content": "created\n"})
	add("8", "edit", map[string]any{"path": "editable.txt", "old": "before", "new": "after"})

	run := func(t *testing.T, dir string, opts core.Options, calls []pootest.Call) (*pootest.Sink, *core.Session) {
		t.Helper()
		tr := integrationTransport(integrationTurns(calls...)...)
		sink := pootest.NewSink()
		opts.Transport = tr
		opts.Sink = sink
		opts.WorkingDir = dir
		opts.RestrictRead = true
		opts.RestrictGrep = true
		opts.RestrictEdit = true
		opts.RestrictWrite = true
		opts.RestrictPatch = true
		s := startIntegrationSession(t, opts)
		runIntegrationSession(t, s, "restrict parity")
		return sink, s
	}
	localSink, _ := run(t, localTree.root, integrationOptions(t, nil, nil, localTree.root, nil, nil), localCalls)
	remoteSink, _ := run(t, t.TempDir(), integrationOptions(t, nil, nil, t.TempDir(), ws, integrationDialer(integrationCredEnv, integrationCredential).Dial), remoteCalls)

	compareTool := func(tool string, wantCount int) {
		t.Helper()
		localResults := integrationResults(localSink, tool)
		remoteResults := integrationResults(remoteSink, tool)
		if len(localResults) != wantCount || len(remoteResults) != wantCount {
			t.Fatalf("%s results local=%d remote=%d, want %d", tool, len(localResults), len(remoteResults), wantCount)
		}
		for i := range localResults {
			if localResults[i].IsError != remoteResults[i].IsError {
				t.Errorf("%s[%d]: local IsError=%v remote IsError=%v\n local=%q\n remote=%q", tool, i, localResults[i].IsError, remoteResults[i].IsError, localResults[i].Text, remoteResults[i].Text)
			}
			if localResults[i].Text != remoteResults[i].Text {
				t.Errorf("%s[%d] differs:\n local=%q\n remote=%q", tool, i, localResults[i].Text, remoteResults[i].Text)
			}
		}
	}
	compareTool("read", 2)
	compareTool("write", 2)
	compareTool("edit", 2)
	compareTool("grep", 1)
	compareTool("patch", 1)

	for _, tr := range []tree{localTree, hostTree} {
		if got := readTestFile(t, filepath.Join(tr.outside, "outside.txt")); got != "OUTSIDE-RESTRICT-SENTINEL\n" {
			t.Errorf("outside file changed: %q", got)
		}
		if got := readTestFile(t, filepath.Join(tr.root, "editable.txt")); got != "after\n" {
			t.Errorf("editable.txt = %q, want the inside edit to apply", got)
		}
		if got := readTestFile(t, filepath.Join(tr.root, "created.txt")); got != "created\n" {
			t.Errorf("created.txt = %q", got)
		}
	}
}
