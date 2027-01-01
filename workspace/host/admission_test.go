//go:build linux

package host_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
)

type admissionPrepared struct{}

func (admissionPrepared) Summary() string { return "admission" }

type admissionTool struct {
	name         string
	prepared     atomic.Int32
	called       atomic.Int32
	panicPrepare atomic.Bool
	panicCall    atomic.Bool
}

func (t *admissionTool) Spec() core.ToolSpec { return core.ToolSpec{Name: t.name} }
func (t *admissionTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	t.prepared.Add(1)
	if t.panicPrepare.CompareAndSwap(true, false) {
		panic("admission prepare panic")
	}
	return admissionPrepared{}, nil
}
func (t *admissionTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	t.called.Add(1)
	if t.panicCall.CompareAndSwap(true, false) {
		panic("admission call panic")
	}
	return core.ToolResult{Text: "admission-ok"}, nil
}

func admissionHost(t *testing.T, tool core.Tool) (*host.Host, string, hostCaller) {
	t.Helper()
	root := canonicalDir(t)
	cfg := hostConfig(t, root)
	cfg.Tools = map[string]core.Tool{tool.Spec().Name: tool}
	h, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")
	return h, addr, caller
}

type splitCall struct {
	conn   net.Conn
	reader *bufio.Reader
	rest   []byte
}

func startSplitCall(t *testing.T, addr string, fields callFields) *splitCall {
	t.Helper()
	body, err := fields.body()
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	conn := dialHostAddress(t, addr)
	if conn == nil {
		t.Fatal("dialing the host failed")
	}
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatalf("setting the connection deadline: %v", err)
	}
	header := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: workspace\r\nAuthorization: %s\r\nContent-Type: %s\r\nAccept: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		protocol.RouteCall, validAuth(), protocol.ContentTypeJSON, protocol.ContentTypeJSON, len(body))
	if _, err := conn.Write([]byte(header)); err != nil {
		t.Fatalf("writing the call headers: %v", err)
	}
	reader := bufio.NewReader(conn)
	readContinueResponse(t, reader)
	split := len(body) / 2
	if _, err := conn.Write(body[:split]); err != nil {
		t.Fatalf("writing the first half of the call body: %v", err)
	}
	return &splitCall{conn: conn, reader: reader, rest: body[split:]}
}

func readContinueResponse(t *testing.T, reader *bufio.Reader) {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the interim response: %v", err)
		}
		if strings.HasPrefix(line, "HTTP/1.1 100") {
			for {
				line, err = reader.ReadString('\n')
				if err != nil {
					t.Fatalf("reading the interim headers: %v", err)
				}
				if line == "\r\n" {
					return
				}
			}
		}
	}
}

func (s *splitCall) finish(t *testing.T) callReply {
	t.Helper()
	if len(s.rest) > 0 {
		if _, err := s.conn.Write(s.rest); err != nil {
			t.Fatalf("writing the rest of the call body: %v", err)
		}
	}
	resp, err := http.ReadResponse(s.reader, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("reading the late call response: %v", err)
	}
	data, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("reading the late call body: %v", readErr)
	}
	return parseCallReply(t, resp.StatusCode, data, nil)
}

func splitFields(caller hostCaller, callID string) callFields {
	return callFields{
		Workspace:    "ws",
		Tool:         "fake",
		Arguments:    json.RawMessage(`{}`),
		ExpectedRoot: caller.expectedRoot,
		CallID:       callID,
	}
}

func requireCancelNotFound(t *testing.T, caller hostCaller, callID string) {
	t.Helper()
	status, message := postHostCancel(t, caller.client, caller.base, callID)
	if status != http.StatusNotFound || message != "workspace host: call not found" {
		t.Fatalf("cancel %q = %d %q, want 404 call not found", callID, status, message)
	}
}

