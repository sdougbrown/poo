package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/codegraph"
	"github.com/sdougbrown/poo/tool/edit"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/patch"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
	"github.com/sdougbrown/poo/workspace/remote"
)

type fakeRemoteClient struct {
	mu      sync.Mutex
	info    core.WorkspaceInfo
	calls   []core.WorkspaceRequest
	closed  int
	result  core.ToolResult
	callFn  func(context.Context, core.WorkspaceRequest) (core.ToolResult, error)
	entered chan struct{}
	once    sync.Once
}

func (c *fakeRemoteClient) Info() core.WorkspaceInfo { return c.info }

func (c *fakeRemoteClient) Call(ctx context.Context, req core.WorkspaceRequest) (core.ToolResult, error) {
	c.mu.Lock()
	c.calls = append(c.calls, req)
	fn, result := c.callFn, c.result
	entered := c.entered
	c.mu.Unlock()
	if entered != nil {
		c.once.Do(func() { close(entered) })
	}
	if fn != nil {
		return fn(ctx, req)
	}
	if result.Text == "" && result.Structured == nil && len(result.Attachments) == 0 && !result.IsError {
		result = core.ToolResult{Text: "remote:" + req.Tool}
	}
	return result, nil
}

func (c *fakeRemoteClient) Close() error {
	c.mu.Lock()
	c.closed++
	c.mu.Unlock()
	return nil
}

func (c *fakeRemoteClient) requests() []core.WorkspaceRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]core.WorkspaceRequest(nil), c.calls...)
}

func (c *fakeRemoteClient) closeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

type testWorkspaceFailure struct{ cause string }

func (e testWorkspaceFailure) Error() string          { return "handshake: " + e.cause }
func (e testWorkspaceFailure) WorkspaceCause() string { return e.cause }

type fakeRemoteDialer struct {
	mu         sync.Mutex
	targets    []core.WorkspaceTarget
	clients    map[string]*fakeRemoteClient
	roots      map[string]string
	err        error
	clientInit func(*fakeRemoteClient, core.WorkspaceTarget)
}

func (d *fakeRemoteDialer) Dial(ctx context.Context, target core.WorkspaceTarget) (core.WorkspaceClient, error) {
	d.mu.Lock()
	d.targets = append(d.targets, target)
	err := d.err
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.clients == nil {
		d.clients = map[string]*fakeRemoteClient{}
	}
	if c, ok := d.clients[target.Name]; ok {
		return c, nil
	}
	root := "/srv/remote/" + target.Name
	if d.roots != nil {
		if r, ok := d.roots[target.Name]; ok {
			root = r
		}
	}
	c := &fakeRemoteClient{info: core.WorkspaceInfo{Root: root, Tools: []string{"bash", "read", "write", "edit", "grep", "patch", "codegraph"}}}
	if d.clientInit != nil {
		d.clientInit(c, target)
	}
	d.clients[target.Name] = c
	return c, nil
}

func (d *fakeRemoteDialer) client(name string) *fakeRemoteClient {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.clients[name]
}

func (d *fakeRemoteDialer) targetList() []core.WorkspaceTarget {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]core.WorkspaceTarget(nil), d.targets...)
}

func remoteArgs(t *testing.T, fields map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func callSteps(calls ...core.ToolCall) []fakeResponse {
	steps := make([]fakeResponse, 0, len(calls)+1)
	for _, call := range calls {
		steps = append(steps, fakeResponse{calls: []core.ToolCall{call}})
	}
	return append(steps, fakeResponse{text: "done"})
}

func remoteSession(t *testing.T, d *fakeRemoteDialer, ws *core.WorkspaceOptions, tools map[string]core.Tool, order []string, steps ...fakeResponse) (*core.Session, *recordingSink) {
	t.Helper()
	tr := scripted(steps)
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	if tools != nil {
		opts.Tools = tools
		opts.ToolOrder = order
	}
	return newTestSession(t, opts), sink
}

func TestWorkspaceListShowsRemoteBindings(t *testing.T) {
	d := &fakeRemoteDialer{}
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: "unix:///tmp/poo-secret-addr.sock", CredentialEnv: "POO_SECRET_ENV_NAME", Path: "/srv/api", Preset: "dev", Description: "the api tree"},
			"db":  {Address: "tcp://127.0.0.1:7777", CredentialEnv: "OTHER_SECRET_ENV"},
		},
		Default: "api",
		Presets: map[string]map[string]string{"dev": {"POO_PRESET_KEY": "preset-value"}},
	}
	calls := []core.ToolCall{
		{CallID: "1", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "list"})},
		{CallID: "2", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "inspect", "name": "api"})},
		{CallID: "3", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "inspect", "name": "db"})},
	}
	s, sink := remoteSession(t, d, ws, nil, nil, callSteps(calls...)...)
	runSession(t, s, "list")
	got := toolResults(sink, "workspaces")
	if len(got) != 3 {
		t.Fatalf("workspace results = %d, want 3: %+v", len(got), got)
	}
	for _, r := range got {
		if r.IsError {
			t.Fatalf("workspace management failed: %s", r.Text)
		}
	}
	list := got[0].Text
	for _, want := range []string{"api", "db", "remote", "default", "preset: dev", "the api tree", "/srv/api"} {
		if !strings.Contains(list, want) {
			t.Errorf("list = %q, want %q", list, want)
		}
	}
	api := got[1].Text
	for _, want := range []string{"api", "remote", "default", "preset: dev", "the api tree", "/srv/api"} {
		if !strings.Contains(api, want) {
			t.Errorf("inspect api = %q, want %q", api, want)
		}
	}
	if !strings.Contains(got[2].Text, "db") || !strings.Contains(got[2].Text, "remote") {
		t.Errorf("inspect db = %q, want the remote binding", got[2].Text)
	}
	for _, r := range got {
		for _, bad := range []string{"poo-secret-addr.sock", "POO_SECRET_ENV_NAME", "127.0.0.1:7777", "OTHER_SECRET_ENV", "preset-value"} {
			if strings.Contains(r.Text, bad) {
				t.Errorf("workspace result leaks %q: %q", bad, r.Text)
			}
		}
	}

	t.Run("settings win a saved name collision and list each name once", func(t *testing.T) {
		codec := session.JSONLCodec{}
		records := []core.Record{header("test")}
		saved := &core.WorkspaceSavedRecord{RecordMeta: core.NewRecordMeta("workspace.saved"), Workspace: core.Workspace{Name: "api", Path: "/local/api"}}
		data, err := codec.Encode(saved)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := codec.Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, decoded)
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "1", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "list"})}}}, {text: "done"}})
		sink := &recordingSink{}
		opts := restoreOptions(t, tr, sink)
		opts.Workspaces = ws
		opts.WorkspaceDialer = d.Dial
		restored, _, err := core.Restore(opts, records)
		if err != nil {
			t.Fatal(err)
		}
		defer restored.Close()
		runSession(t, restored, "list")
		got := toolResults(sink, "workspaces")
		if len(got) != 1 || got[0].IsError {
			t.Fatalf("list = %+v", got)
		}
		if n := strings.Count(got[0].Text, "- api"); n != 1 {
			t.Errorf("list names api %d times, want once: %q", n, got[0].Text)
		}
		if strings.Contains(got[0].Text, "/local/api") || !strings.Contains(got[0].Text, "remote") {
			t.Errorf("list did not let settings win the collision: %q", got[0].Text)
		}
	})
}

