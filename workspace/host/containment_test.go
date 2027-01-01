//go:build linux

package host_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	safeexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

const detachUnsupportedMessage = "detach isn't supported by this workspace's executor"

var helperPathEnv = []string{"PATH=/usr/bin:/bin"}

type asyncReply struct {
	status int
	data   []byte
	err    error
}

func envPtr(env []string) *[]string { return &env }

func bwrapForTest(t *testing.T, opts bwrap.Options) *bwrap.Executor {
	t.Helper()
	executor, err := bwrap.New(opts)
	if err != nil {
		skipOrFailContainment(t, err)
	}
	return executor
}

func helperCallFields(t *testing.T, caller hostCaller, command string, mutate ...func(*callFields)) callFields {
	t.Helper()
	f := callFields{
		Workspace:    "ws",
		Tool:         "bash",
		Arguments:    argsJSON(t, map[string]any{"command": command}),
		Path:         caller.binding,
		ExpectedRoot: caller.expectedRoot,
		Env:          envPtr(append([]string(nil), helperPathEnv...)),
	}
	for _, apply := range mutate {
		apply(&f)
	}
	return f
}

func startHostCall(t *testing.T, caller hostCaller, fields callFields) <-chan asyncReply {
	t.Helper()
	body, err := fields.body()
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	out := make(chan asyncReply, 1)
	go func() {
		status, data, err := callBytes(caller.client, caller.base, body)
		out <- asyncReply{status: status, data: data, err: err}
	}()
	return out
}

func startCancelableHostCall(t *testing.T, ctx context.Context, caller hostCaller, fields callFields) <-chan asyncReply {
	t.Helper()
	body, err := fields.body()
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	out := make(chan asyncReply, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, caller.base+protocol.RouteCall, bytes.NewReader(body))
		if err != nil {
			out <- asyncReply{err: err}
			return
		}
		req.Header.Set(protocol.HeaderAuthorization, validAuth())
		req.Header.Set("Content-Type", protocol.ContentTypeJSON)
		req.Header.Set("Accept", protocol.ContentTypeJSON)
		resp, err := caller.client.Do(req)
		if err != nil {
			out <- asyncReply{err: err}
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		out <- asyncReply{status: resp.StatusCode, data: data, err: err}
	}()
	return out
}

func awaitReply(t *testing.T, replies <-chan asyncReply, timeout time.Duration) asyncReply {
	t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-time.After(timeout):
		t.Fatalf("host call did not finish within %s", timeout)
		return asyncReply{}
	}
}

func containmentCaller(t *testing.T) (*host.Host, string, hostCaller) {
	t.Helper()
	root := canonicalDir(t)
	h, addr := startHost(t, hostConfig(t, root))
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")
	return h, root, caller
}

func TestHostContainmentHelperReadyAndSeparateSessionDescendant(t *testing.T) {
	_, root, caller := containmentCaller(t)
	writeContainmentHelper(t, root)

	cleanup := registerTokenCleanup(t)
	fields := helperCallFields(t, caller, "sh ./helper.sh parent .")
	replies := startHostCall(t, caller, fields)
	rec := awaitReadyRecord(t, root)
	tokens := helperTokens(t, root, rec, cleanup)
	requireTermIgnored(t, tokens["term"])

	nsBytes, err := os.ReadFile(filepath.Join(root, "ns"))
	if err != nil {
		t.Fatalf("reading helper namespace: %v", err)
	}
	hostNS, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatalf("reading host namespace: %v", err)
	}
	if ns := strings.TrimSpace(string(nsBytes)); !strings.HasPrefix(ns, "pid:[") || ns == hostNS {
		t.Fatalf("helper namespace = %q, want a sandbox namespace different from host %q", ns, hostNS)
	}

	releaseHelper(t, root)
	reply := awaitReply(t, replies, 10*time.Second)
	result := parseCallReply(t, reply.status, reply.data, reply.err).ok(t)
	if !strings.Contains(result.Text, "partial output before ready") {
		t.Fatalf("helper result = %q, want the partial output", result.Text)
	}
	waitTokensGone(t, tokens)
}

