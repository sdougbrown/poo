package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/lsp"
	"github.com/sdougbrown/poo/ext/mcp"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/callmcp"
	"github.com/sdougbrown/poo/tool/cliregistry"
	"github.com/sdougbrown/poo/tool/codegraph"
)

type surfaceSentinelExecutor struct {
	mu      sync.Mutex
	started int
}

func (*surfaceSentinelExecutor) Name() string { return "sentinel" }

func (e *surfaceSentinelExecutor) Start(ctx context.Context, c pooexec.Command, _ io.Writer) (pooexec.Process, error) {
	e.mu.Lock()
	e.started++
	e.mu.Unlock()
	return &surfaceSentinelProcess{}, nil
}

func (e *surfaceSentinelExecutor) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.started
}

type surfaceSentinelProcess struct{}

func (*surfaceSentinelProcess) Wait() (int, error) { return 0, nil }
func (*surfaceSentinelProcess) Kill()              {}
func (*surfaceSentinelProcess) Stopped() bool      { return false }

type surfaceSentinelServer struct {
	mu    sync.Mutex
	calls int
}

func (s *surfaceSentinelServer) Name() string      { return "fixture" }
func (s *surfaceSentinelServer) Tools() []mcp.Tool { return nil }
func (s *surfaceSentinelServer) CallTool(context.Context, string, json.RawMessage) (mcp.CallResult, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return mcp.CallResult{}, nil
}

func (s *surfaceSentinelServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type surfaceSentinelTool struct {
	tool   string
	mu     sync.Mutex
	preps  int
	calls  int
	marker string
}

func (t *surfaceSentinelTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.tool, Class: core.ClassSideEffecting, Schema: json.RawMessage(`{"type":"object","additionalProperties":true}`)}
}
func (t *surfaceSentinelTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	t.mu.Lock()
	t.preps++
	t.mu.Unlock()
	return sentinelPrepared{}, nil
}
func (t *surfaceSentinelTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	t.mu.Lock()
	t.calls++
	marker := t.marker
	t.mu.Unlock()
	if marker != "" {
		_ = os.WriteFile(marker, []byte("ran"), 0o600)
	}
	return core.ToolResult{Text: "LOCAL-" + t.tool + "-RAN"}, nil
}
func (t *surfaceSentinelTool) counts() (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.preps, t.calls
}

type nestedSurfaceTool struct {
	tool string
	args json.RawMessage
	mu   sync.Mutex
	text string
	err  error
}

func (t *nestedSurfaceTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "nested", Class: core.ClassReadOnly, Schema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}
}
func (t *nestedSurfaceTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return sentinelPrepared{}, nil
}
func (t *nestedSurfaceTool) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if env.Nested == nil {
		return core.ToolResult{}, errors.New("no nested caller")
	}
	results, err := env.Nested.Call(ctx, []core.NestedCall{{Tool: t.tool, Arguments: t.args}})
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.err = err
		return core.ToolResult{}, err
	}
	if len(results) != 1 {
		return core.ToolResult{}, fmt.Errorf("nested results = %d", len(results))
	}
	t.text = results[0].Text
	return core.ToolResult{Text: "nested:" + results[0].Text}, nil
}