func TestSettingsBoundWorkspaceCannotBeOverwrittenOrRemovedByTool(t *testing.T) {
	d := &fakeRemoteDialer{}
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
	}}
	other := t.TempDir()
	calls := []core.ToolCall{
		{CallID: "1", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "save", "name": "api", "path": other})},
		{CallID: "2", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "remove", "name": "api"})},
		{CallID: "3", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "inspect", "name": "api"})},
		{CallID: "4", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "save", "name": "other", "path": other})},
	}
	s, sink := remoteSession(t, d, ws, nil, nil, callSteps(calls...)...)
	runSession(t, s, "manage")
	got := toolResults(sink, "workspaces")
	if len(got) != 4 {
		t.Fatalf("results = %d, want 4: %+v", len(got), got)
	}
	const refusal = `workspaces: "api" is bound by settings and cannot be changed here`
	for i := 0; i < 2; i++ {
		if !got[i].IsError || !strings.Contains(got[i].Text, refusal) {
			t.Errorf("bound %s = %+v, want exact refusal", []string{"save", "remove"}[i], got[i])
		}
	}
	if got[2].IsError || !strings.Contains(got[2].Text, "remote") {
		t.Errorf("inspect bound remote = %+v", got[2])
	}
	if got[3].IsError {
		t.Errorf("save another name failed: %+v", got[3])
	}
	for _, rec := range sink.Records() {
		switch r := rec.(type) {
		case *core.WorkspaceSavedRecord:
			if r.Name == "api" {
				t.Errorf("a bound name was written as a saved workspace: %+v", r)
			}
		case *core.WorkspaceRemovedRecord:
			if r.Name == "api" {
				t.Errorf("a bound name was removed by a record: %+v", r)
			}
		}
	}
}

type sentinelReadTool struct {
	mu       sync.Mutex
	prepares int
	calls    int
}

type sentinelPrepared struct{}

func (sentinelPrepared) Summary() string { return "read" }

func (t *sentinelReadTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "read", Class: core.ClassReadOnly, PrimaryArg: "path"}
}
func (t *sentinelReadTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	t.mu.Lock()
	t.prepares++
	t.mu.Unlock()
	return sentinelPrepared{}, nil
}
func (t *sentinelReadTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	return core.ToolResult{Text: "LOCAL-TOOL-RAN"}, nil
}
func (t *sentinelReadTool) counts() (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.prepares, t.calls
}

func TestRemoteWorkspaceWithoutDialerNamesWorkspace(t *testing.T) {
	local := t.TempDir()
	if err := os.WriteFile(filepath.Join(local, "marker"), []byte("local-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := &sentinelReadTool{}
	tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "path": "marker"})}))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.Tools = map[string]core.Tool{"read": tool}
	opts.ToolOrder = []string{"read"}
	opts.Workspaces = &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
	}}
	s := newTestSession(t, opts)
	runSession(t, s, "read")
	got := toolResults(sink, "read")
	if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, `remote workspace "api": this binary links no remote workspace client`) {
		t.Fatalf("read = %+v, want the nil-dialer refusal naming the workspace", got)
	}
	if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
		t.Fatalf("local tool ran without a remote client: prepares=%d calls=%d", prepares, calls)
	}
}

func TestMissingCredentialHandshakeSanitizesModelVisibleError(t *testing.T) {
	const (
		credEnv = "POO_STAGE1_CREDENTIAL_ENV_SENTINEL"
		address = "unix:///tmp/poo-stage1-address-sentinel.sock"
	)
	lookup := func(name string) (string, bool) {
		if name == credEnv {
			return "", false
		}
		return "", false
	}
	dialer := remote.NewDialer()
	dialer.LookupEnv = lookup

	// The direct dial diagnostic still names the credential variable, so
	// an operator can fix the configuration.
	_, directErr := dialer.Dial(context.Background(), core.WorkspaceTarget{Name: "api", Address: address, CredentialEnv: credEnv})
	if directErr == nil {
		t.Fatal("direct Dial with an unset credential succeeded")
	}
	if !strings.Contains(directErr.Error(), credEnv) {
		t.Errorf("direct Dial error = %v, want the credential variable name", directErr)
	}

	local := t.TempDir()
	if err := os.WriteFile(filepath.Join(local, "marker"), []byte("local-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := &sentinelReadTool{}
	tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "path": "marker"})}))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = dialer.Dial
	opts.Workspaces = &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: address, CredentialEnv: credEnv},
	}}
	opts.Tools = map[string]core.Tool{"read": tool}
	opts.ToolOrder = []string{"read"}
	s := newTestSession(t, opts)
	runSession(t, s, "read")

	got := toolResults(sink, "read")
	if len(got) != 1 || !got[0].IsError {
		t.Fatalf("read = %+v, want one workspace-named error", got)
	}
	if !strings.Contains(got[0].Text, `remote workspace "api"`) {
		t.Errorf("model-visible error = %q, want the workspace name", got[0].Text)
	}
	if !strings.Contains(got[0].Text, "credential environment variable is unset") {
		t.Errorf("model-visible error = %q, want the safe missing-credential cause", got[0].Text)
	}
	for _, leaked := range []string{credEnv, address, "poo-stage1"} {
		if strings.Contains(got[0].Text, leaked) {
			t.Errorf("model-visible error %q leaks %q", got[0].Text, leaked)
		}
		if strings.Contains(recordsText(sink), leaked) {
			t.Errorf("session records leak %q", leaked)
		}
	}
	if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
		t.Fatalf("local tool ran after the failed handshake: prepares=%d calls=%d", prepares, calls)
	}
}

type blockingRemoteDialer struct {
	enteredOnce sync.Once
	doneOnce    sync.Once
	entered     chan struct{}
	gate        chan struct{}
	done        chan struct{}
	mu          sync.Mutex
	dials       int
	client      core.WorkspaceClient
	err         error
}

func newBlockingRemoteDialer(client core.WorkspaceClient) *blockingRemoteDialer {
	return &blockingRemoteDialer{
		entered: make(chan struct{}),
		gate:    make(chan struct{}),
		done:    make(chan struct{}),
		client:  client,
	}
}

