package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	pooexec "github.com/sdougbrown/poo/exec"
	"github.com/sdougbrown/poo/hook"
	"github.com/sdougbrown/poo/pootest"
)

// TestTheStockServeServesViews covers the link: the stock binary announces
// the view surface to a client that negotiates it, and view/open answers
// with the host's rendered chrome and availability for the session.
func TestTheStockServeServesViews(t *testing.T) {
	binary := buildTheBinary(t, nil)
	// The served host reads the machine's real UI plugins; a machine that
	// has some would replace the chrome the built-in assertions read.
	pootest.IsolateUserConfigDirT(t, t.TempDir())
	opened := openServedView(t, binary)
	var snapshot struct {
		View  int64 `json:"view"`
		Slots map[string]struct {
			Lines []struct {
				Segments []struct {
					Text string `json:"text"`
				} `json:"segments"`
			} `json:"lines"`
		} `json:"slots"`
		Availability map[string]struct {
			Enabled bool `json:"enabled"`
		} `json:"availability"`
	}
	if err := json.Unmarshal(opened, &snapshot); err != nil {
		t.Fatalf("decoding the snapshot: %v", err)
	}
	if snapshot.View != 1 {
		t.Errorf("the view opened as generation %d, want 1", snapshot.View)
	}
	var left strings.Builder
	for _, line := range snapshot.Slots["footer.left"].Lines {
		for _, segment := range line.Segments {
			left.WriteString(segment.Text)
		}
	}
	if !strings.Contains(left.String(), "project") {
		t.Errorf("footer.left does not name the session's directory: %q", left.String())
	}
	var right strings.Builder
	for _, line := range snapshot.Slots["footer.right"].Lines {
		for _, segment := range line.Segments {
			right.WriteString(segment.Text)
		}
	}
	// A fresh session has sent no request, so the usage segment reads
	// zeros, and the context segment carries the configured limit alone.
	if !strings.Contains(right.String(), "↑0 ↓0") {
		t.Errorf("footer.right does not carry the usage segment: %q", right.String())
	}
	if !strings.Contains(right.String(), "ctx 8.2k") {
		t.Errorf("footer.right does not carry the context limit: %q", right.String())
	}
	if !snapshot.Availability["prompt.submit"].Enabled {
		t.Errorf("prompt.submit is not available on an idle session: %s", opened)
	}
}

// TestAUIPluginRendersTheServedFooter covers plugin discovery in the stock
// binary: a plugin in the ui directory of the user config directory renders
// the footer.left of the view poo serve opens, in place of the built-in one.
func TestAUIPluginRendersTheServedFooter(t *testing.T) {
	// The binary builds before the config directory moves: the build's
	// cache lives under the home directory the isolation replaces.
	binary := buildTheBinary(t, nil)
	pootest.IsolateUserConfigDirT(t, t.TempDir())
	configDir, err := config.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(configDir, "ui")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := "plugin(name = \"footer\")\nslot(\"footer.left\", lambda self, ui: line([seg(\" plugged \" + ui.cwd.base + \" \")]))\n"
	if err := os.WriteFile(filepath.Join(pluginDir, "footer.star"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	opened := openServedView(t, binary)
	var snapshot struct {
		Slots map[string]struct {
			Lines []struct {
				Segments []struct {
					Text string `json:"text"`
				} `json:"segments"`
			} `json:"lines"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(opened, &snapshot); err != nil {
		t.Fatalf("decoding the snapshot: %v", err)
	}
	var left strings.Builder
	for _, line := range snapshot.Slots["footer.left"].Lines {
		for _, segment := range line.Segments {
			left.WriteString(segment.Text)
		}
	}
	if got := left.String(); got != " plugged project " {
		t.Errorf("footer.left is %q, want the plugin's", got)
	}
}

// openServedView starts the binary's serve on a fake endpoint, negotiates the
// view surface, creates a session working in a "project" directory, and
// answers what view/open of it returns.
func openServedView(t *testing.T, binary string) json.RawMessage {
	t.Helper()
	endpoint := newFakeEndpoint(t, "data: [DONE]\n\n")
	dir := t.TempDir()
	workDir := filepath.Join(dir, "project")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "serve",
		"--endpoint", endpoint.URL,
		"--model-id", "test-model",
		"--context-limit", "8192",
		"--session-dir", filepath.Join(dir, "sessions"),
		"--working-dir", dir,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("opening the binary's stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("opening the binary's stdout: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the binary: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() && stderr.Len() > 0 {
			t.Logf("the binary's stderr:\n%s", stderr.String())
		}
	})

	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 0, 64<<10), 4<<20)
	initialized := wireCall(t, stdin, lines, "1", "poo/initialize", map[string]any{
		"protocol_versions": []int{1},
		"client": map[string]any{"name": "view-test", "version": "1", "capabilities": map[string]any{
			"live_state": true,
			"view":       map[string]any{"version": 1, "slots": []string{"footer.left", "footer.right"}},
		}},
	})
	var handshake struct {
		Capabilities struct {
			View *struct {
				Version int `json:"version"`
			} `json:"view"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(initialized, &handshake); err != nil {
		t.Fatalf("decoding the handshake: %v", err)
	}
	if handshake.Capabilities.View == nil || handshake.Capabilities.View.Version != 1 {
		t.Fatalf("the binary announced no view surface: %s", initialized)
	}

	created := wireCall(t, stdin, lines, "2", "session/create", map[string]any{"working_dir": workDir, "mode": "ephemeral"})
	var session struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(created, &session); err != nil {
		t.Fatalf("decoding the session: %v", err)
	}
	opened := wireCall(t, stdin, lines, "3", "view/open", map[string]any{"session_id": session.SessionID, "width": 100, "height": 30})
	return opened
}

// TestARepositoryReadTooLargeFailsThePoll covers the capture's cap: a
// worktree whose status listing goes past it fails the read instead of
// pulling the listing's bytes into the serve process, and the host shows no
// repository for that poll.
func TestARepositoryReadTooLargeFailsThePoll(t *testing.T) {
	run := gitRunner(hook.ProbeEnv{Executor: bigExecutor{}})
	out, err := run(context.Background(), "/repo", []string{"git", "status", "--porcelain=v2", "--branch"})
	if err == nil {
		t.Fatalf("the oversized read succeeded with %d bytes", len(out))
	}
}

// bigExecutor is an executor whose command writes well past the
// repository read's cap.
type bigExecutor struct{}

func (bigExecutor) Name() string { return "big" }

func (bigExecutor) Start(ctx context.Context, command pooexec.Command, out io.Writer) (pooexec.Process, error) {
	chunk := bytes.Repeat([]byte("1 "), 64<<10)
	for i := 0; i < 4; i++ {
		if _, err := out.Write(chunk); err != nil {
			return nil, err
		}
	}
	return doneProcess{}, nil
}

// doneProcess is a process that exited cleanly.
type doneProcess struct{}

func (doneProcess) Wait() (int, error) { return 0, nil }
func (doneProcess) Kill()              {}
func (doneProcess) Stopped() bool      { return false }