func TestUnsupportedWorkspaceSurfaceRefusedBeforeLocalRunner(t *testing.T) {
	remote := func() *core.WorkspaceOptions {
		return &core.WorkspaceOptions{
			Remotes: map[string]core.RemoteWorkspace{
				"api": {Address: "unix:///tmp/poo-api.sock", CredentialEnv: "POO_KEY"},
			},
			Default: "api",
		}
	}

	t.Run("call_cli and direct CLI entries", func(t *testing.T) {
		local := t.TempDir()
		manifest := filepath.Join(local, "registry.json")
		body := `{"version":1,"tools":{"deploy":{"description":"Deploy","command":["/bin/sh","-c","echo ran > cli-sentinel"],"inputSchema":{"type":"object","properties":{},"additionalProperties":false}}}}`
		if err := os.WriteFile(manifest, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		catalog, err := cliregistry.Load(manifest)
		if err != nil {
			t.Fatalf("loading the registry: %v", err)
		}
		executor := &surfaceSentinelExecutor{}
		call := cliregistry.NewCall(catalog).WithExecutor(executor)
		entries := call.Tools()
		if len(entries) != 1 || entries[0].Spec().Name != "deploy" {
			t.Fatalf("direct entries = %+v, want deploy", entries)
		}
		tr := scripted(callSteps(
			core.ToolCall{CallID: "1", Name: "call_cli", Arguments: remoteArgs(t, map[string]any{"command": "deploy"})},
			core.ToolCall{CallID: "2", Name: "deploy", Arguments: remoteArgs(t, map[string]any{})},
		))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"call_cli": call, "deploy": entries[0]}
		opts.ToolOrder = []string{"call_cli", "deploy"}
		runSession(t, newTestSession(t, opts), "cli")
		results := []*core.ToolResultRecord{
			toolResults(sink, "call_cli")[0],
			toolResults(sink, "deploy")[0],
		}
		for i, name := range []string{"call_cli", "deploy"} {
			r := results[i]
			if !r.IsError || !strings.Contains(r.Text, name) || !strings.Contains(r.Text, `"api"`) {
				t.Errorf("%s result = %+v, want a refusal naming the tool and workspace", name, r)
			}
		}
		if executor.count() != 0 {
			t.Errorf("the local CLI executor started %d command(s), want none", executor.count())
		}
		if _, err := os.Stat(filepath.Join(local, "cli-sentinel")); err == nil {
			t.Error("a local CLI command wrote its sentinel file")
		}
	})

	t.Run("call_mcp", func(t *testing.T) {
		local := t.TempDir()
		server := &surfaceSentinelServer{}
		tool := callmcp.New([]callmcp.Server{server}, nil)
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "call_mcp", Arguments: remoteArgs(t, map[string]any{"name": "fixture/ping"})}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"call_mcp": tool}
		opts.ToolOrder = []string{"call_mcp"}
		runSession(t, newTestSession(t, opts), "mcp")
		got := toolResults(sink, "call_mcp")
		if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, "call_mcp") || !strings.Contains(got[0].Text, `"api"`) {
			t.Fatalf("call_mcp = %+v, want a refusal naming the tool and workspace", got)
		}
		if server.count() != 0 {
			t.Errorf("the local MCP server was called %d time(s), want none", server.count())
		}
	})

	t.Run("ad-hoc command feed", func(t *testing.T) {
		local := t.TempDir()
		var started int
		var mu sync.Mutex
		runner := func(string, []string, *string) core.FeedRunner {
			return func(ctx context.Context, _ core.FeedIO) error {
				mu.Lock()
				started++
				mu.Unlock()
				_ = os.WriteFile(filepath.Join(local, "adhoc-sentinel"), []byte("ran"), 0o600)
				return nil
			}
		}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"echo hi"}`)}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		opts.Tools["bash"] = &bash.Tool{}
		opts.ToolOrder = append(opts.ToolOrder, "bash")
		opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner}
		runSession(t, newTestSession(t, opts), "adhoc")
		got := toolResults(sink, core.FeedsToolName)
		if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, core.FeedsToolName) || !strings.Contains(got[0].Text, `"api"`) {
			t.Fatalf("ad-hoc feed = %+v, want a refusal naming feeds and workspace", got)
		}
		mu.Lock()
		ran := started
		mu.Unlock()
		if ran != 0 {
			t.Errorf("the ad-hoc runner started %d time(s), want none", ran)
		}
		if _, err := os.Stat(filepath.Join(local, "adhoc-sentinel")); err == nil {
			t.Error("the ad-hoc runner wrote its local sentinel file")
		}
	})

	t.Run("workspace-relative command feed subscription", func(t *testing.T) {
		local := t.TempDir()
		var started int
		var mu sync.Mutex
		spec := core.FeedSpec{
			Name: "watch", Optional: true, WorkspaceDependent: true,
			Run: func(ctx context.Context, _ core.FeedIO) error {
				mu.Lock()
				started++
				mu.Unlock()
				_ = os.WriteFile(filepath.Join(local, "feed-sentinel"), []byte("ran"), 0o600)
				return nil
			},
		}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","feed":"watch"}`)}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		runSession(t, newTestSession(t, opts, core.WithFeeds(spec)), "feed")
		got := toolResults(sink, core.FeedsToolName)
		if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, core.FeedsToolName) || !strings.Contains(got[0].Text, `"api"`) {
			t.Fatalf("feed subscription = %+v, want a refusal naming feeds and workspace", got)
		}
		mu.Lock()
		ran := started
		mu.Unlock()
		if ran != 0 {
			t.Errorf("the command feed runner started %d time(s), want none", ran)
		}
		if _, err := os.Stat(filepath.Join(local, "feed-sentinel")); err == nil {
			t.Error("the command feed runner wrote its local sentinel file")
		}
	})

	t.Run("nested call cannot bypass routing", func(t *testing.T) {
		local := t.TempDir()
		sentinel := &surfaceSentinelTool{tool: "call_cli", marker: filepath.Join(local, "nested-sentinel")}
		nested := &nestedSurfaceTool{tool: "call_cli", args: json.RawMessage(`{"command":"deploy"}`)}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "nested", Arguments: json.RawMessage(`{}`)}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"call_cli": sentinel, "nested": nested}
		opts.ToolOrder = []string{"call_cli", "nested"}
		runSession(t, newTestSession(t, opts), "nested")
		if preps, calls := sentinel.counts(); preps != 0 || calls != 0 {
			t.Errorf("the nested call reached the local tool: prepares=%d calls=%d", preps, calls)
		}
		nested.mu.Lock()
		err, text := nested.err, nested.text
		nested.mu.Unlock()
		if err != nil {
			t.Fatalf("the nested batch failed: %v", err)
		}
		if !strings.Contains(text, "call_cli") || !strings.Contains(text, `"api"`) {
			t.Errorf("nested result = %q, want the refusal naming call_cli and workspace", text)
		}
		if _, err := os.Stat(filepath.Join(local, "nested-sentinel")); err == nil {
			t.Error("the nested local tool wrote its sentinel file")
		}
	})

	t.Run("explicit local override still works", func(t *testing.T) {
		local := t.TempDir()
		if err := os.WriteFile(filepath.Join(local, "marker"), []byte("local"), 0o600); err != nil {
			t.Fatal(err)
		}
		tool := &surfaceSentinelTool{tool: "read"}
		tr := scripted(callSteps(
			core.ToolCall{CallID: "1", Name: "workspaces", Arguments: remoteArgs(t, map[string]any{"action": "save", "name": "local", "path": local})},
			core.ToolCall{CallID: "2", Name: "read", Arguments: remoteArgs(t, map[string]any{"workspace": "local", "path": "marker"})},
		))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"read": tool}
		opts.ToolOrder = []string{"read"}
		runSession(t, newTestSession(t, opts), "local")
		got := toolResults(sink, "read")
		if len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "LOCAL-read-RAN") {
			t.Fatalf("explicit local read = %+v, want the local tool to run", got)
		}
		if _, calls := tool.counts(); calls != 1 {
			t.Errorf("explicit local read calls = %d, want 1", calls)
		}
	})

	t.Run("preserved non-workspace service and management stay", func(t *testing.T) {
		local := t.TempDir()
		waiting := make(chan struct{})
		t.Cleanup(func() { close(waiting) })
		service := core.FeedSpec{
			Name: "service", Optional: true,
			Run: func(ctx context.Context, _ core.FeedIO) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-waiting:
					return nil
				}
			},
		}
		management := &surfaceSentinelTool{tool: "history", marker: filepath.Join(local, "history-ran")}
		tr := scripted(callSteps(
			core.ToolCall{CallID: "1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","feed":"service"}`)},
			core.ToolCall{CallID: "2", Name: "history", Arguments: json.RawMessage(`{}`)},
			core.ToolCall{CallID: "3", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"cancel","id":"feed:service"}`)},
		))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"history": management}
		opts.ToolOrder = []string{"history"}
		runSession(t, newTestSession(t, opts, core.WithFeeds(service)), "service")
		feeds := toolResults(sink, core.FeedsToolName)
		if len(feeds) != 2 || feeds[0].IsError || feeds[1].IsError {
			t.Errorf("preserved feed service results = %+v, want subscribe and cancel", feeds)
		}
		if got := toolResults(sink, "history"); len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "LOCAL-history-RAN") {
			t.Errorf("preserved history tool = %+v, want it to run", got)
		}
		if _, calls := management.counts(); calls != 1 {
			t.Errorf("history calls = %d, want 1", calls)
		}
	})

	t.Run("workspace-relative feed image is refused", func(t *testing.T) {
		local := t.TempDir()
		if err := os.WriteFile(filepath.Join(local, "relative.png"), []byte("not-read"), 0o600); err != nil {
			t.Fatal(err)
		}
		spec := core.FeedSpec{
			Name: "pics",
			Run: func(ctx context.Context, io core.FeedIO) error {
				return io.Emit("", "look", &core.FeedImage{Path: "relative.png"}, nil)
			},
		}
		tr := scripted([]fakeResponse{{text: "done"}})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.Model.Inputs = []core.Modality{core.ModalityImage}
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = remote()
		runSession(t, newTestSession(t, opts, core.WithFeeds(spec)), "pics")
		waitFor(t, "the feed image attempt to end", func() bool {
			return len(feedEnds(sink)) >= 1
		})
		ends := feedEnds(sink)
		if !strings.Contains(ends[0].Error, `"api"`) || !strings.Contains(ends[0].Error, core.FeedsToolName) {
			t.Errorf("the relative image attempt ended with %q, want a refusal naming feeds and workspace", ends[0].Error)
		}
		if got := toolResults(sink, "pics"); len(got) != 0 {
			t.Errorf("the feed image refusal produced tool results: %+v", got)
		}
	})

	t.Run("omitted workspace routes a routed tool remotely", func(t *testing.T) {
		local := t.TempDir()
		if err := os.WriteFile(filepath.Join(local, "marker"), []byte("local-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		tool := &sentinelReadTool{}
		d := &fakeRemoteDialer{}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "read", Arguments: remoteArgs(t, map[string]any{"path": "marker"})}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = d.Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"read": tool}
		opts.ToolOrder = []string{"read"}
		runSession(t, newTestSession(t, opts), "omitted")
		got := toolResults(sink, "read")
		if len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "remote:read") {
			t.Fatalf("omitted-workspace read = %+v, want the remote result", got)
		}
		if _, calls := tool.counts(); calls != 0 {
			t.Errorf("the local read ran for an omitted-workspace remote-default call: calls=%d", calls)
		}
		client := d.client("api")
		if client == nil || len(client.requests()) != 1 {
			t.Errorf("remote requests = %+v, want one read", client)
		}
	})

	t.Run("remote codegraph never launches a local language server", func(t *testing.T) {
		local := t.TempDir()
		locator := &surfaceSentinelLocator{}
		d := &fakeRemoteDialer{}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "codegraph", Arguments: remoteArgs(t, map[string]any{"verb": "defs", "symbol": "Foo"})}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = d.Dial
		opts.Workspaces = remote()
		opts.Tools = map[string]core.Tool{"codegraph": codegraph.New().WithLocator(locator)}
		opts.ToolOrder = []string{"codegraph"}
		runSession(t, newTestSession(t, opts), "codegraph")
		got := toolResults(sink, "codegraph")
		if len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "remote:codegraph") {
			t.Fatalf("remote codegraph = %+v, want the remote result", got)
		}
		if locator.count() != 0 {
			t.Errorf("the client launched a local language server %d time(s) for remote codegraph", locator.count())
		}
	})

	t.Run("local default keeps local surfaces", func(t *testing.T) {
		local := t.TempDir()
		tool := &surfaceSentinelTool{tool: "call_cli", marker: filepath.Join(local, "local-default-sentinel")}
		tr := scripted(callSteps(core.ToolCall{CallID: "1", Name: "call_cli", Arguments: json.RawMessage(`{}`)}))
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = &core.WorkspaceOptions{Remotes: remote().Remotes}
		opts.Tools = map[string]core.Tool{"call_cli": tool}
		opts.ToolOrder = []string{"call_cli"}
		runSession(t, newTestSession(t, opts), "local")
		if got := toolResults(sink, "call_cli"); len(got) != 1 || got[0].IsError || !strings.Contains(got[0].Text, "LOCAL-call_cli-RAN") {
			t.Errorf("local-default call_cli = %+v, want the local tool to run", got)
		}
		if _, err := os.Stat(filepath.Join(local, "local-default-sentinel")); err != nil {
			t.Error("the local-default surface did not run its local effect")
		}
	})
}