func (d *blockingRemoteDialer) Dial(ctx context.Context, target core.WorkspaceTarget) (core.WorkspaceClient, error) {
	d.mu.Lock()
	d.dials++
	d.mu.Unlock()
	d.enteredOnce.Do(func() { close(d.entered) })
	<-d.gate
	d.doneOnce.Do(func() { close(d.done) })
	return d.client, d.err
}

func (d *blockingRemoteDialer) release() {
	select {
	case <-d.gate:
	default:
		close(d.gate)
	}
}

func (d *blockingRemoteDialer) dialCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

func TestRemoteHandshakeWaitEndsOnInterruptWithoutReleasingSharedDial(t *testing.T) {
	client := &fakeRemoteClient{info: core.WorkspaceInfo{Root: "/srv/ws"}}
	dialer := newBlockingRemoteDialer(client)
	t.Cleanup(dialer.release)
	tool := &sentinelReadTool{}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "path": "f"})}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkspaceDialer = dialer.Dial
	opts.Workspaces = &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "KEY"},
	}}
	opts.Tools = map[string]core.Tool{"read": tool}
	opts.ToolOrder = []string{"read"}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	select {
	case <-dialer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the handshake dialer was not entered")
	}
	if _, err := s.Send("stop", core.Interrupt); err != nil {
		t.Fatalf("sending the interrupt: %v", err)
	}
	settled := make(chan core.Result, 1)
	waitErr := make(chan error, 1)
	go func() {
		res, err := s.Wait(context.Background())
		settled <- res
		waitErr <- err
	}()
	select {
	case <-settled:
	case <-time.After(time.Second):
		t.Fatal("the handshake waiter did not end on interrupt while the shared dial stayed open")
	}
	if err := <-waitErr; err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	select {
	case <-dialer.done:
		t.Fatal("the shared dial was released by the interrupted waiter")
	default:
	}
	if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
		t.Fatalf("tool ran after the interrupted handshake: prepares=%d calls=%d", prepares, calls)
	}
	if dialer.dialCount() != 1 {
		t.Fatalf("dialer called %d times, want one shared dial", dialer.dialCount())
	}
	var skipped bool
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "read" && r.Outcome == core.OutcomeSkipped && r.Text != "" && strings.Contains(r.Text, "interrupted") {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("no skipped-interrupted result was recorded: %v", sink.Names())
	}
	dialer.release()
	select {
	case <-dialer.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the shared dial did not finish after release")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, "the late shared client to close", func() bool { return client.closeCount() == 1 })
}

func TestUnknownRemoteWorkspaceNeverFallsBackToLocal(t *testing.T) {
	local := t.TempDir()
	if err := os.WriteFile(filepath.Join(local, "marker"), []byte("local-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &fakeRemoteDialer{err: testWorkspaceFailure{cause: "connection refused"}}
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
	}}
	tool := &sentinelReadTool{}
	tr := scripted(callSteps(
		core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "path": "marker"})},
		core.ToolCall{CallID: "2", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "missing", "path": "marker"})},
	))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	opts.Tools = map[string]core.Tool{"read": tool}
	opts.ToolOrder = []string{"read"}
	s := newTestSession(t, opts)
	runSession(t, s, "read")
	got := toolResults(sink, "read")
	if len(got) != 2 {
		t.Fatalf("results = %d, want 2: %+v", len(got), got)
	}
	if !got[0].IsError || !strings.Contains(got[0].Text, `remote workspace "api"`) || !strings.Contains(got[0].Text, "connection refused") {
		t.Errorf("unreachable remote = %+v, want a workspace-named error", got[0])
	}
	if !got[1].IsError || !strings.Contains(got[1].Text, `read: unknown workspace "missing"`) {
		t.Errorf("unknown workspace = %+v", got[1])
	}
	for _, r := range got {
		if strings.Contains(r.Text, "local-secret") || strings.Contains(r.Text, "LOCAL-TOOL-RAN") {
			t.Errorf("remote failure fell back to local: %+v", r)
		}
	}
	if prepares, calls := tool.counts(); prepares != 0 || calls != 0 {
		t.Fatalf("local read tool ran after failed remote resolution: prepares=%d calls=%d", prepares, calls)
	}
	if targets := d.targetList(); len(targets) != 1 || targets[0].Name != "api" {
		t.Fatalf("dialer targets = %+v, want only api", targets)
	}
}

func TestSessionDefaultWorkspaceResolvesRemoteBinding(t *testing.T) {
	d := &fakeRemoteDialer{roots: map[string]string{"api": "/srv/api"}, clientInit: func(c *fakeRemoteClient, _ core.WorkspaceTarget) {
		c.result = core.ToolResult{Text: "remote-default"}
	}}
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Path: "/app"},
		},
		Default: "api",
	}
	s, sink := remoteSession(t, d, ws, map[string]core.Tool{"read": read.New()}, []string{"read"},
		callSteps(core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"path": "marker"})})...)
	runSession(t, s, "read default")
	got := toolResults(sink, "read")
	if len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "remote-default") {
		t.Fatalf("default remote read = %+v", got)
	}
	client := d.client("api")
	if client == nil {
		t.Fatal("default remote binding was not dialed")
	}
	reqs := client.requests()
	if len(reqs) != 1 {
		t.Fatalf("remote requests = %d, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Workspace != "api" || req.Root != "/srv/api" || req.BindingPath != "/app" || req.Tool != "read" {
		t.Errorf("request = %+v, want api root /srv/api and binding path /app", req)
	}
	if hasWorkspaceArg(t, req.Arguments) {
		t.Errorf("remote arguments still carry workspace: %s", req.Arguments)
	}
}

func hasWorkspaceArg(t *testing.T, raw json.RawMessage) bool {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("arguments are not an object: %s", raw)
	}
	_, ok := fields["workspace"]
	return ok
}

type nestedWorkspaceTool struct {
	mu   sync.Mutex
	errs []error
}

func (t *nestedWorkspaceTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "nested", Class: core.ClassReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}
}
func (t *nestedWorkspaceTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return sentinelPrepared{}, nil
}
func (t *nestedWorkspaceTool) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if env.Nested == nil {
		return core.ToolResult{}, errors.New("no nested caller")
	}
	results, err := env.Nested.Call(ctx, []core.NestedCall{{Tool: "read", Arguments: json.RawMessage(`{"path":"nested.txt"}`)}})
	t.mu.Lock()
	t.errs = append(t.errs, err)
	t.mu.Unlock()
	if err != nil {
		return core.ToolResult{}, err
	}
	if len(results) != 1 {
		return core.ToolResult{}, fmt.Errorf("nested results = %d", len(results))
	}
	return core.ToolResult{Text: "nested:" + results[0].Text}, nil
}

type probeToolHook struct {
	mu       sync.Mutex
	errs     []error
	probe    []string
	contexts []core.HookContext
}