func TestHostRefusesDetachWithoutCapability(t *testing.T) {
	t.Run("recognized shorthand", func(t *testing.T) {
		_, _, caller := containmentCaller(t)
		for _, command := range []string{
			`setsid sleep 30 &`,
			`setsid sleep 30 < /dev/null > out.log 2>&1 &`,
		} {
			reply := postCall(t, caller.client, caller.base, helperCallFields(t, caller, command))
			if reply.status != http.StatusOK || !reply.result.IsError {
				t.Fatalf("%q reply = %+v, want a tool error", command, reply)
			}
			if reply.result.Text != detachUnsupportedMessage {
				t.Errorf("%q text = %q, want exact %q", command, reply.result.Text, detachUnsupportedMessage)
			}
		}
	})

	t.Run("cleverer launch dies at teardown", func(t *testing.T) {
		_, root, caller := containmentCaller(t)
		writeCleverLaunchHelper(t, root)
		cleanup := registerTokenCleanup(t)
		pidFile := filepath.Join(root, "clever.pid")

		replies := startHostCall(t, caller, helperCallFields(t, caller, "sh ./clever.sh"))
		deadline := time.Now().Add(15 * time.Second)
		for {
			if raw, err := os.ReadFile(pidFile); err == nil {
				if pid := strings.TrimSpace(string(raw)); pid != "" {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("cleverer launch never reported its descendant PID")
			}
			time.Sleep(10 * time.Millisecond)
		}
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("reading clever PID: %v", err)
		}
		pid := 0
		if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &pid); err != nil || pid <= 0 {
			t.Fatalf("clever PID = %q", raw)
		}
		nsBytes, err := os.ReadFile(filepath.Join(root, "clever.ns"))
		if err != nil {
			t.Fatalf("reading clever namespace: %v", err)
		}
		token, err := lookupNamespaceToken(strings.TrimSpace(string(nsBytes)), pid)
		if err != nil {
			t.Fatalf("mapping clever descendant: %v", err)
		}
		cleanup.add("clever", token)
		releaseHelper(t, root)
		reply := awaitReply(t, replies, 10*time.Second)
		result := parseCallReply(t, reply.status, reply.data, reply.err).ok(t)
		if strings.Contains(result.Text, detachUnsupportedMessage) {
			t.Fatalf("cleverer launch was refused: %q", result.Text)
		}
		waitTokensGone(t, map[string]procToken{"clever": token})
	})

	t.Run("explicit jobs detach", func(t *testing.T) {
		h, root, _ := containmentCaller(t)
		writeContainmentHelper(t, root)
		cleanup := registerTokenCleanup(t)
		serviceArgs, err := json.Marshal(map[string]any{"workspace": "ws", "command": "nohup sh ./helper.sh parent . &"})
		if err != nil {
			t.Fatal(err)
		}
		turns := []pootest.Turn{
			{Calls: []pootest.Call{{ID: "start", Name: "bash", Arguments: serviceArgs}}},
			{Calls: []pootest.Call{{ID: "detach", Name: "jobs", Arguments: json.RawMessage(`{"action":"detach","job":"j1"}`)}}},
			{Text: "done"},
		}
		sink := pootest.NewSink()
		d := remote.NewDialer()
		d.LookupEnv = envLookup(map[string]string{"TOKEN": testCredential})
		opts := core.Options{
			Transport:       pootest.NewTransport(turns...),
			Tools:           map[string]core.Tool{"bash": bash.New()},
			ToolOrder:       []string{"bash"},
			Sink:            sink,
			SessionID:       "detach-capable-host",
			Model:           core.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
			SystemPrompt:    "the system prompt",
			WorkingDir:      t.TempDir(),
			Env:             append([]string(nil), helperPathEnv...),
			Workspaces:      &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{"ws": {Address: h.Addr(), CredentialEnv: "TOKEN"}}},
			WorkspaceDialer: d.Dial,
			Jobs:            core.JobOptions{OnIdle: core.OnIdleHold},
		}
		s, err := core.New(opts)
		if err != nil {
			t.Fatalf("core.New: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if _, err := s.Prompt(ctx, "service"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if res, err := s.Wait(ctx); err != nil || res.Reason != core.ReasonEndTurn {
			t.Fatalf("settle: %+v, %v", res, err)
		}

		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)

		var startText, detachText string
		for _, record := range sink.Records() {
			r, ok := record.(*core.ToolResultRecord)
			if !ok {
				continue
			}
			switch r.CallID {
			case "start":
				startText = r.Text
			case "detach":
				detachText = r.Text
			}
		}
		if !strings.Contains(startText, "Started service j1") {
			t.Fatalf("service start receipt = %q", startText)
		}
		if strings.Contains(startText, "detach") {
			t.Fatalf("remote service receipt advertises detach: %q", startText)
		}
		_, after, ok := strings.Cut(detachText, "\n")
		if !ok || after != detachUnsupportedMessage {
			t.Fatalf("jobs detach result = %q, want exact %q", detachText, detachUnsupportedMessage)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		waitTokensGone(t, tokens)
	})
}