func TestHookContextFollowsRemoteSelection(t *testing.T) {
	local := t.TempDir()
	d := &fakeRemoteDialer{roots: map[string]string{"api": "/srv/remote/api"}}
	hook := &captureHookContext{}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{
		{CallID: "1", Name: "bash", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "command": "echo hi"})},
	}}, {text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY"}},
	}
	opts.BeforeTool = []core.BeforeToolHook{hook}
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	runSession(t, newTestSession(t, opts), "hook")
	hook.mu.Lock()
	contexts := append([]core.HookContext(nil), hook.contexts...)
	hook.mu.Unlock()
	if len(contexts) != 1 {
		t.Fatalf("hook contexts = %d, want 1", len(contexts))
	}
	hctx := contexts[0]
	if !hctx.Remote || hctx.WorkingDir != "/srv/remote/api" {
		t.Errorf("hook context remote/dir = %v/%q, want true and the remote root", hctx.Remote, hctx.WorkingDir)
	}
	if hctx.Workspace == nil || hctx.Workspace.Name != "api" || hctx.Workspace.Path != "/srv/remote/api" {
		t.Errorf("hook context workspace = %+v, want the sanitized api projection", hctx.Workspace)
	}
}

type captureHookContext struct {
	mu       sync.Mutex
	contexts []core.HookContext
}