func (h *probeToolHook) BeforeTool(hctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	if info.Spec.Name != "bash" {
		return core.Allow(), nil
	}
	obs, err := hctx.ReadOnlyTools.CallReadOnly(hctx, "read", json.RawMessage(`{"path":"hook.txt"}`))
	h.mu.Lock()
	h.errs = append(h.errs, err)
	h.probe = append(h.probe, obs.Text)
	h.contexts = append(h.contexts, hctx)
	h.mu.Unlock()
	if err != nil {
		return core.ToolDecision{}, err
	}
	return core.Allow(), nil
}

func TestRemoteWorkspaceRoutesAllWorkspaceToolsThroughSingleSeam(t *testing.T) {
	local := t.TempDir()
	if err := os.WriteFile(filepath.Join(local, "sentinel"), []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostRoot := "/srv/remote/ws"
	d := &fakeRemoteDialer{roots: map[string]string{"ws": hostRoot}}
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Path: "/binding", Preset: "dev"},
		},
		Default: "ws",
		Presets: map[string]map[string]string{"dev": {"POO_WS_TEST": "from-preset"}},
	}
	calls := []core.ToolCall{
		{CallID: "1", Name: "bash", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "command": "echo hi"})},
		{CallID: "2", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "path": "a.txt"})},
		{CallID: "3", Name: "write", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "path": "w.txt", "content": "x\n"})},
		{CallID: "4", Name: "edit", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "path": "e.txt", "old": "x", "new": "y"})},
		{CallID: "5", Name: "grep", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "pattern": "hi", "path": "src"})},
		{CallID: "6", Name: "patch", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "patch": "*** Begin Patch\n*** Add File: p.txt\n+hi\n*** End Patch\n"})},
		{CallID: "7", Name: "codegraph", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "verb": "defs", "symbol": "Foo", "path": "src"})},
		{CallID: "8", Name: "nested", Arguments: remoteArgs(t, map[string]any{})},
	}
	tool := &nestedWorkspaceTool{}
	hook := &probeToolHook{}
	tr := scripted([]fakeResponse{{calls: calls}, {text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.Env = []string{"POO_WS_TEST=inherited", "PATH=/bin"}
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	opts.BeforeTool = []core.BeforeToolHook{hook}
	opts.Tools = map[string]core.Tool{
		"bash": bash.New(), "read": read.New(), "write": write.New(), "edit": edit.New(),
		"grep": grep.New(), "patch": patch.New(), "codegraph": codegraph.New(), "nested": tool,
	}
	opts.ToolOrder = []string{"bash", "read", "write", "edit", "grep", "patch", "codegraph", "nested"}
	s := newTestSession(t, opts)
	runSession(t, s, "route")
	if len(hook.errs) == 0 {
		t.Fatal("hook probe did not run")
	}
	hook.mu.Lock()
	for _, err := range hook.errs {
		if err != nil {
			t.Errorf("hook probe: %v", err)
		}
	}
	hook.mu.Unlock()
	tool.mu.Lock()
	for _, err := range tool.errs {
		if err != nil {
			t.Errorf("nested call: %v", err)
		}
	}
	tool.mu.Unlock()

	client := d.client("ws")
	if client == nil {
		t.Fatal("remote workspace was not dialed")
	}
	reqs := client.requests()
	byTool := map[string][]core.WorkspaceRequest{}
	for _, req := range reqs {
		byTool[req.Tool] = append(byTool[req.Tool], req)
	}
	for _, name := range []string{"bash", "read", "write", "edit", "grep", "patch", "codegraph"} {
		list := byTool[name]
		if len(list) == 0 {
			t.Errorf("tool %s did not route through the remote seam", name)
			continue
		}
		for _, req := range list {
			if req.Workspace != "ws" || req.Root != hostRoot || req.BindingPath != "/binding" {
				t.Errorf("%s request = workspace %q root %q binding %q, want ws / %q / /binding", name, req.Workspace, req.Root, req.BindingPath, hostRoot)
			}
			if hasWorkspaceArg(t, req.Arguments) {
				t.Errorf("%s remote arguments carry workspace: %s", name, req.Arguments)
			}
			if req.Policy.WorkingDir != hostRoot || req.Policy.Remote {
				t.Errorf("%s policy = dir %q remote %v, want host root and local shadow marker false", name, req.Policy.WorkingDir, req.Policy.Remote)
			}
			if req.Policy.WorkspaceEnv != nil {
				t.Errorf("%s policy carries a preset map: %v", name, req.Policy.WorkspaceEnv)
			}
		}
	}
	if len(byTool["read"]) != 3 {
		t.Errorf("read requests = %d, want top-level, nested, and hook probe: %+v", len(byTool["read"]), byTool["read"])
	}
	readPaths := map[string]bool{}
	for _, req := range byTool["read"] {
		var fields map[string]any
		if err := json.Unmarshal(req.Arguments, &fields); err != nil {
			t.Fatal(err)
		}
		if p, _ := fields["path"].(string); p != "" {
			readPaths[p] = true
		}
	}
	for _, want := range []string{"a.txt", "nested.txt", "hook.txt"} {
		if !readPaths[want] {
			t.Errorf("read requests missing %q: %v", want, readPaths)
		}
	}
	for _, req := range reqs {
		if req.Tool == "bash" {
			if !envContains(req.Env, "POO_WS_TEST=from-preset") || envContains(req.Env, "POO_WS_TEST=inherited") {
				t.Errorf("bash env = %v, want the preset applied once over the scrubbed base", req.Env)
			}
		} else if len(req.Env) != 0 {
			t.Errorf("%s request carried client env: %v", req.Tool, req.Env)
		}
	}
	entries, err := os.ReadDir(local)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "sentinel" {
		t.Errorf("local working directory changed: %v", entries)
	}
}

func envContains(env []string, want string) bool {
	for _, entry := range env {
		if entry == want {
			return true
		}
	}
	return false
}

func TestNestedAndHookProbesFollowRemoteSelection(t *testing.T) {
	t.Run("default remote", func(t *testing.T) {
		d := &fakeRemoteDialer{}
		ws := &core.WorkspaceOptions{
			Remotes: map[string]core.RemoteWorkspace{"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"}},
			Default: "ws",
		}
		tool := &nestedWorkspaceTool{}
		hook := &probeToolHook{}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{
				{CallID: "1", Name: "nested", Arguments: remoteArgs(t, map[string]any{})},
				{CallID: "2", Name: "bash", Arguments: remoteArgs(t, map[string]any{"command": "echo hi"})},
			}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkspaceDialer = d.Dial
		opts.Workspaces = ws
		opts.BeforeTool = []core.BeforeToolHook{hook}
		opts.Tools = map[string]core.Tool{"read": read.New(), "nested": tool, "bash": bash.New()}
		opts.ToolOrder = []string{"read", "nested", "bash"}
		s := newTestSession(t, opts)
		runSession(t, s, "probe")
		client := d.client("ws")
		if client == nil {
			t.Fatal("default remote was not dialed")
		}
		reqs := client.requests()
		seen := map[string]int{}
		for _, req := range reqs {
			seen[req.Tool]++
			if req.Workspace != "ws" {
				t.Errorf("%s request workspace = %q, want ws", req.Tool, req.Workspace)
			}
			if hasWorkspaceArg(t, req.Arguments) {
				t.Errorf("%s probe carried workspace: %s", req.Tool, req.Arguments)
			}
		}
		if seen["read"] < 2 || seen["bash"] == 0 {
			t.Errorf("requests = %v, want nested and hook probe reads and bash", seen)
		}
		if got := toolResults(sink, "nested"); len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "remote:read") {
			t.Errorf("nested result = %+v, want the remote read", got)
		}
	})

	t.Run("explicit remote in a local-default session", func(t *testing.T) {
		local := t.TempDir()
		if err := os.WriteFile(filepath.Join(local, "hook.txt"), []byte("LOCAL-PROBE"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := &fakeRemoteDialer{}
		ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
			"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
		}}
		hook := &probeToolHook{}
		tool := &nestedWorkspaceTool{}
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{
			{CallID: "1", Name: "bash", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "command": "echo hi"})},
		}}, {text: "done"}})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = d.Dial
		opts.Workspaces = ws
		opts.BeforeTool = []core.BeforeToolHook{hook}
		opts.Tools = map[string]core.Tool{"bash": bash.New(), "read": read.New(), "nested": tool}
		opts.ToolOrder = []string{"bash", "read", "nested"}
		s := newTestSession(t, opts)
		runSession(t, s, "explicit remote")
		client := d.client("ws")
		if client == nil {
			t.Fatal("explicit remote was not dialed")
		}
		reqs := client.requests()
		byTool := map[string][]core.WorkspaceRequest{}
		for _, req := range reqs {
			byTool[req.Tool] = append(byTool[req.Tool], req)
		}
		if len(byTool["bash"]) != 1 || len(byTool["read"]) != 1 {
			t.Fatalf("requests by tool = bash %d read %d, want one each: %+v", len(byTool["bash"]), len(byTool["read"]), reqs)
		}
		probe := byTool["read"][0]
		if hasWorkspaceArg(t, probe.Arguments) {
			t.Errorf("inherited probe arguments carry workspace: %s", probe.Arguments)
		}
		if !strings.Contains(string(probe.Arguments), "hook.txt") {
			t.Errorf("inherited probe did not read the hook path: %s", probe.Arguments)
		}
		hook.mu.Lock()
		if len(hook.errs) != 1 || hook.errs[0] != nil {
			t.Errorf("hook probe errs = %v", hook.errs)
		}
		if len(hook.contexts) != 1 || !hook.contexts[0].Remote ||
			hook.contexts[0].WorkingDir != "/srv/remote/ws" ||
			hook.contexts[0].Workspace == nil || hook.contexts[0].Workspace.Name != "ws" {
			t.Errorf("hook contexts = %+v, want one remote context rooted at the workspace", hook.contexts)
		}
		hook.mu.Unlock()
		if got := toolResults(sink, "bash"); len(got) != 1 || got[0].IsError {
			t.Errorf("bash = %+v", got)
		}
	})
}