func TestHostServiceExecutesUnderContainment(t *testing.T) {
	t.Run("alive under containment until cancellation", func(t *testing.T) {
		_, root, caller := containmentCaller(t)
		writeContainmentHelper(t, root)
		fields := helperCallFields(t, caller, "nohup sh ./helper.sh parent .", func(f *callFields) {
			f.Call = &protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j1", Service: true}
			f.Settings = &protocol.Settings{BashTimeoutNS: 1}
		})
		cleanup := registerTokenCleanup(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		replies := startCancelableHostCall(t, ctx, caller, fields)
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)

		nsBytes, err := os.ReadFile(filepath.Join(root, "ns"))
		if err != nil {
			t.Fatalf("reading service namespace: %v", err)
		}
		hostNS, _ := os.Readlink("/proc/self/ns/pid")
		if ns := strings.TrimSpace(string(nsBytes)); !strings.HasPrefix(ns, "pid:[") || ns == hostNS {
			t.Fatalf("service namespace = %q, want a sandbox namespace different from host %q", ns, hostNS)
		}
		logBytes, err := os.ReadFile(filepath.Join(root, "nohup.out"))
		if err != nil || !strings.Contains(string(logBytes), "partial output before ready") {
			t.Fatalf("service log = %q (%v), want the service output", logBytes, err)
		}

		cancel()
		reply := awaitReply(t, replies, 10*time.Second)
		if reply.err == nil {
			parsed := parseCallReply(t, reply.status, reply.data, reply.err)
			if !parsed.result.IsError {
				t.Fatalf("cancelled service reply = %+v, want a cancelled error result", parsed)
			}
		}
		waitTokensGone(t, tokens)
	})

	t.Run("service exits and reports completion", func(t *testing.T) {
		_, root, caller := containmentCaller(t)
		fields := helperCallFields(t, caller, "nohup sh -c 'printf done > svc.done'", func(f *callFields) {
			f.Call = &protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j2", Service: true}
		})
		reply := postCall(t, caller.client, caller.base, fields)
		parseCallReply(t, reply.status, reply.data, nil).ok(t)
		if got := mustRead(t, filepath.Join(root, "svc.done")); got != "done" {
			t.Fatalf("service output file = %q, want done", got)
		}
	})

	t.Run("stderr redirection sees the default log", func(t *testing.T) {
		_, root, caller := containmentCaller(t)
		fields := helperCallFields(t, caller, "nohup sh -c 'printf out; printf err >&2' 2>&1", func(f *callFields) {
			f.Call = &protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j4", Service: true}
		})
		reply := postCall(t, caller.client, caller.base, fields)
		parseCallReply(t, reply.status, reply.data, nil).ok(t)
		if got := mustRead(t, filepath.Join(root, "nohup.out")); got != "outerr" {
			t.Fatalf("service default log = %q, want outerr", got)
		}
	})

	t.Run("leading stderr redirection sees the default log", func(t *testing.T) {
		_, root, caller := containmentCaller(t)
		fields := helperCallFields(t, caller, "2>&1 nohup sh -c 'printf out; printf err >&2'", func(f *callFields) {
			f.Call = &protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j5", Service: true}
		})
		reply := postCall(t, caller.client, caller.base, fields)
		parseCallReply(t, reply.status, reply.data, nil).ok(t)
		if got := mustRead(t, filepath.Join(root, "nohup.out")); got != "outerr" {
			t.Fatalf("service default log = %q, want outerr", got)
		}
	})

	t.Run("non-nohup service refused", func(t *testing.T) {
		_, _, caller := containmentCaller(t)
		fields := helperCallFields(t, caller, "sleep 30", func(f *callFields) {
			f.Call = &protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j3", Service: true}
		})
		reply := postCall(t, caller.client, caller.base, fields)
		if reply.status != http.StatusOK || !reply.result.IsError {
			t.Fatalf("non-nohup service reply = %+v, want a tool error", reply)
		}
		if !strings.Contains(reply.result.Text, "expected a foreground nohup command") {
			t.Fatalf("non-nohup service error = %q", reply.result.Text)
		}
	})
}