func requireCancelledLateReply(t *testing.T, reply callReply) {
	t.Helper()
	if reply.status != http.StatusOK {
		t.Fatalf("late call status = %d, want 200; body %s", reply.status, reply.data)
	}
	if !reply.result.IsError {
		t.Fatalf("late call result = %+v, want a cancelled error result", reply.result)
	}
	if !strings.Contains(reply.result.Text, "context canceled") {
		t.Fatalf("late call error text = %q, want context canceled", reply.result.Text)
	}
}

func TestHostCancelAdmissionCompletedPredecessorDoesNotHideNewCall(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	_, addr, caller := admissionHost(t, tool)

	first := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "reused" }).ok(t)
	if first.Text != "admission-ok" {
		t.Fatalf("first call result = %q, want admission-ok", first.Text)
	}
	if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
		t.Fatalf("first call prepared=%d called=%d, want 1/1", tool.prepared.Load(), tool.called.Load())
	}

	split := startSplitCall(t, addr, splitFields(caller, "reused"))
	requireCancelNotFound(t, caller, "reused")
	requireCancelledLateReply(t, split.finish(t))
	if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
		t.Fatalf("cancelled reused call prepared=%d called=%d, want 1/1", tool.prepared.Load(), tool.called.Load())
	}
	requireCancelNotFound(t, caller, "reused")

	healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "healthy-after-reuse" }).ok(t)
	if healthy.Text != "admission-ok" {
		t.Fatalf("healthy call result = %q, want admission-ok", healthy.Text)
	}
	if tool.prepared.Load() != 2 || tool.called.Load() != 2 {
		t.Fatalf("healthy call prepared=%d called=%d, want 2/2", tool.prepared.Load(), tool.called.Load())
	}
}

func TestHostCancelAdmissionUnknownNoOpAndReuse(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	_, _, caller := admissionHost(t, tool)

	requireCancelNotFound(t, caller, "never-seen")
	first := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "never-seen" }).ok(t)
	if first.Text != "admission-ok" {
		t.Fatalf("call after unknown cancel result = %q, want admission-ok", first.Text)
	}
	requireCancelNotFound(t, caller, "never-seen")
	second := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "never-seen" }).ok(t)
	if second.Text != "admission-ok" {
		t.Fatalf("reused call result = %q, want admission-ok", second.Text)
	}
	if tool.prepared.Load() != 2 || tool.called.Load() != 2 {
		t.Fatalf("reused calls prepared=%d called=%d, want 2/2", tool.prepared.Load(), tool.called.Load())
	}
}