func TestRemoteWorkspaceForegroundCallNotPromoted(t *testing.T) {
	d := &fakeRemoteDialer{}
	entered := make(chan struct{})
	release := make(chan struct{})
	d.clientInit = func(c *fakeRemoteClient, _ core.WorkspaceTarget) {
		c.entered = entered
		c.callFn = func(context.Context, core.WorkspaceRequest) (core.ToolResult, error) {
			<-release
			return core.ToolResult{Text: "remote-foreground"}, nil
		}
	}
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"ws": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
	}}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "1", Name: "bash", Arguments: remoteArgs(t, map[string]any{"workspace": "ws", "command": "sleep 30"})}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	opts.Jobs = core.JobOptions{AutoBackground: 20 * time.Millisecond, Timeout: 5 * time.Second}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "run"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("remote call did not start")
	}
	timer := time.AfterFunc(120*time.Millisecond, func() { close(release) })
	defer timer.Stop()
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("settled %q, want end_turn", res.Reason)
	}
	if n := sink.count("job.started"); n != 0 {
		t.Fatalf("remote foreground call was promoted to %d jobs", n)
	}
	got := toolResults(sink, "bash")
	if len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "remote-foreground") {
		t.Fatalf("bash result = %+v, want the foreground remote result", got)
	}
}

func TestRemoteWorkspaceDuplicateIdentityQualified(t *testing.T) {
	d := &fakeRemoteDialer{roots: map[string]string{"a": "/srv/shared", "b": "/srv/shared"}}
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"a": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
			"b": {Address: "unix:///tmp/b.sock", CredentialEnv: "POO_KEY"},
		},
		Default: "a",
	}
	steps := callSteps(
		core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "path": "f"})},
		core.ToolCall{CallID: "2", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "path": "f"})},
		core.ToolCall{CallID: "3", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "path": "f"})},
		core.ToolCall{CallID: "4", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "path": "f"})},
		core.ToolCall{CallID: "5", Name: "read", Arguments: remoteArgs(t, map[string]any{"path": "f"})},
	)
	s, sink := remoteSession(t, d, ws, map[string]core.Tool{"read": read.New()}, []string{"read"}, steps...)
	runSession(t, s, "repeat")
	got := toolResults(sink, "read")
	if len(got) != 5 {
		t.Fatalf("results = %d, want 5", len(got))
	}
	// The consecutive a/b calls share a spelled root; distinct counts prove
	// the workspace name qualified the identity. The final a/default calls
	// share one key, proving explicit/default equivalence within a binding.
	want := []core.RepeatCounts{{Exact: 1, Near: 1}, {Exact: 1, Near: 1}, {Exact: 1, Near: 1}, {Exact: 2, Near: 2}, {Exact: 3, Near: 3}}
	for i, r := range got {
		if r.IsError {
			t.Fatalf("read %d failed: %s", i, r.Text)
		}
		counts := s.RepeatCountsFor(r.Handle)
		if counts != want[i] {
			t.Errorf("call %d counts = %+v, want %+v (remote keys must be qualified by workspace name)", i, counts, want[i])
		}
	}
}