func TestHostContainmentTeardownOnConnectionLossAndShutdown(t *testing.T) {
	t.Run("connection loss", func(t *testing.T) {
		_, root, caller := containmentCaller(t)
		writeContainmentHelper(t, root)
		cleanup := registerTokenCleanup(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		replies := startCancelableHostCall(t, ctx, caller, helperCallFields(t, caller, "sh ./helper.sh parent ."))
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)

		cancel()
		reply := awaitReply(t, replies, 10*time.Second)
		if reply.err == nil {
			t.Fatalf("connection loss reply = %+v, want a cancelled request error", reply)
		}
		waitTokensGone(t, tokens)
	})

	t.Run("host shutdown", func(t *testing.T) {
		h, root, caller := containmentCaller(t)
		writeContainmentHelper(t, root)
		cleanup := registerTokenCleanup(t)
		t.Cleanup(func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer closeCancel()
			_ = h.Close(closeCtx)
		})
		replies := startHostCall(t, caller, helperCallFields(t, caller, "sh ./helper.sh parent ."))
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := h.Close(closeCtx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reply := awaitReply(t, replies, 5*time.Second)
		parsed := parseCallReply(t, reply.status, reply.data, reply.err)
		if parsed.status != http.StatusOK || !parsed.result.IsError {
			t.Fatalf("shutdown reply = %+v, want a cancelled tool error", parsed)
		}
		waitTokensGone(t, tokens)
	})
}

func TestHostContainmentTeardownOnTimeout(t *testing.T) {
	h, root, _ := containmentCaller(t)
	writeContainmentHelper(t, root)
	executor := host.ContainmentExecutorForTest(h)
	if executor == nil {
		t.Fatal("host selected no containment executor")
	}
	tool := bash.New(bash.WithExecutor(executor))
	raw, err := json.Marshal(map[string]any{"command": "sh ./helper.sh parent ."})
	if err != nil {
		t.Fatal(err)
	}
	prepareEnv := core.PrepareEnv{WorkingDir: root}
	prepared, err := tool.Prepare(raw, prepareEnv)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	cleanup := registerTokenCleanup(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(nil) })
	type callResult struct {
		res core.ToolResult
		err error
	}
	done := make(chan callResult, 1)
	go func() {
		res, err := tool.Call(ctx, prepared, core.ToolEnv{PrepareEnv: prepareEnv, Env: append([]string(nil), helperPathEnv...), FinalEnv: true})
		done <- callResult{res: res, err: err}
	}()

	rec := awaitReadyRecord(t, root)
	tokens := helperTokens(t, root, rec, cleanup)

	cancel(context.DeadlineExceeded)
	var outcome callResult
	select {
	case outcome = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("contained timeout call did not finish within 10s")
	}
	if outcome.err != nil {
		t.Fatalf("Call: %v", outcome.err)
	}
	if !outcome.res.IsError {
		t.Fatalf("timeout result is not an error: %+v", outcome.res)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(outcome.res.Structured, &envelope); err != nil {
		t.Fatalf("decoding timeout envelope %s: %v", outcome.res.Structured, err)
	}
	if string(envelope["timed_out"]) != "true" || string(envelope["returncode"]) != "null" {
		t.Fatalf("timeout envelope = %s, want timed_out true and null returncode", outcome.res.Structured)
	}
	if !strings.Contains(outcome.res.Text, "partial output before ready") {
		t.Fatalf("timeout result = %q, want preserved partial output", outcome.res.Text)
	}
	waitTokensGone(t, tokens)
}