func TestHostCancelAdmissionBudget(t *testing.T) {
	t.Run("capacity eviction fails closed for an overlapping admission", func(t *testing.T) {
		tool := &admissionTool{name: "fake"}
		_, addr, caller := admissionHost(t, tool)
		split := startSplitCall(t, addr, splitFields(caller, "target"))
		for i := range 1025 {
			requireCancelNotFound(t, caller, fmt.Sprintf("other-%d", i))
		}
		requireCancelledLateReply(t, split.finish(t))
		if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
			t.Fatalf("evicted admission prepared=%d called=%d, want 0/0", tool.prepared.Load(), tool.called.Load())
		}
		healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "after-eviction" }).ok(t)
		if healthy.Text != "admission-ok" {
			t.Fatalf("healthy call after eviction result = %q", healthy.Text)
		}
	})

	t.Run("refresh at capacity keeps existing evidence", func(t *testing.T) {
		tool := &admissionTool{name: "fake"}
		_, addr, caller := admissionHost(t, tool)
		split := startSplitCall(t, addr, splitFields(caller, "target"))
		requireCancelNotFound(t, caller, "target")
		for i := range 1023 {
			requireCancelNotFound(t, caller, fmt.Sprintf("other-%d", i))
		}
		requireCancelNotFound(t, caller, "other-500")
		requireCancelledLateReply(t, split.finish(t))
		if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
			t.Fatalf("refreshed admission prepared=%d called=%d, want 0/0", tool.prepared.Load(), tool.called.Load())
		}
	})

	t.Run("full capacity without eviction keeps exact evidence", func(t *testing.T) {
		tool := &admissionTool{name: "fake"}
		_, addr, caller := admissionHost(t, tool)
		split := startSplitCall(t, addr, splitFields(caller, "target"))
		for i := range 1024 {
			requireCancelNotFound(t, caller, fmt.Sprintf("other-%d", i))
		}
		reply := split.finish(t)
		if reply.status != http.StatusOK || reply.result.IsError {
			t.Fatalf("unrelated full-budget admission reply = %+v, want success", reply)
		}
		if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
			t.Fatalf("unrelated full-budget admission prepared=%d called=%d, want 1/1", tool.prepared.Load(), tool.called.Load())
		}
	})

	t.Run("eviction of the pending digest fails closed", func(t *testing.T) {
		tool := &admissionTool{name: "fake"}
		_, addr, caller := admissionHost(t, tool)
		split := startSplitCall(t, addr, splitFields(caller, "target"))
		requireCancelNotFound(t, caller, "target")
		for i := range 1024 {
			requireCancelNotFound(t, caller, fmt.Sprintf("other-%d", i))
		}
		requireCancelledLateReply(t, split.finish(t))
		if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
			t.Fatalf("evicted pending admission prepared=%d called=%d, want 0/0", tool.prepared.Load(), tool.called.Load())
		}
	})

	t.Run("newer admission runs after overflow", func(t *testing.T) {
		tool := &admissionTool{name: "fake"}
		_, addr, caller := admissionHost(t, tool)
		split := startSplitCall(t, addr, splitFields(caller, "pending-a"))
		for i := range 1025 {
			requireCancelNotFound(t, caller, fmt.Sprintf("other-%d", i))
		}
		newer := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "newer" }).ok(t)
		if newer.Text != "admission-ok" {
			t.Fatalf("newer admission result = %q, want admission-ok", newer.Text)
		}
		requireCancelledLateReply(t, split.finish(t))
		if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
			t.Fatalf("overflow admissions prepared=%d called=%d, want only the newer call (1/1)", tool.prepared.Load(), tool.called.Load())
		}
	})

	t.Run("newer admission is not cancelled by an earlier recorded cancel", func(t *testing.T) {
		tool := &admissionTool{name: "fake"}
		_, addr, caller := admissionHost(t, tool)
		split := startSplitCall(t, addr, splitFields(caller, "pending-a"))
		requireCancelNotFound(t, caller, "future-id")
		future := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "future-id" }).ok(t)
		if future.Text != "admission-ok" {
			t.Fatalf("future admission result = %q, want admission-ok", future.Text)
		}
		reply := split.finish(t)
		if reply.status != http.StatusOK || reply.result.IsError {
			t.Fatalf("unrelated pending admission reply = %+v, want success", reply)
		}
		if tool.prepared.Load() != 2 || tool.called.Load() != 2 {
			t.Fatalf("sequence-scoped admissions prepared=%d called=%d, want 2/2", tool.prepared.Load(), tool.called.Load())
		}
	})
}

func TestHostCancelAdmissionDecodeErrorReleasesTicket(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	_, _, caller := admissionHost(t, tool)

	req, err := http.NewRequest(http.MethodPost, caller.base+protocol.RouteCall, bytes.NewReader([]byte(`{"version":1,`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(protocol.HeaderAuthorization, validAuth())
	req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	resp, err := caller.client.Do(req)
	if err != nil {
		t.Fatalf("malformed call request: %v", err)
	}
	data, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("reading malformed call reply: %v", readErr)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed call status = %d, want 400; body %s", resp.StatusCode, data)
	}
	requireCancelNotFound(t, caller, "after-decode")
	healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "after-decode" }).ok(t)
	if healthy.Text != "admission-ok" {
		t.Fatalf("call after decode error result = %q, want admission-ok", healthy.Text)
	}
	if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
		t.Fatalf("after decode error prepared=%d called=%d, want 1/1", tool.prepared.Load(), tool.called.Load())
	}
}