func TestLocalAndRemoteCallsIndependent(t *testing.T) {
	local := t.TempDir()
	if err := os.WriteFile(filepath.Join(local, "f"), []byte("local-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &fakeRemoteDialer{roots: map[string]string{"remote": "/srv/remote"}}
	d.clientInit = func(c *fakeRemoteClient, _ core.WorkspaceTarget) {
		c.result = core.ToolResult{Text: "remote-data"}
	}
	ws := &core.WorkspaceOptions{
		Enabled: true,
		Remotes: map[string]core.RemoteWorkspace{
			"remote": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
		},
		Default: "remote",
	}
	steps := callSteps(
		core.ToolCall{CallID: "1", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "save", "name": "local", "path": local})},
		core.ToolCall{CallID: "2", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "local", "path": "f"})},
		core.ToolCall{CallID: "3", Name: "read", Arguments: remoteArgs(t, map[string]any{"path": "f"})},
		core.ToolCall{CallID: "4", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "remote", "path": "f"})},
		core.ToolCall{CallID: "5", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "list"})},
	)
	s, sink := remoteSession(t, d, ws, map[string]core.Tool{"read": read.New()}, []string{"read"}, steps...)
	runSession(t, s, "mixed")
	got := toolResults(sink, "read")
	if len(got) != 3 {
		t.Fatalf("reads = %d, want 3: %+v", len(got), got)
	}
	if got[0].IsError || !strings.Contains(got[0].Text, "local-data") || strings.Contains(got[0].Text, "remote-data") {
		t.Errorf("explicit local read = %+v, want the local tree", got[0])
	}
	if got[1].IsError || !strings.Contains(got[1].Text, "remote-data") {
		t.Errorf("default remote read = %+v, want the remote tree", got[1])
	}
	if got[2].IsError || !strings.Contains(got[2].Text, "remote-data") {
		t.Errorf("explicit remote read = %+v, want the remote tree", got[2])
	}
	client := d.client("remote")
	if client == nil {
		t.Fatal("remote was not dialed")
	}
	if reqs := client.requests(); len(reqs) != 2 {
		t.Fatalf("remote requests = %d, want only the two remote reads: %+v", len(reqs), reqs)
	}
	list := toolResults(sink, "workspaces")
	if len(list) != 2 {
		t.Fatalf("workspace results = %d, want 2", len(list))
	}
	if !strings.Contains(list[1].Text, "local") || !strings.Contains(list[1].Text, "remote") {
		t.Errorf("list does not show both workspace kinds: %q", list[1].Text)
	}
	if data, err := os.ReadFile(filepath.Join(local, "f")); err != nil || string(data) != "local-data" {
		t.Errorf("local file changed: %q, %v", data, err)
	}
}

type captureAsker struct {
	mu       sync.Mutex
	asks     []perm.Ask
	decision perm.Decision
}

func (a *captureAsker) Available() bool       { return true }
func (a *captureAsker) Budget() time.Duration { return time.Second }
func (a *captureAsker) Ask(_ context.Context, ask perm.Ask) (perm.Decision, error) {
	a.mu.Lock()
	a.asks = append(a.asks, ask)
	a.mu.Unlock()
	return a.decision, nil
}

type directoryHook struct {
	mu    sync.Mutex
	infos []core.ToolCallInfo
}

func (h *directoryHook) BeforeTool(_ core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	h.mu.Lock()
	h.infos = append(h.infos, info)
	h.mu.Unlock()
	return core.Allow(), nil
}

func TestRemoteWorkspaceClientsCloseWithSession(t *testing.T) {
	d := &fakeRemoteDialer{}
	ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"},
	}}
	s, sink := remoteSession(t, d, ws, map[string]core.Tool{"read": read.New()}, []string{"read"},
		callSteps(core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "path": "f"})})...)
	runSession(t, s, "read")
	if got := toolResults(sink, "read"); len(got) != 1 || got[0].IsError {
		t.Fatalf("read = %+v", got)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	client := d.client("api")
	if client == nil {
		t.Fatal("client was not dialed")
	}
	if got := client.closeCount(); got != 1 {
		t.Fatalf("client closed %d times on session Close, want 1", got)
	}
}

func TestPatchRefusesLocalWorkspaceSelection(t *testing.T) {
	root := t.TempDir()
	steps := callSteps(
		core.ToolCall{CallID: "1", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "save", "name": "local", "path": root})},
		core.ToolCall{CallID: "2", Name: "patch", Arguments: remoteArgs(t, map[string]any{"workspace": "local", "patch": "*** Begin Patch\n*** Add File: p.txt\n+hi\n*** End Patch\n"})},
	)
	tr := scripted(steps)
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools = map[string]core.Tool{"patch": patch.New()}
	opts.ToolOrder = []string{"patch"}
	opts.Workspaces = &core.WorkspaceOptions{Enabled: true}
	s := newTestSession(t, opts)
	runSession(t, s, "patch")
	got := toolResults(sink, "patch")
	if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, "patch: a workspace selection is only supported for a remote workspace") {
		t.Fatalf("patch = %+v, want the local workspace refusal", got)
	}
	if _, err := os.Stat(filepath.Join(root, "p.txt")); !os.IsNotExist(err) {
		t.Fatalf("patch wrote into the local workspace: %v", err)
	}
}