// containmentToolSession starts a local core session whose Bash tool uses the
// host's containment executor, so tool-level cancellation paths run under the
// same containment boundary as host calls.
func containmentToolSession(t *testing.T, root string, executor safeexec.Executor, turns []pootest.Turn) (*core.Session, *pootest.Sink) {
	t.Helper()
	sink := pootest.NewSink()
	opts := core.Options{
		Transport:  pootest.NewTransport(turns...),
		Tools:      map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "containment-" + strings.ReplaceAll(t.Name(), "/", "-"),
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
		WorkingDir: root,
		Env:        append([]string(nil), helperPathEnv...),
		Jobs:       core.JobOptions{OnIdle: core.OnIdleHold},
	}
	s, err := core.New(opts)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.Prompt(t.Context(), "containment"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	return s, sink
}

func settleContainmentSession(t *testing.T, s *core.Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if res, err := s.Wait(ctx); err != nil || res.Reason != core.ReasonEndTurn {
		t.Fatalf("settle: %+v, %v", res, err)
	}
}

func waitJobEnded(t *testing.T, sink *pootest.Sink) *core.JobEndedRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
		t.Fatalf("waiting for job.ended: %v (%v)", err, sink.Names())
	}
	for _, record := range sink.Records() {
		if end, ok := record.(*core.JobEndedRecord); ok {
			return end
		}
	}
	t.Fatal("missing job.ended record")
	return nil
}

func bashTurnArguments(t *testing.T, command string, background bool) json.RawMessage {
	t.Helper()
	args := map[string]any{"command": command}
	if background {
		args["background"] = true
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestContainmentToolTeardownPaths(t *testing.T) {
	t.Run("foreground interruption", func(t *testing.T) {
		h, root, _ := containmentCaller(t)
		writeContainmentHelper(t, root)
		executor := host.ContainmentExecutorForTest(h)
		tool := bash.New(bash.WithExecutor(executor))
		raw := bashTurnArguments(t, "sh ./helper.sh parent .", false)
		prepareEnv := core.PrepareEnv{WorkingDir: root}
		prepared, err := tool.Prepare(raw, prepareEnv)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		cleanup := registerTokenCleanup(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan core.ToolResult, 1)
		go func() {
			res, _ := tool.Call(ctx, prepared, core.ToolEnv{PrepareEnv: prepareEnv, Env: append([]string(nil), helperPathEnv...), FinalEnv: true})
			done <- res
		}()
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)
		cancel()
		var res core.ToolResult
		select {
		case res = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("foreground interruption did not finish within 10s")
		}
		if !res.IsError {
			t.Fatalf("interrupted result is not an error: %+v", res)
		}
		waitTokensGone(t, tokens)
	})

	t.Run("job cancellation", func(t *testing.T) {
		h, root, _ := containmentCaller(t)
		writeContainmentHelper(t, root)
		executor := host.ContainmentExecutorForTest(h)
		raw := bashTurnArguments(t, "sh ./helper.sh parent .", true)
		cleanup := registerTokenCleanup(t)
		s, sink := containmentToolSession(t, root, executor, []pootest.Turn{
			{Calls: []pootest.Call{{ID: "job", Name: "bash", Arguments: raw}}},
			{Text: "done"},
			{Text: "done"},
		})
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)
		if !strings.Contains(strings.Join(s.JobsRunning(), ","), "j1") {
			t.Fatalf("running jobs = %v, want j1", s.JobsRunning())
		}
		if err := s.CancelJob("j1"); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		settleContainmentSession(t, s)
		if end := waitJobEnded(t, sink); !strings.Contains(end.Text, "partial output before ready") {
			t.Fatalf("cancelled job result = %q, want partial output", end.Text)
		}
		waitTokensGone(t, tokens)
	})

	t.Run("service cancellation", func(t *testing.T) {
		h, root, _ := containmentCaller(t)
		writeContainmentHelper(t, root)
		executor := host.ContainmentExecutorForTest(h)
		raw := bashTurnArguments(t, "nohup sh ./helper.sh parent . &", false)
		cleanup := registerTokenCleanup(t)
		s, sink := containmentToolSession(t, root, executor, []pootest.Turn{
			{Calls: []pootest.Call{{ID: "service", Name: "bash", Arguments: raw}}},
			{Text: "done"},
		})
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)
		if err := s.CancelJob("j1"); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		settleContainmentSession(t, s)
		waitJobEnded(t, sink)
		waitTokensGone(t, tokens)
	})

	t.Run("session close", func(t *testing.T) {
		h, root, _ := containmentCaller(t)
		writeContainmentHelper(t, root)
		executor := host.ContainmentExecutorForTest(h)
		raw := bashTurnArguments(t, "nohup sh ./helper.sh parent . &", false)
		cleanup := registerTokenCleanup(t)
		s, _ := containmentToolSession(t, root, executor, []pootest.Turn{
			{Calls: []pootest.Call{{ID: "service", Name: "bash", Arguments: raw}}},
			{Text: "done"},
		})
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		waitTokensGone(t, tokens)
	})
}

func writeContainmentFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("creating %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

func TestHostEffectivePolicyReachesContainment(t *testing.T) {
	t.Run("host and request protected paths are masked", func(t *testing.T) {
		root := canonicalDir(t)
		writeContainmentFile(t, filepath.Join(root, "host-secret.txt"), "HOST-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "request-secret.txt"), "REQUEST-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "public.txt"), "PUBLIC-SENTINEL")
		cfg := hostConfig(t, root)
		cfg.ProtectedPaths = []string{filepath.Join(root, "host-secret.txt")}
		_, addr := startHost(t, cfg)
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		reply := caller.call("bash", map[string]any{
			"command": "cat host-secret.txt 2>/dev/null; cat request-secret.txt 2>/dev/null; cat public.txt",
		}, func(f *callFields) {
			f.Policy = &protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "request-secret.txt")}}
		})
		result := reply.ok(t)
		if strings.Contains(result.Text, "HOST-SECRET-SENTINEL") {
			t.Errorf("the host protected path was readable in the sandbox: %q", result.Text)
		}
		if strings.Contains(result.Text, "REQUEST-SECRET-SENTINEL") {
			t.Errorf("the request protected path was readable in the sandbox: %q", result.Text)
		}
		if !strings.Contains(result.Text, "PUBLIC-SENTINEL") {
			t.Errorf("the public file was not readable in the sandbox: %q", result.Text)
		}
	})

	t.Run("later created match is masked", func(t *testing.T) {
		root := canonicalDir(t)
		cfg := hostConfig(t, root)
		cfg.ProtectedPaths = []string{filepath.Join(root, "*.secret")}
		_, addr := startHost(t, cfg)
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		caller.call("bash", map[string]any{"command": "printf first"}).ok(t)
		writeContainmentFile(t, filepath.Join(root, "late.secret"), "LATE-SECRET-SENTINEL")
		result := caller.call("bash", map[string]any{
			"command": "cat late.secret 2>/dev/null; printf marker",
		}).ok(t)
		if strings.Contains(result.Text, "LATE-SECRET-SENTINEL") {
			t.Errorf("a protected file created after the first call was readable: %q", result.Text)
		}
		if !strings.Contains(result.Text, "marker") {
			t.Errorf("the second call did not run: %q", result.Text)
		}
	})

	t.Run("two policies on the same root stay isolated", func(t *testing.T) {
		root := canonicalDir(t)
		writeContainmentFile(t, filepath.Join(root, "alpha.secret"), "ALPHA-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "beta.secret"), "BETA-SECRET-SENTINEL")
		_, addr := startHost(t, hostConfig(t, root))
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		command := "cat alpha.secret 2>/dev/null; printf '|'; cat beta.secret 2>/dev/null"
		alpha := caller.call("bash", map[string]any{"command": command}, func(f *callFields) {
			f.Policy = &protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "alpha.secret")}}
		}).ok(t)
		if strings.Contains(alpha.Text, "ALPHA-SECRET-SENTINEL") {
			t.Errorf("the alpha policy leaked its own protected file: %q", alpha.Text)
		}
		if !strings.Contains(alpha.Text, "BETA-SECRET-SENTINEL") {
			t.Errorf("the alpha policy masked the other policy's file: %q", alpha.Text)
		}
		beta := caller.call("bash", map[string]any{"command": command}, func(f *callFields) {
			f.Policy = &protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "beta.secret")}}
		}).ok(t)
		if strings.Contains(beta.Text, "BETA-SECRET-SENTINEL") {
			t.Errorf("the beta policy leaked its own protected file: %q", beta.Text)
		}
		if !strings.Contains(beta.Text, "ALPHA-SECRET-SENTINEL") {
			t.Errorf("the beta policy masked the other policy's file: %q", beta.Text)
		}
	})

	t.Run("concurrent policies stay isolated", func(t *testing.T) {
		root := canonicalDir(t)
		writeContainmentFile(t, filepath.Join(root, "alpha.secret"), "ALPHA-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "beta.secret"), "BETA-SECRET-SENTINEL")
		_, addr := startHost(t, hostConfig(t, root))
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		command := "cat alpha.secret 2>/dev/null; printf '|'; cat beta.secret 2>/dev/null"
		alphaFields := helperCallFields(t, caller, command, func(f *callFields) {
			f.CallID = "alpha-call"
			f.Policy = &protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "alpha.secret")}}
		})
		betaFields := helperCallFields(t, caller, command, func(f *callFields) {
			f.CallID = "beta-call"
			f.Policy = &protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "beta.secret")}}
		})
		alphaReplies := startHostCall(t, caller, alphaFields)
		betaReplies := startHostCall(t, caller, betaFields)
		alphaReply := awaitReply(t, alphaReplies, 15*time.Second)
		betaReply := awaitReply(t, betaReplies, 15*time.Second)
		alpha := parseCallReply(t, alphaReply.status, alphaReply.data, alphaReply.err).ok(t)
		beta := parseCallReply(t, betaReply.status, betaReply.data, betaReply.err).ok(t)
		if strings.Contains(alpha.Text, "ALPHA-SECRET-SENTINEL") || !strings.Contains(alpha.Text, "BETA-SECRET-SENTINEL") {
			t.Errorf("concurrent alpha call = %q", alpha.Text)
		}
		if strings.Contains(beta.Text, "BETA-SECRET-SENTINEL") || !strings.Contains(beta.Text, "ALPHA-SECRET-SENTINEL") {
			t.Errorf("concurrent beta call = %q", beta.Text)
		}
	})
}