func TestHostCancelAdmissionPanicReleasesTicket(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	hostHandle, _, caller := admissionHost(t, tool)
	tool.panicCall.Store(true)

	body, err := splitFields(caller, "panic-call").body()
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, caller.base+protocol.RouteCall, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(protocol.HeaderAuthorization, validAuth())
	req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	req.Header.Set("Accept", protocol.ContentTypeJSON)
	resp, callErr := caller.client.Do(req)
	if callErr == nil {
		_ = resp.Body.Close()
		t.Fatalf("panicking call returned status %d, want a closed connection", resp.StatusCode)
	}
	if tool.called.Load() != 1 {
		t.Fatalf("panicking call count = %d, want 1", tool.called.Load())
	}

	requireCancelNotFound(t, caller, "after-panic")
	healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "after-panic" }).ok(t)
	if healthy.Text != "admission-ok" {
		t.Fatalf("call after panic result = %q, want admission-ok", healthy.Text)
	}
	if tool.prepared.Load() != 2 || tool.called.Load() != 2 {
		t.Fatalf("after panic prepared=%d called=%d, want 2/2", tool.prepared.Load(), tool.called.Load())
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := hostHandle.Close(closeCtx); err != nil {
		t.Fatalf("Close after panic: %v", err)
	}
}

func TestHostCancelAdmissionValidationErrorReleasesTicket(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	_, _, caller := admissionHost(t, tool)

	body, err := json.Marshal(map[string]any{
		"version":       protocol.Version + 1,
		"call_id":       "bad-version",
		"workspace":     "ws",
		"tool":          "fake",
		"expected_root": caller.expectedRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, data := rawDo(t, caller.client, caller.base, http.MethodPost, protocol.RouteCall, body, validAuth())
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsupported version status = %d, want 400; body %s", resp.StatusCode, data)
	}
	requireCancelNotFound(t, caller, "after-validation")
	healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "after-validation" }).ok(t)
	if healthy.Text != "admission-ok" {
		t.Fatalf("call after validation error result = %q, want admission-ok", healthy.Text)
	}
	if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
		t.Fatalf("after validation error prepared=%d called=%d, want 1/1", tool.prepared.Load(), tool.called.Load())
	}
}

func startAdmissionHostWithSeams(t *testing.T, tool core.Tool, install func(*host.Host)) hostCaller {
	t.Helper()
	root := canonicalDir(t)
	cfg := hostConfig(t, root)
	cfg.Tools = map[string]core.Tool{tool.Spec().Name: tool}
	listen, _ := platformListen(t)
	cfg.Listen = listen
	h, err := host.New(cfg)
	if err != nil {
		if errors.Is(err, host.ErrContainmentUnavailable) {
			skipOrFailContainment(t, err)
		}
		t.Fatalf("host.New: %v", err)
	}
	install(h)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Serve did not stop")
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = h.Close(closeCtx)
	})
	client := rawHTTPClient(t, h.Addr())
	base := httpBase(t, h.Addr())
	return newCaller(t, client, base, "")
}

func startAdmissionHostWithPolicyMergeHook(t *testing.T, tool core.Tool, hook func()) hostCaller {
	t.Helper()
	return startAdmissionHostWithSeams(t, tool, func(h *host.Host) {
		host.SetMergePolicyHookForTest(h, hook)
	})
}

func startAdmissionHostWithPrepareEnvHook(t *testing.T, tool core.Tool, hook func()) hostCaller {
	t.Helper()
	return startAdmissionHostWithSeams(t, tool, func(h *host.Host) {
		host.SetPrepareEnvHookForTest(h, hook)
	})
}