func TestRemoteFileMutationPermissionIdentity(t *testing.T) {
	local := t.TempDir()
	asker := &captureAsker{decision: perm.DecisionAllow}
	policy, err := perm.New(perm.Options{WorkingDir: local, Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatal(err)
	}
	const (
		root     = "/srv/shared"
		credA    = "POO_F2_CRED_ENV_A"
		credB    = "POO_F2_CRED_ENV_B"
		addrA    = "unix:///tmp/poo-f2-address-a-sentinel.sock"
		addrB    = "unix:///tmp/poo-f2-address-b-sentinel.sock"
		patchDoc = "*** Begin Patch\n*** Update File: f.txt\n@@\n-x\n+y\n*** End Patch\n"
	)
	d := &fakeRemoteDialer{roots: map[string]string{"a": root, "b": root}}
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"a": {Address: addrA, CredentialEnv: credA, Preset: "dev", Description: "a tree"},
			"b": {Address: addrB, CredentialEnv: credB, Preset: "dev", Description: "b tree"},
		},
		Default: "a",
		Presets: map[string]map[string]string{"dev": {"POO_F2": "1"}},
	}
	calls := []core.ToolCall{
		{CallID: "1", Name: "write", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "path": "f.txt", "content": "x\n"})},
		{CallID: "2", Name: "write", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "path": "f.txt", "content": "x\n"})},
		{CallID: "3", Name: "write", Arguments: remoteArgs(t, map[string]any{"path": "f.txt", "content": "x\n"})},
		{CallID: "4", Name: "edit", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "path": "f.txt", "old": "x", "new": "y"})},
		{CallID: "5", Name: "edit", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "path": "f.txt", "old": "x", "new": "y"})},
		{CallID: "6", Name: "patch", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "patch": patchDoc})},
		{CallID: "7", Name: "patch", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "patch": patchDoc})},
	}
	hook := &directoryHook{}
	tr := scripted(callSteps(calls...))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	opts.Policy = policy
	opts.BeforeTool = []core.BeforeToolHook{hook}
	opts.Tools = map[string]core.Tool{
		"write": write.New(), "edit": edit.New(), "patch": patch.New(),
	}
	opts.ToolOrder = []string{"write", "edit", "patch"}
	s := newTestSession(t, opts)
	runSession(t, s, "mutations")

	for _, tool := range []string{"write", "edit", "patch"} {
		got := toolResults(sink, tool)
		if len(got) == 0 {
			t.Fatalf("%s produced no result", tool)
		}
		for _, r := range got {
			if r.IsError {
				t.Fatalf("%s failed: %s", tool, r.Text)
			}
		}
	}
	names := []string{"a", "b", "a", "a", "b", "a", "b"}
	descriptions := []string{"a tree", "b tree", "a tree", "a tree", "b tree", "a tree", "b tree"}
	asker.mu.Lock()
	asks := append([]perm.Ask(nil), asker.asks...)
	asker.mu.Unlock()
	if len(asks) != len(calls) {
		t.Fatalf("asks = %d, want %d", len(asks), len(calls))
	}
	hook.mu.Lock()
	infos := append([]core.ToolCallInfo(nil), hook.infos...)
	hook.mu.Unlock()
	if len(infos) != len(calls) {
		t.Fatalf("hook infos = %d, want %d", len(infos), len(calls))
	}
	for i, info := range infos {
		name, desc := names[i], descriptions[i]
		wantPrefix := fmt.Sprintf(`[%s: %q preset %q] `, name, root, "dev")
		if !info.Remote || info.WorkingDir != root {
			t.Errorf("call %d hook info = remote %v dir %q, want remote root %q", i, info.Remote, info.WorkingDir, root)
		}
		if hasWorkspaceArg(t, info.Arguments) {
			t.Errorf("call %d hook arguments carry workspace: %s", i, info.Arguments)
		}
		summary := info.Prepared.Summary()
		if !strings.HasPrefix(summary, wantPrefix) {
			t.Errorf("call %d summary = %q, want prefix %q", i, summary, wantPrefix)
		}
		if asker, ok := info.Prepared.(core.AskSummaryer); ok {
			if got := asker.AskSummary(); !strings.HasPrefix(got, wantPrefix) {
				t.Errorf("call %d ask summary = %q, want prefix %q", i, got, wantPrefix)
			}
		}
		evidencer, ok := info.Prepared.(core.EvidenceArgumenter)
		if !ok {
			t.Fatalf("call %d has no evidence arguments", i)
		}
		var evidence struct {
			Workspace *core.WorkspaceProjection `json:"workspace"`
		}
		if err := json.Unmarshal(evidencer.EvidenceArguments(), &evidence); err != nil {
			t.Fatalf("call %d evidence: %v", i, err)
		}
		if evidence.Workspace == nil || evidence.Workspace.Name != name || evidence.Workspace.Path != root || evidence.Workspace.Preset != "dev" || evidence.Workspace.Description != desc {
			t.Errorf("call %d evidence workspace = %+v, want %s/%s/%s/%s", i, evidence.Workspace, name, root, "dev", desc)
		}
		if info.Workspace == nil || info.Workspace.Name != name || info.Workspace.Path != root || info.Workspace.Preset != "dev" || info.Workspace.Description != desc {
			t.Errorf("call %d hook workspace = %+v, want %s/%s/%s/%s", i, info.Workspace, name, root, "dev", desc)
		}
		ask := asks[i]
		if ask.WorkingDir != root {
			t.Errorf("call %d ask working dir = %q, want %q", i, ask.WorkingDir, root)
		}
		if ask.Workspace == nil || ask.Workspace.Name != name || ask.Workspace.Path != root || ask.Workspace.Preset != "dev" || ask.Workspace.Description != desc {
			t.Errorf("call %d ask workspace = %+v, want %s/%s/%s/%s", i, ask.Workspace, name, root, "dev", desc)
		}
		if !strings.HasPrefix(ask.Summary, wantPrefix) {
			t.Errorf("call %d ask summary = %q, want prefix %q", i, ask.Summary, wantPrefix)
		}
		askJSON, err := json.Marshal(ask)
		if err != nil {
			t.Fatalf("call %d ask JSON: %v", i, err)
		}
		var decoded struct {
			Workspace *core.WorkspaceProjection `json:"workspace"`
		}
		if err := json.Unmarshal(askJSON, &decoded); err != nil {
			t.Fatalf("call %d decode ask JSON: %v", i, err)
		}
		if decoded.Workspace == nil || decoded.Workspace.Name != name || decoded.Workspace.Path != root {
			t.Errorf("call %d ask JSON workspace = %+v, want %s at %s", i, decoded.Workspace, name, root)
		}
		for _, bad := range []string{addrA, addrB, credA, credB} {
			if strings.Contains(fmt.Sprintf("%+v", ask), bad) || strings.Contains(string(askJSON), bad) || strings.Contains(string(evidencer.EvidenceArguments()), bad) || strings.Contains(summary, bad) {
				t.Errorf("call %d leaks %q", i, bad)
			}
		}
	}
	// Explicit and default selection of the same binding share one identity.
	if *asks[0].Workspace != *asks[2].Workspace || *infos[0].Workspace != *infos[2].Workspace {
		t.Errorf("explicit and default workspace identity differs: ask %+v vs %+v, hook %+v vs %+v", asks[0].Workspace, asks[2].Workspace, infos[0].Workspace, infos[2].Workspace)
	}
	explicit, byDefault := infos[0], infos[2]
	if explicit.Prepared.Summary() != byDefault.Prepared.Summary() {
		t.Errorf("explicit summary %q != default summary %q", explicit.Prepared.Summary(), byDefault.Prepared.Summary())
	}
	if string(explicit.Prepared.(core.EvidenceArgumenter).EvidenceArguments()) != string(byDefault.Prepared.(core.EvidenceArgumenter).EvidenceArguments()) {
		t.Errorf("explicit and default evidence differ: %s vs %s", explicit.Prepared.(core.EvidenceArgumenter).EvidenceArguments(), byDefault.Prepared.(core.EvidenceArgumenter).EvidenceArguments())
	}
	// Identical calls against two same-spelled roots stay distinguishable.
	if *asks[0].Workspace == *asks[1].Workspace || asks[0].Summary == asks[1].Summary {
		t.Error("identical writes against two same-spelled remotes share ask identity")
	}
	if string(infos[0].Prepared.(core.EvidenceArgumenter).EvidenceArguments()) == string(infos[1].Prepared.(core.EvidenceArgumenter).EvidenceArguments()) {
		t.Error("identical writes against two same-spelled remotes have identical evidence")
	}
	for _, r := range []string{addrA, addrB, credA, credB} {
		if strings.Contains(recordsText(sink), r) {
			t.Errorf("session records leak %q", r)
		}
	}

	t.Run("read-only file tools carry identity", func(t *testing.T) {
		d := &fakeRemoteDialer{roots: map[string]string{"a": root, "b": root}}
		hook := &directoryHook{}
		calls := []core.ToolCall{
			{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "path": "f.txt"})},
			{CallID: "2", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "path": "f.txt"})},
			{CallID: "3", Name: "grep", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "pattern": "x", "path": "src"})},
			{CallID: "4", Name: "grep", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "pattern": "x", "path": "src"})},
			{CallID: "5", Name: "codegraph", Arguments: remoteArgs(t, map[string]any{"workspace": "a", "verb": "defs", "symbol": "Foo", "path": "src"})},
			{CallID: "6", Name: "codegraph", Arguments: remoteArgs(t, map[string]any{"workspace": "b", "verb": "defs", "symbol": "Foo", "path": "src"})},
		}
		tr := scripted(callSteps(calls...))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = d.Dial
		opts.Workspaces = ws
		opts.BeforeTool = []core.BeforeToolHook{hook}
		opts.Tools = map[string]core.Tool{"read": read.New(), "grep": grep.New(), "codegraph": codegraph.New()}
		opts.ToolOrder = []string{"read", "grep", "codegraph"}
		runSession(t, newTestSession(t, opts), "read only")
		hook.mu.Lock()
		infos := append([]core.ToolCallInfo(nil), hook.infos...)
		hook.mu.Unlock()
		if len(infos) != len(calls) {
			t.Fatalf("hook infos = %d, want %d", len(infos), len(calls))
		}
		for i, info := range infos {
			name := "a"
			if i%2 == 1 {
				name = "b"
			}
			prefix := fmt.Sprintf(`[%s: %q preset %q] `, name, root, "dev")
			if !strings.HasPrefix(info.Prepared.Summary(), prefix) {
				t.Errorf("call %d summary = %q, want prefix %q", i, info.Prepared.Summary(), prefix)
			}
			var evidence struct {
				Workspace *core.WorkspaceProjection `json:"workspace"`
			}
			if err := json.Unmarshal(info.Prepared.(core.EvidenceArgumenter).EvidenceArguments(), &evidence); err != nil {
				t.Fatal(err)
			}
			if evidence.Workspace == nil || evidence.Workspace.Name != name {
				t.Errorf("call %d evidence workspace = %+v, want %s", i, evidence.Workspace, name)
			}
		}
	})

	t.Run("local evidence stays unchanged", func(t *testing.T) {
		root := t.TempDir()
		hook := &directoryHook{}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "write", Arguments: remoteArgs(t, map[string]any{"path": "f.txt", "content": "x\n"})}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = root
		opts.Workspaces = &core.WorkspaceOptions{Enabled: true}
		opts.BeforeTool = []core.BeforeToolHook{hook}
		opts.Tools = map[string]core.Tool{"write": write.New()}
		opts.ToolOrder = []string{"write"}
		runSession(t, newTestSession(t, opts), "local")
		hook.mu.Lock()
		infos := append([]core.ToolCallInfo(nil), hook.infos...)
		hook.mu.Unlock()
		if len(infos) != 1 {
			t.Fatalf("hook infos = %d, want 1", len(infos))
		}
		if infos[0].Workspace != nil || infos[0].Remote {
			t.Errorf("local hook info = workspace %+v remote %v, want none", infos[0].Workspace, infos[0].Remote)
		}
		if got := infos[0].Prepared.Summary(); got != "f.txt (write)" {
			t.Errorf("local summary = %q, want unchanged local summary", got)
		}
		evidencer, ok := infos[0].Prepared.(core.EvidenceArgumenter)
		if !ok {
			t.Fatal("local write has no evidence arguments")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(evidencer.EvidenceArguments(), &fields); err != nil {
			t.Fatal(err)
		}
		if _, present := fields["workspace"]; present {
			t.Errorf("local evidence carries workspace: %s", evidencer.EvidenceArguments())
		}
	})
}