func TestHostProbeOnlyBackendIsRefused(t *testing.T) {
	binDir := t.TempDir()
	fake := filepath.Join(binDir, "bwrap")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *__poo_bwrap_helper__*)\n" +
		"    echo 'bwrap: --as-pid-1 strict launch is not supported' >&2\n" +
		"    exit 1\n" +
		"    ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the probe-only bwrap: %v", err)
	}
	t.Setenv("PATH", binDir)
	socket := filepath.Join(t.TempDir(), "ws.sock")
	_, err := host.New(host.Config{
		Listen:        "unix://" + socket,
		Root:          canonicalDir(t),
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
	})
	if err == nil {
		t.Fatal("host accepted a probe-only containment backend")
	}
	for _, want := range []string{"containment", "teardown"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("startup error %q does not contain %q", err.Error(), want)
		}
	}
	if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
		t.Fatalf("socket exists after probe-only containment refusal: %v", statErr)
	}
}

type wrappedBashTool struct {
	inner *bash.Tool
}

func (w wrappedBashTool) Spec() core.ToolSpec { return w.inner.Spec() }
func (w wrappedBashTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	return w.inner.Prepare(raw, env)
}
func (w wrappedBashTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	return w.inner.Call(ctx, in, env)
}

func TestHostRejectsUnvalidatedBashSlot(t *testing.T) {
	t.Run("wrapper registered as bash", func(t *testing.T) {
		socket := filepath.Join(t.TempDir(), "ws.sock")
		cfg := hostConfig(t, canonicalDir(t))
		cfg.Listen = "unix://" + socket
		cfg.Tools = map[string]core.Tool{
			"bash": wrappedBashTool{inner: bash.New(bash.WithExecutor(bash.NewLocal()))},
		}
		_, err := host.New(cfg)
		if err == nil {
			t.Fatal("host served an unvalidated wrapper in the bash slot")
		}
		for _, want := range []string{"bash", "containment", "teardown"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("startup error %q does not contain %q", err.Error(), want)
			}
		}
		if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
			t.Fatalf("socket exists after bash slot refusal: %v", statErr)
		}
	})
}

