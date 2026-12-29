package bash_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/tool/bash"
)

// Gate the second turn on the actual capture, not the child's write: the
// pipe reader can still be draining after a readiness file appears.
type inspectingBash struct {
	*bash.Tool
	registered chan func(int) (string, int64)
}

func (b *inspectingBash) Call(ctx context.Context, p core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	register := env.SetInspect
	env.SetInspect = func(path string, tail func(int) (string, int64)) {
		register(path, tail)
		b.registered <- tail
	}
	return b.Tool.Call(ctx, p, env)
}

type inspectTransport struct {
	*pootest.Transport
	tool  *inspectingBash
	ready func(string, int64) bool
}

func (tr *inspectTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	if len(tr.Requests()) == 1 {
		select {
		case tail := <-tr.tool.registered:
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for !tr.ready(tail(4096)) {
				select {
				case <-tick.C:
				case <-ctx.Done():
					return nil, core.Rendered{}, ctx.Err()
				}
			}
		case <-ctx.Done():
			return nil, core.Rendered{}, ctx.Err()
		}
	}
	return tr.Transport.Stream(ctx, req)
}

func inspectBash(t *testing.T, tool *bash.Tool, command string, bounded bool) (string, string) {
	t.Helper()
	header, tail := inspectBashIn(t, tool, t.TempDir(), command, bounded, func(text string, _ int64) bool {
		return strings.Contains(text, "ready")
	})
	if !strings.Contains(tail, "ready") {
		t.Fatalf("missing readiness: %q", tail)
	}
	return header, tail
}

func inspectBashIn(t *testing.T, tool *bash.Tool, dir, command string, bounded bool, ready func(string, int64) bool) (string, string) {
	t.Helper()
	args := map[string]any{"command": command}
	if bounded {
		args["background"] = true
	}
	raw, _ := json.Marshal(args)
	tr := &inspectTransport{ready: ready, tool: &inspectingBash{tool, make(chan func(int) (string, int64), 1)}, Transport: pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{ID: "start", Name: "bash", Arguments: raw}}},
		pootest.Turn{Calls: []pootest.Call{{ID: "inspect", Name: "jobs", Arguments: []byte(`{"action":"inspect","job":"j1"}`)}}},
		pootest.Turn{Calls: []pootest.Call{{ID: "stop", Name: "jobs", Arguments: []byte(`{"action":"cancel","job":"j1"}`)}}},
		pootest.Turn{Text: "done"}, pootest.Turn{Text: "done"},
	)}
	sink := pootest.NewSink()
	s, err := core.New(core.Options{Transport: tr, Tools: map[string]core.Tool{"bash": tr.tool}, ToolOrder: []string{"bash"}, Sink: sink, SessionID: "inspect", Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768}, WorkingDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "start"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range sink.Records() {
		if result, ok := r.(*core.ToolResultRecord); ok && result.Tool == "jobs" {
			header, tail, ok := strings.Cut(result.Text, "\nOutput:\n")
			if !ok || len(tail) > 4096 || strings.Count(tail, "\n") >= 40 || !utf8.ValidString(tail) {
				t.Fatalf("inspect: %q", result.Text)
			}
			return header, tail
		}
	}
	t.Fatalf("missing inspection: %v", sink.Names())
	return "", ""
}

func TestJobsInspectBashWhileWriting(t *testing.T) {
	header, _ := inspectBash(t, bash.New(), `while :; do echo ready; done`, true)
	if !strings.Contains(header, "kind: bounded") {
		t.Fatal(header)
	}
}

func TestJobsInspectBashRecentStdoutAfterLargeStderr(t *testing.T) {
	dir := t.TempDir()
	// Let the stderr reader drain before stdout writes to its separate pipe.
	cmd := `printf '%8192s' x >&2; while [[ ! -e drained ]]; do :; done; echo ready; exec sleep 30`
	_, tail := inspectBashIn(t, bash.New(), dir, cmd, true, func(_ string, total int64) bool {
		if total == 8192 {
			if err := os.WriteFile(filepath.Join(dir, "drained"), nil, 0600); err != nil {
				t.Error(err)
			}
		}
		return total == 8192+int64(len("ready\n"))
	})
	if !strings.HasSuffix(tail, "xready") {
		t.Fatalf("recent output: %.80q", tail[max(0, len(tail)-80):])
	}
}

func TestJobsInspectServiceLogStartsAtLaunch(t *testing.T) {
	for _, tt := range []struct{ path, command string }{
		{"nohup.out", `nohup sleep 30 &`},
		{"server.log", `nohup sleep 30 >>server.log 2>&1 &`},
	} {
		t.Run(tt.path, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tt.path), []byte("old server ready\n"), 0600); err != nil {
				t.Fatal(err)
			}
			_, tail := inspectBashIn(t, bash.New(), dir, tt.command, false, func(string, int64) bool { return true })
			if tail != "(no output yet)" {
				t.Fatalf("silent service: %q", tail)
			}
		})
	}
}

func TestJobsInspectServiceLogUnavailable(t *testing.T) {
	for _, kind := range []string{"removed", "directory", "FIFO"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "FIFO" && runtime.GOOS == "windows" {
				t.Skip("FIFO is not available on Windows")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "nohup.out")
			_, tail := inspectBashIn(t, bash.New(), dir, `nohup sleep 30 &`, false, func(string, int64) bool {
				err := os.Remove(path)
				if err != nil && !os.IsNotExist(err) {
					t.Error(err)
					return true
				}
				switch kind {
				case "directory":
					err = os.Mkdir(path, 0700)
				case "FIFO":
					err = makeFIFO(path)
				default:
					err = nil
				}
				if err != nil {
					t.Error(err)
				}
				return true
			})
			if tail != "(live output unavailable)" {
				t.Fatalf("%s log: %q", kind, tail)
			}
		})
	}
}

func TestJobsInspectLocalServiceLog(t *testing.T) {
	header, tail := inspectBash(t, bash.New(), `nohup sh -c 'head -c 8192 /dev/zero; seq 1 80; echo ready; exec sleep 30' >./service.log 2>&1 &`, false)
	if !strings.Contains(header, "detachable: true") || !strings.Contains(header, "log: ./service.log") || !strings.HasPrefix(tail, "42\n") || !strings.HasSuffix(tail, "80\nready") {
		t.Fatalf("%s: %q", header, tail)
	}
}

func TestJobsInspectDefaultServiceLog(t *testing.T) {
	header, tail := inspectBash(t, bash.New(), `nohup sh -c 'head -c 8192 /dev/zero | tr "\\0" x; echo ready; exec sleep 30' &`, false)
	if !strings.Contains(header, "log: nohup.out") || len(tail) < 4095 || !strings.HasSuffix(tail, "xready") {
		t.Fatalf("%s: %d bytes", header, len(tail))
	}
}

func TestBwrapInspectNohupService(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux namespaces required")
	}
	executor, err := bwrap.New(bwrap.Options{})
	if err != nil {
		t.Fatal(err)
	}
	header, tail := inspectBash(t, bash.New(bash.WithExecutor(executor)), `nohup sh -c 'echo ready; exec sleep 30' &`, false)
	if !strings.Contains(header, "detachable: false") || !strings.Contains(header, "session-lived") || tail != "ready" {
		t.Fatalf("%s: %q", header, tail)
	}
}