func TestRemotePermissionAndHookDirectory(t *testing.T) {
	local := t.TempDir()
	asker := &captureAsker{decision: perm.DecisionAllow}
	policy, err := perm.New(perm.Options{WorkingDir: local, Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeRemoteDialer{}
	const address = "unix:///tmp/poo-perm-sock"
	const credEnv = "POO_PERM_SECRET_ENV"
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: address, CredentialEnv: credEnv, Preset: "dev", Description: "api tree"},
		},
		Default: "api",
		Presets: map[string]map[string]string{"dev": {"POO_P": "1"}},
	}
	hook := &directoryHook{}
	tr := scripted(callSteps(
		core.ToolCall{CallID: "1", Name: "bash", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "command": "echo one"})},
		core.ToolCall{CallID: "2", Name: "bash", Arguments: remoteArgs(t, map[string]any{"command": "echo one"})},
	))
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = ws
	opts.Policy = policy
	opts.BeforeTool = []core.BeforeToolHook{hook}
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	s := newTestSession(t, opts)
	runSession(t, s, "permission")
	root := "/srv/remote/api"
	asker.mu.Lock()
	asks := append([]perm.Ask(nil), asker.asks...)
	asker.mu.Unlock()
	if len(asks) != 2 {
		t.Fatalf("asks = %d, want 2 (explicit and default equivalence): %+v", len(asks), asks)
	}
	for i, ask := range asks {
		if ask.WorkingDir != root {
			t.Errorf("ask %d working dir = %q, want %q", i, ask.WorkingDir, root)
		}
		for _, bad := range []string{address, credEnv} {
			if strings.Contains(fmt.Sprint(ask), bad) {
				t.Errorf("ask %d leaks %q: %+v", i, bad, ask)
			}
		}
	}
	hook.mu.Lock()
	infos := append([]core.ToolCallInfo(nil), hook.infos...)
	hook.mu.Unlock()
	if len(infos) != 2 {
		t.Fatalf("hook infos = %d, want 2", len(infos))
	}
	for i, info := range infos {
		if !info.Remote || info.WorkingDir != root {
			t.Errorf("hook info %d = remote %v dir %q, want remote root %q", i, info.Remote, info.WorkingDir, root)
		}
		if hasWorkspaceArg(t, info.Arguments) {
			t.Errorf("hook info %d arguments still carry workspace: %s", i, info.Arguments)
		}
		summary := info.Prepared.Summary()
		if !strings.Contains(summary, "api") || !strings.Contains(summary, root) || !strings.Contains(summary, "dev") {
			t.Errorf("hook summary %d = %q, want sanitized workspace metadata", i, summary)
		}
		if ev, ok := info.Prepared.(core.EvidenceArgumenter); ok {
			evText := string(ev.EvidenceArguments())
			if strings.Contains(evText, address) || strings.Contains(evText, credEnv) {
				t.Errorf("evidence leaks connection metadata: %s", evText)
			}
			if !strings.Contains(evText, `"name":"api"`) || !strings.Contains(evText, root) {
				t.Errorf("evidence = %s, want sanitized workspace metadata", evText)
			}
		}
	}
	if strings.Contains(recordsText(sink), address) || strings.Contains(recordsText(sink), credEnv) {
		t.Error("session records leaked remote connection metadata")
	}
}