func TestHostCancelDuringPolicyMergeSkipsPrepare(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	caller := startAdmissionHostWithPolicyMergeHook(t, tool, func() {
		first := false
		enterOnce.Do(func() { first = true })
		if first {
			close(entered)
			<-release
		}
	})

	callID := "during-merge"
	replies := startHostCall(t, caller, callFields{
		Workspace:    "ws",
		Tool:         "fake",
		Arguments:    json.RawMessage(`{}`),
		ExpectedRoot: caller.expectedRoot,
		CallID:       callID,
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not enter policy merge")
	}
	status, message := postHostCancel(t, caller.client, caller.base, callID)
	if status != http.StatusOK {
		t.Fatalf("cancel during policy merge = %d %q, want 200", status, message)
	}
	releaseHook()
	reply := awaitReply(t, replies, 5*time.Second)
	parsed := parseCallReply(t, reply.status, reply.data, reply.err)
	if parsed.status != http.StatusOK || !parsed.result.IsError {
		t.Fatalf("cancelled merge reply = %+v, want a cancelled error result", parsed)
	}
	if !strings.Contains(parsed.result.Text, "context canceled") {
		t.Fatalf("cancelled merge error text = %q, want context canceled", parsed.result.Text)
	}
	if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
		t.Fatalf("cancelled policy merge call prepared=%d called=%d, want 0/0", tool.prepared.Load(), tool.called.Load())
	}

	healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "healthy-after-merge" }).ok(t)
	if healthy.Text != "admission-ok" {
		t.Fatalf("healthy call after merge cancel result = %q, want admission-ok", healthy.Text)
	}
	reused := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = callID }).ok(t)
	if reused.Text != "admission-ok" {
		t.Fatalf("reused call after merge cancel result = %q, want admission-ok", reused.Text)
	}
	if tool.prepared.Load() != 2 || tool.called.Load() != 2 {
		t.Fatalf("post-cancel calls prepared=%d called=%d, want 2/2", tool.prepared.Load(), tool.called.Load())
	}
}

func TestHostCancelDuringPrepareEnvSkipsPrepare(t *testing.T) {
	tool := &admissionTool{name: "fake"}
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHook)
	caller := startAdmissionHostWithPrepareEnvHook(t, tool, func() {
		first := false
		enterOnce.Do(func() { first = true })
		if first {
			close(entered)
			<-release
		}
	})

	callID := "during-prepare-env"
	replies := startHostCall(t, caller, callFields{
		Workspace:    "ws",
		Tool:         "fake",
		Arguments:    json.RawMessage(`{}`),
		ExpectedRoot: caller.expectedRoot,
		CallID:       callID,
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not enter preparation environment construction")
	}
	status, message := postHostCancel(t, caller.client, caller.base, callID)
	if status != http.StatusOK {
		t.Fatalf("cancel during prepareEnv = %d %q, want 200", status, message)
	}
	releaseHook()
	reply := awaitReply(t, replies, 5*time.Second)
	parsed := parseCallReply(t, reply.status, reply.data, reply.err)
	if parsed.status != http.StatusOK || !parsed.result.IsError {
		t.Fatalf("cancelled prepareEnv reply = %+v, want a cancelled error result", parsed)
	}
	if !strings.Contains(parsed.result.Text, "context canceled") {
		t.Fatalf("cancelled prepareEnv error text = %q, want context canceled", parsed.result.Text)
	}
	if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
		t.Fatalf("cancelled prepareEnv call prepared=%d called=%d, want 0/0", tool.prepared.Load(), tool.called.Load())
	}

	healthy := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "healthy-after-prepare-env" }).ok(t)
	if healthy.Text != "admission-ok" {
		t.Fatalf("healthy call after prepareEnv cancel result = %q, want admission-ok", healthy.Text)
	}
	reused := caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = callID }).ok(t)
	if reused.Text != "admission-ok" {
		t.Fatalf("reused call after prepareEnv cancel result = %q, want admission-ok", reused.Text)
	}
	if tool.prepared.Load() != 2 || tool.called.Load() != 2 {
		t.Fatalf("post-cancel calls prepared=%d called=%d, want 2/2", tool.prepared.Load(), tool.called.Load())
	}
}