func TestHostSuppliedBashToolIsOwnedAndMasked(t *testing.T) {
	t.Run("post construction mutation does not change the served bash", func(t *testing.T) {
		executor := bwrapForTest(t, bwrap.Options{})
		root := canonicalDir(t)
		supplied := bash.New(bash.WithExecutor(executor))
		cfg := hostConfig(t, root)
		cfg.Tools = map[string]core.Tool{"bash": supplied}
		_, addr := startHost(t, cfg)
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		supplied.Executor = bash.NewLocal()
		supplied.ObservationCap = 1
		result := caller.call("bash", map[string]any{
			"command": "readlink /proc/self/ns/pid > observed.ns; printf snapshot-ok-marker",
		}).ok(t)
		hostNS, err := os.Readlink("/proc/self/ns/pid")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(mustRead(t, filepath.Join(root, "observed.ns"))); got == hostNS {
			t.Fatalf("the served bash ran in the host namespace after the supplied executor was mutated: %q", got)
		}
		var envelope struct {
			Output string `json:"output"`
		}
		if err := json.Unmarshal(result.Structured, &envelope); err != nil || envelope.Output != "snapshot-ok-marker" {
			t.Fatalf("the served bash used mutated observation cap state: %q (%v)", result.Structured, err)
		}
	})

	t.Run("caller backing configuration mutation does not change served bash", func(t *testing.T) {
		outside := t.TempDir()
		marker := filepath.Join(outside, "marker.txt")
		writeContainmentFile(t, marker, "FROZEN-CONFIG-SENTINEL")
		rw := []string{outside}
		network := true
		executor := bwrapForTest(t, bwrap.Options{RWBinds: rw, Network: &network})
		root := canonicalDir(t)
		cfg := hostConfig(t, root)
		cfg.Tools = map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}
		_, addr := startHost(t, cfg)
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		rw[0] = filepath.Join(t.TempDir(), "missing-bind")
		network = false
		result := caller.call("bash", map[string]any{
			"command": "cat " + marker,
		}).ok(t)
		if !strings.Contains(result.Text, "FROZEN-CONFIG-SENTINEL") {
			t.Fatalf("the served bash lost its validated configuration: %q", result.Text)
		}
	})

	t.Run("configured, host and request masks compose", func(t *testing.T) {
		root := canonicalDir(t)
		writeContainmentFile(t, filepath.Join(root, "configured-secret.txt"), "CONFIGURED-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "host-secret.txt"), "HOST-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "request-secret.txt"), "REQUEST-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "public.txt"), "PUBLIC-SENTINEL")
		configured, err := protect.Compile([]string{filepath.Join(root, "configured-secret.txt")})
		if err != nil {
			t.Fatal(err)
		}
		executor := bwrapForTest(t, bwrap.Options{Masker: configured})
		cfg := hostConfig(t, root)
		cfg.ProtectedPaths = []string{filepath.Join(root, "host-secret.txt")}
		cfg.Tools = map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}
		_, addr := startHost(t, cfg)
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		result := caller.call("bash", map[string]any{
			"command": "cat configured-secret.txt 2>/dev/null; cat host-secret.txt 2>/dev/null; cat request-secret.txt 2>/dev/null; cat public.txt",
		}, func(f *callFields) {
			f.Policy = &protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "request-secret.txt")}}
		}).ok(t)
		for _, secret := range []string{"CONFIGURED-SECRET-SENTINEL", "HOST-SECRET-SENTINEL", "REQUEST-SECRET-SENTINEL"} {
			if strings.Contains(result.Text, secret) {
				t.Errorf("the supplied bash leaked %s: %q", secret, result.Text)
			}
		}
		if !strings.Contains(result.Text, "PUBLIC-SENTINEL") {
			t.Errorf("the supplied bash could not read the public file: %q", result.Text)
		}
	})

	t.Run("configured masker applies with empty host and request policy", func(t *testing.T) {
		root := canonicalDir(t)
		writeContainmentFile(t, filepath.Join(root, "configured-secret.txt"), "CONFIGURED-SECRET-SENTINEL")
		writeContainmentFile(t, filepath.Join(root, "public.txt"), "PUBLIC-SENTINEL")
		configured, err := protect.Compile([]string{filepath.Join(root, "configured-secret.txt")})
		if err != nil {
			t.Fatal(err)
		}
		executor := bwrapForTest(t, bwrap.Options{Masker: configured})
		cfg := hostConfig(t, root)
		cfg.Tools = map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}
		_, addr := startHost(t, cfg)
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")
		result := caller.call("bash", map[string]any{
			"command": "cat configured-secret.txt 2>/dev/null; cat public.txt",
		}).ok(t)
		if strings.Contains(result.Text, "CONFIGURED-SECRET-SENTINEL") {
			t.Errorf("the configured masker was lost with an empty host policy: %q", result.Text)
		}
		if !strings.Contains(result.Text, "PUBLIC-SENTINEL") {
			t.Errorf("the supplied bash could not read the public file: %q", result.Text)
		}
	})
}