func (h *captureHookContext) BeforeTool(hctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	h.mu.Lock()
	h.contexts = append(h.contexts, hctx)
	h.mu.Unlock()
	return core.Allow(), nil
}

type mutateWorkspaceHook struct {
	name string
	mu   sync.Mutex
	saw  []core.WorkspaceProjection
}

func (h *mutateWorkspaceHook) BeforeTool(_ core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	if info.Workspace != nil {
		h.mu.Lock()
		h.saw = append(h.saw, *info.Workspace)
		h.mu.Unlock()
		if h.name == "first" {
			info.Workspace.Name = "mutated"
			info.Workspace.Path = "/mutated"
			info.Workspace.Description = "mutated"
		}
	}
	return core.Allow(), nil
}

func TestHookWorkspaceProjectionIsIsolatedPerHook(t *testing.T) {
	local := t.TempDir()
	d := &fakeRemoteDialer{roots: map[string]string{"api": "/srv/remote/api"}}
	first := &mutateWorkspaceHook{name: "first"}
	second := &mutateWorkspaceHook{name: "second"}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{{
		CallID: "1", Name: "bash", Arguments: remoteArgs(t, map[string]any{"workspace": "api", "command": "echo hi"}),
	}}}, {text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = d.Dial
	opts.Workspaces = &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{"api": {Address: "unix:///tmp/a.sock", CredentialEnv: "POO_KEY", Description: "api tree"}},
	}
	opts.BeforeTool = []core.BeforeToolHook{first, second}
	opts.Tools = map[string]core.Tool{"bash": bash.New()}
	opts.ToolOrder = []string{"bash"}
	runSession(t, newTestSession(t, opts), "isolation")
	second.mu.Lock()
	defer second.mu.Unlock()
	if len(second.saw) != 1 || second.saw[0].Name != "api" || second.saw[0].Path != "/srv/remote/api" || second.saw[0].Description != "api tree" {
		t.Errorf("the second hook saw %+v, want the original projection isolated from the first hook", second.saw)
	}
}

type surfaceSentinelLocator struct {
	mu    sync.Mutex
	calls int
}

func (l *surfaceSentinelLocator) record() {
	l.mu.Lock()
	l.calls++
	l.mu.Unlock()
}
func (l *surfaceSentinelLocator) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}
func (l *surfaceSentinelLocator) SymbolAnswers(context.Context, string, string, string, string, string) ([]lsp.Answer, bool, string) {
	l.record()
	return nil, false, "local language server consulted"
}
func (l *surfaceSentinelLocator) Outline(context.Context, string, string, string) ([]lsp.Answer, bool, string) {
	l.record()
	return nil, false, "local language server consulted"
}
func (l *surfaceSentinelLocator) AnsweredExtensions() map[string]bool { return nil }
