package remote_test

import (
	"bytes"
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
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/read"
)

var parityTargetNames = map[string]bool{
	"read": true, "write": true, "edit": true, "grep": true,
	"patch": true, "codegraph": true, "bash": true,
}

type parityRun struct {
	localSink  *pootest.Sink
	remoteSink *pootest.Sink
	localTr    *pootest.Transport
	remoteTr   *pootest.Transport
	capture    *captureTransport
	localRoot  string
	hostRoot   string
	local      *core.Session
	remote     *core.Session
}

func parityFiles(t *testing.T, roots []string, files map[string]string) {
	t.Helper()
	for _, root := range roots {
		for rel, content := range files {
			writeTestFile(t, filepath.Join(root, filepath.FromSlash(rel)), content)
		}
	}
}

// runParity runs the same logical sequence against a local workspace and a
// real remote host workspace with identical tools and settings.
func runParity(t *testing.T, files map[string]string, scenario []pootest.Call, tweak func(*core.Options)) parityRun {
	t.Helper()
	p := prepareParity(t, files, scenario, tweak)
	runParitySessions(t, p)
	return p
}

// prepareParity builds the local and remote session pair for a parity row.
// The roots, the host and the sessions exist; neither session has run yet, so
// a caller can install a guard before the first wait begins.
func prepareParity(t *testing.T, files map[string]string, scenario []pootest.Call, tweak func(*core.Options)) parityRun {
	t.Helper()
	localRoot := t.TempDir()
	hostRoot := t.TempDir()
	parityFiles(t, []string{localRoot, hostRoot}, files)
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	presets := map[string]map[string]string{"dev": {"POO_WS_PRESET": "preset-value"}}
	localWS := &core.WorkspaceOptions{Enabled: true, Presets: presets}
	remoteWS := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"ws": {Address: h.Addr(), CredentialEnv: integrationCredEnv, Preset: "dev"},
		},
		Presets: presets,
	}
	localSetup := []pootest.Call{
		integrationCall("setup-local", "workspaces", map[string]any{"action": "save", "name": "ws", "path": localRoot, "preset": "dev"}),
	}
	remoteSetup := []pootest.Call{
		integrationCall("setup-remote", "workspaces", map[string]any{"action": "save", "name": "helper", "path": hostRoot}),
	}
	localTurns := append(append([]pootest.Call(nil), localSetup...), scenario...)
	remoteTurns := append(append([]pootest.Call(nil), remoteSetup...), scenario...)
	localTr := integrationTransport(integrationTurns(localTurns...)...)
	remoteTr := integrationTransport(integrationTurns(remoteTurns...)...)
	localSink := pootest.NewSink()
	remoteSink := pootest.NewSink()
	localOpts := integrationOptions(t, localTr, localSink, localRoot, localWS, nil)
	d, capture := integrationDialerWithTransport(t, h.Addr(), integrationCredEnv, integrationCredential)
	remoteOpts := integrationOptions(t, remoteTr, remoteSink, t.TempDir(), remoteWS, d)
	if tweak != nil {
		tweak(&localOpts)
		tweak(&remoteOpts)
	}
	for _, opts := range []*core.Options{&localOpts, &remoteOpts} {
		opts.RestrictRead = true
		opts.RestrictGrep = true
		opts.RestrictEdit = true
		opts.RestrictWrite = true
		opts.RestrictPatch = true
	}
	local := startIntegrationSession(t, localOpts)
	remote := startIntegrationSession(t, remoteOpts)
	return parityRun{
		localSink: localSink, remoteSink: remoteSink, localTr: localTr, remoteTr: remoteTr,
		capture: capture, localRoot: localRoot, hostRoot: hostRoot, local: local, remote: remote,
	}
}

func runParitySessions(t *testing.T, p parityRun) {
	t.Helper()
	runIntegrationSession(t, p.local, "parity")
	runIntegrationSession(t, p.remote, "parity")
}

// runParitySessionsWithContext runs both parity sessions under one bounded
// context, so a test-installed guard covers Prompt and Wait as well as the
// job waits that follow.
func runParitySessionsWithContext(ctx context.Context, p parityRun) error {
	for _, session := range []struct {
		name string
		s    *core.Session
	}{{"local", p.local}, {"remote", p.remote}} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := session.s.Prompt(ctx, "parity"); err != nil {
			return fmt.Errorf("%s Prompt: %w", session.name, err)
		}
		if _, err := session.s.Wait(ctx); err != nil {
			return fmt.Errorf("%s Wait: %w", session.name, err)
		}
	}
	return nil
}

func (p parityRun) normalize(text string) string {
	sep := string(os.PathSeparator)
	text = strings.ReplaceAll(text, p.localRoot+sep, "")
	text = strings.ReplaceAll(text, p.hostRoot+sep, "")
	text = strings.ReplaceAll(text, p.localRoot, "<ROOT>")
	text = strings.ReplaceAll(text, p.hostRoot, "<ROOT>")
	return text
}

func (p parityRun) compare(t *testing.T, tool string, localCount, remoteCount int) ([]*core.ToolResultRecord, []*core.ToolResultRecord) {
	t.Helper()
	localResults := integrationResults(p.localSink, tool)
	remoteResults := integrationResults(p.remoteSink, tool)
	if len(localResults) != localCount || len(remoteResults) != remoteCount {
		t.Fatalf("%s results local=%d remote=%d, want %d/%d", tool, len(localResults), len(remoteResults), localCount, remoteCount)
	}
	for i := range localResults {
		p.compareOne(t, fmt.Sprintf("%s[%d]", tool, i), localResults[i], remoteResults[i])
	}
	return localResults, remoteResults
}

func (p parityRun) compareOne(t *testing.T, label string, local, remote *core.ToolResultRecord) {
	t.Helper()
	if local.IsError != remote.IsError {
		t.Errorf("%s IsError local=%v remote=%v\n local=%q\n remote=%q", label, local.IsError, remote.IsError, local.Text, remote.Text)
	}
	if lt, rt := p.normalize(local.Text), p.normalize(remote.Text); lt != rt {
		t.Errorf("%s text differs:\n local=%q\n remote=%q", label, lt, rt)
	}
	if ls, rs := p.normalize(string(local.Structured)), p.normalize(string(remote.Structured)); ls != rs {
		t.Errorf("%s structured differs:\n local=%s\n remote=%s", label, ls, rs)
	}
}

func (p parityRun) assertTimeoutParity(t *testing.T, local, remote *core.ToolResultRecord, wantAfter string) {
	t.Helper()
	if local == nil || remote == nil {
		t.Fatal("missing bash timeout results")
	}
	localFields := envelopeFields(t, local.Structured)
	remoteFields := envelopeFields(t, remote.Structured)
	for _, key := range []string{"returncode", "timed_out", "output"} {
		if string(localFields[key]) != string(remoteFields[key]) {
			t.Errorf("timeout %s local=%s remote=%s", key, localFields[key], remoteFields[key])
		}
	}
	if string(localFields["timed_out"]) != "true" || string(remoteFields["timed_out"]) != "true" {
		t.Errorf("timeout outcome local=%s remote=%s, want both timed out", localFields["timed_out"], remoteFields["timed_out"])
	}
	if string(remoteFields["returncode"]) != "null" {
		t.Errorf("remote timeout returncode = %s, want null", remoteFields["returncode"])
	}
	localHint, remoteHint := envelopeHint(t, localFields), envelopeHint(t, remoteFields)
	if !strings.Contains(localHint, "Command timed out after") || !strings.Contains(remoteHint, "Command timed out after") {
		t.Errorf("timeout hints local=%q remote=%q", localHint, remoteHint)
	}
	if wantAfter != "" && !strings.Contains(remoteHint, "after "+wantAfter) {
		t.Errorf("remote timeout hint = %q, want after %s", remoteHint, wantAfter)
	}
}

func (p parityRun) expectPosts(t *testing.T, scenario []pootest.Call) {
	t.Helper()
	want := 0
	for _, call := range scenario {
		if parityTargetNames[call.Name] {
			want++
		}
	}
	if got := len(p.capture.callRequests()); got != want {
		t.Errorf("remote calls = %d, want %d (one POST per logical operation): %+v", got, want, p.capture.requestTools())
	}
	if got := p.capture.infoRequestCount(); got != 1 {
		t.Errorf("handshake info requests = %d, want one cached handshake", got)
	}
}

func attachmentBlocks(tr *pootest.Transport) []core.ContentBlock {
	requests := tr.Requests()
	if len(requests) == 0 {
		return nil
	}
	var out []core.ContentBlock
	for _, message := range requests[len(requests)-1].Messages {
		for _, block := range message.Content {
			if block.Kind == core.ContentImage || block.Kind == core.ContentAudio {
				out = append(out, block)
			}
		}
	}
	return out
}

func TestLocalRemoteParityTable(t *testing.T) {
	t.Run("argument aliases", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"cmd": "printf '%s' alias-ok"}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := runParity(t, nil, scenario, nil)
		p.compare(t, "bash", 1, 1)
		p.expectPosts(t, scenario)
		if p.capture.callRequests()[0].Policy.Background {
			t.Errorf("foreground call policy Background = true, want false")
		}
		if got := lastResultText(p.remoteSink, "bash"); !strings.Contains(got, "alias-ok") {
			t.Errorf("remote result lacks alias output: %q", got)
		}
	})

	t.Run("saved script revision", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "scripts", map[string]any{"action": "save", "name": "parity", "command": `printf 'r=%s:%s' "$1" "$2"`}),
			integrationCall("c2", "bash", map[string]any{"saved": "parity", "args": []string{"a b", "$(echo bad)"}}),
		}
		scenario[1].Arguments = addWorkspace(t, scenario[1].Arguments, "ws")
		p := runParity(t, nil, scenario, nil)
		_, _ = p.compare(t, "bash", 1, 1)
		p.expectPosts(t, scenario)
		localCalls := integrationCallRecords(p.localSink, "bash")
		remoteCalls := integrationCallRecords(p.remoteSink, "bash")
		if len(localCalls) != 1 || len(remoteCalls) != 1 || localCalls[0].Script == nil || remoteCalls[0].Script == nil {
			t.Fatalf("script references local=%+v remote=%+v", localCalls, remoteCalls)
		}
		if *localCalls[0].Script != *remoteCalls[0].Script || remoteCalls[0].Script.Revision != 1 {
			t.Errorf("script refs differ: local=%+v remote=%+v", localCalls[0].Script, remoteCalls[0].Script)
		}
	})

	t.Run("stdin and args", func(t *testing.T) {
		raw := map[string]any{
			"command": `cat; printf '[%s][%s]' "$1" "$2"`,
			"args":    []string{"a b", "$(echo bad)"},
			"input":   "hello\n",
		}
		scenario := []pootest.Call{integrationCall("c1", "bash", raw)}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, nil, scenario, nil)
		p.compare(t, "bash", 1, 1)
		p.expectPosts(t, scenario)
		got := lastResultText(p.remoteSink, "bash")
		if !strings.Contains(got, `hello\n[a b][$(echo bad)]`) {
			t.Errorf("remote output = %q, want stdin and args as data", got)
		}
	})

	t.Run("workspace preset environment", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": `printf '%s' "$POO_WS_PRESET"`}),
		}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, nil, scenario, func(opts *core.Options) {
			opts.Env = append(opts.Env, "POO_WS_PRESET=inherited")
		})
		_, _ = p.compare(t, "bash", 1, 1)
		p.expectPosts(t, scenario)
		if got := lastResultText(p.remoteSink, "bash"); !strings.Contains(got, "preset-value") || strings.Contains(got, "inherited") {
			t.Errorf("remote preset output = %q, want the preset applied once", got)
		}
	})

	t.Run("bash child scrub", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": `printf '%s|%s' "$KEEP" "${DROP-unset}"`}),
		}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, nil, scenario, func(opts *core.Options) {
			opts.Env = append(opts.Env, "KEEP=keep-value", "DROP=drop-secret")
			tools := opts.Tools
			tools["bash"] = bash.New(bash.WithScrub(bash.Scrub{Names: []string{"DROP"}}))
			opts.Tools = tools
		})
		_, _ = p.compare(t, "bash", 1, 1)
		p.expectPosts(t, scenario)
		if got := lastResultText(p.remoteSink, "bash"); !strings.Contains(got, "keep-value|unset") || strings.Contains(got, "drop-secret") {
			t.Errorf("remote child env = %q, want scrubbed child environment", got)
		}
	})

	t.Run("foreground timeout and configured ceiling", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": "sleep 3", "timeout": 60000}),
		}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, nil, scenario, func(opts *core.Options) {
			opts.Settings.BashTimeoutS = 1
		})
		p.expectPosts(t, scenario)
		localResult := lastResultRecord(p.localSink, "bash")
		remoteResult := lastResultRecord(p.remoteSink, "bash")
		if localResult == nil || remoteResult == nil {
			t.Fatal("missing bash results")
		}
		localFields := envelopeFields(t, localResult.Structured)
		remoteFields := envelopeFields(t, remoteResult.Structured)
		for _, key := range []string{"returncode", "timed_out", "output"} {
			if string(localFields[key]) != string(remoteFields[key]) {
				t.Errorf("timeout %s local=%s remote=%s", key, localFields[key], remoteFields[key])
			}
		}
		if string(localFields["timed_out"]) != "true" || string(localFields["returncode"]) != "null" {
			t.Errorf("timeout outcome = %+v, want timed out without a return code", remoteFields)
		}
		localHint, remoteHint := envelopeHint(t, localFields), envelopeHint(t, remoteFields)
		if !strings.Contains(localHint, "Command timed out after") || !strings.Contains(remoteHint, "Command timed out after") {
			t.Errorf("timeout hints local=%q remote=%q", localHint, remoteHint)
		}
		if !strings.Contains(remoteHint, "after 1s") {
			t.Errorf("remote timeout hint = %q, want the configured 1s ceiling", remoteHint)
		}
	})

	t.Run("observation and read caps", func(t *testing.T) {
		long := strings.Repeat("line of text\n", 30)
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": "printf '%0120d' 0"}),
			integrationCall("c2", "read", map[string]any{"path": "long.txt"}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := runParity(t, map[string]string{"long.txt": long}, scenario, func(opts *core.Options) {
			opts.Settings.ObservationCapChars = 80
			opts.Settings.ReadOutputCapChars = 60
		})
		p.compare(t, "bash", 1, 1)
		p.compare(t, "read", 1, 1)
		p.expectPosts(t, scenario)
	})

	t.Run("tool instance limits", func(t *testing.T) {
		long := strings.Repeat("line of text\n", 30)
		matches := strings.Repeat("needle line of text\n", 30)
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": "sleep 3"}),
			integrationCall("c2", "bash", map[string]any{"command": "printf '%0120d' 0"}),
			integrationCall("c3", "read", map[string]any{"path": "long.txt"}),
			integrationCall("c4", "grep", map[string]any{"pattern": "needle", "path": "matches.txt"}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := runParity(t, map[string]string{"long.txt": long, "matches.txt": matches}, scenario, func(opts *core.Options) {
			tools := opts.Tools
			tools["bash"] = &bash.Tool{Timeout: 1500 * time.Millisecond, ObservationCap: 80}
			tools["read"] = &read.Tool{OutputCap: 60}
			tools["grep"] = &grep.Tool{ObservationCap: 80}
			opts.Tools = tools
		})
		p.expectPosts(t, scenario)
		localBash := integrationResults(p.localSink, "bash")
		remoteBash := integrationResults(p.remoteSink, "bash")
		if len(localBash) != 2 || len(remoteBash) != 2 {
			t.Fatalf("bash results local=%d remote=%d, want 2/2", len(localBash), len(remoteBash))
		}
		p.assertTimeoutParity(t, localBash[0], remoteBash[0], "1.5s")
		p.compareOne(t, "bash capped output", localBash[1], remoteBash[1])
		if fields := envelopeFields(t, remoteBash[1].Structured); len(fields["elided_chars"]) == 0 {
			t.Errorf("remote bash output was not capped: %s", remoteBash[1].Structured)
		}
		localRead := integrationResults(p.localSink, "read")
		remoteRead := integrationResults(p.remoteSink, "read")
		if len(localRead) != 1 || len(remoteRead) != 1 {
			t.Fatalf("read results local=%d remote=%d, want 1/1", len(localRead), len(remoteRead))
		}
		p.compareOne(t, "read capped output", localRead[0], remoteRead[0])
		if !strings.Contains(remoteRead[0].Text, "capped") {
			t.Errorf("remote read output was not capped: %q", remoteRead[0].Text)
		}
		p.compare(t, "grep", 1, 1)
	})

	t.Run("tool instance limits override session settings", func(t *testing.T) {
		long := strings.Repeat("line of text\n", 30)
		matches := strings.Repeat("needle line of text\n", 30)
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": "sleep 3"}),
			integrationCall("c2", "bash", map[string]any{"command": "printf '%0120d' 0"}),
			integrationCall("c3", "read", map[string]any{"path": "long.txt"}),
			integrationCall("c4", "grep", map[string]any{"pattern": "needle", "path": "matches.txt"}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := runParity(t, map[string]string{"long.txt": long, "matches.txt": matches}, scenario, func(opts *core.Options) {
			opts.Settings.BashTimeoutS = 1
			opts.Settings.ObservationCapChars = 80
			opts.Settings.ReadOutputCapChars = 80
			tools := opts.Tools
			tools["bash"] = &bash.Tool{Timeout: 2 * time.Second, ObservationCap: 20}
			tools["read"] = &read.Tool{OutputCap: 20}
			tools["grep"] = &grep.Tool{ObservationCap: 20}
			opts.Tools = tools
		})
		p.expectPosts(t, scenario)
		localBash := integrationResults(p.localSink, "bash")
		remoteBash := integrationResults(p.remoteSink, "bash")
		if len(localBash) != 2 || len(remoteBash) != 2 {
			t.Fatalf("bash results local=%d remote=%d, want 2/2", len(localBash), len(remoteBash))
		}
		p.assertTimeoutParity(t, localBash[0], remoteBash[0], "1s")
		p.compareOne(t, "bash capped output", localBash[1], remoteBash[1])
		if fields := envelopeFields(t, remoteBash[1].Structured); len(fields["elided_chars"]) == 0 {
			t.Errorf("remote bash output was not capped: %s", remoteBash[1].Structured)
		}
		localRead := integrationResults(p.localSink, "read")
		remoteRead := integrationResults(p.remoteSink, "read")
		if len(localRead) != 1 || len(remoteRead) != 1 {
			t.Fatalf("read results local=%d remote=%d, want 1/1", len(localRead), len(remoteRead))
		}
		p.compareOne(t, "read capped output", localRead[0], remoteRead[0])
		if !strings.Contains(remoteRead[0].Text, "capped") {
			t.Errorf("remote read output was not capped: %q", remoteRead[0].Text)
		}
		p.compare(t, "grep", 1, 1)
	})

	t.Run("grep across files is one request", func(t *testing.T) {
		files := map[string]string{
			"a.txt": "needle one\n",
			"b.txt": "needle two\n",
			"c.txt": "other\n",
		}
		scenario := []pootest.Call{
			integrationCall("c1", "grep", map[string]any{"pattern": "needle", "path": "."}),
		}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, files, scenario, nil)
		p.compare(t, "grep", 1, 1)
		p.expectPosts(t, scenario)
		if got := len(p.capture.callRequests()); got != 1 {
			t.Errorf("grep sent %d requests, want one", got)
		}
	})

	t.Run("image and audio attachments", func(t *testing.T) {
		image := []byte("\x89PNG\r\n\x1a\n" + "png-bytes")
		audio := []byte("RIFF\x24\x00\x00\x00WAVEfmt audio-bytes")
		scenario := []pootest.Call{
			integrationCall("c1", "read", map[string]any{"path": "pic.png"}),
			integrationCall("c2", "read", map[string]any{"path": "sound.wav"}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := runParity(t, map[string]string{"pic.png": string(image), "sound.wav": string(audio)}, scenario, func(opts *core.Options) {
			opts.Model.Inputs = []core.Modality{core.ModalityText, core.ModalityImage, core.ModalityAudio}
		})
		p.compare(t, "read", 2, 2)
		p.expectPosts(t, scenario)
		localAttachments := attachmentBlocks(p.localTr)
		remoteAttachments := attachmentBlocks(p.remoteTr)
		if len(localAttachments) != 2 || len(remoteAttachments) != 2 {
			t.Fatalf("attachments local=%d remote=%d, want image and audio", len(localAttachments), len(remoteAttachments))
		}
		for i := range localAttachments {
			if localAttachments[i].Kind != remoteAttachments[i].Kind ||
				localAttachments[i].MediaType != remoteAttachments[i].MediaType ||
				!bytes.Equal(localAttachments[i].Data, remoteAttachments[i].Data) {
				t.Errorf("attachment %d differs: local=%+v remote=%+v", i, localAttachments[i], remoteAttachments[i])
			}
		}
	})

	t.Run("structured results and errors", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{"command": "printf out; printf err >&2; exit 3"}),
			integrationCall("c2", "read", map[string]any{"path": "missing.txt"}),
			integrationCall("c3", "bash", map[string]any{"command": "true", "input": strings.Repeat("never-read\n", 1<<17)}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := runParity(t, nil, scenario, nil)
		p.compare(t, "bash", 2, 2)
		p.compare(t, "read", 1, 1)
		p.expectPosts(t, scenario)
	})

	t.Run("ordinary background job", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{
				"command":    "printf bg-ok",
				"background": true,
				"timeout":    60000,
			}),
		}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, nil, scenario, func(opts *core.Options) {
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := p.local.WaitJobs(ctx); err != nil {
			t.Fatalf("local WaitJobs: %v", err)
		}
		if err := p.remote.WaitJobs(ctx); err != nil {
			t.Fatalf("remote WaitJobs: %v", err)
		}
		p.expectPosts(t, scenario)
		localEnd := jobEnded(t, p.localSink)
		remoteEnd := jobEnded(t, p.remoteSink)
		if localEnd.Outcome != remoteEnd.Outcome || localEnd.TimedOut != remoteEnd.TimedOut ||
			p.normalize(localEnd.Text) != p.normalize(remoteEnd.Text) {
			t.Errorf("job end differs:\n local=%+v\n remote=%+v", localEnd, remoteEnd)
		}
		if remoteEnd.Outcome != core.OutcomeOK || !strings.Contains(remoteEnd.Text, "bg-ok") {
			t.Errorf("remote job end = %+v, want an OK job with its output", remoteEnd)
		}
		requests := p.capture.callRequests()
		if len(requests) != 1 {
			t.Fatalf("remote job calls = %d, want one", len(requests))
		}
		call := requests[0]
		if call.Call.JobID == "" || call.Call.Service {
			t.Errorf("remote job call metadata = %+v, want a job id and Service false", call.Call)
		}
		if !call.Policy.Background {
			t.Errorf("remote job policy Background = false, want true")
		}
		var sent map[string]json.RawMessage
		if err := json.Unmarshal(call.Arguments, &sent); err != nil {
			t.Fatalf("decoding remote job arguments: %v", err)
		}
		if string(sent["timeout"]) != "60000" {
			t.Errorf("remote job timeout argument = %s, want 60000", sent["timeout"])
		}
		if _, present := sent["background"]; present {
			t.Errorf("remote job arguments carry stripped background: %s", call.Arguments)
		}
	})

	t.Run("service lifetime", func(t *testing.T) {
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{
				"command": "nohup sh -c 'sleep 0.3; printf svc-ok > svc.out' >/dev/null 2>&1 &",
			}),
		}
		scenario[0].Arguments = addWorkspace(t, scenario[0].Arguments, "ws")
		p := runParity(t, nil, scenario, func(opts *core.Options) {
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold, Timeout: 100 * time.Millisecond}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := p.localSink.WaitRecords(ctx, "job.ended", 1); err != nil {
			t.Fatalf("local job.ended: %v", err)
		}
		if err := p.remoteSink.WaitRecords(ctx, "job.ended", 1); err != nil {
			t.Fatalf("remote job.ended: %v", err)
		}
		p.expectPosts(t, scenario)
		localEnd := jobEnded(t, p.localSink)
		remoteEnd := jobEnded(t, p.remoteSink)
		if localEnd.Outcome != remoteEnd.Outcome || localEnd.TimedOut != remoteEnd.TimedOut ||
			p.normalize(localEnd.Text) != p.normalize(remoteEnd.Text) {
			t.Errorf("service end differs:\n local=%+v\n remote=%+v", localEnd, remoteEnd)
		}
		if remoteEnd.Outcome != core.OutcomeOK || remoteEnd.TimedOut {
			t.Errorf("remote service end = %+v, want OK without a job timeout", remoteEnd)
		}
		if got := readTestFile(t, filepath.Join(p.localRoot, "svc.out")); got != "svc-ok" {
			t.Errorf("local service output = %q", got)
		}
		if got := readTestFile(t, filepath.Join(p.hostRoot, "svc.out")); got != "svc-ok" {
			t.Errorf("host service output = %q", got)
		}
		requests := p.capture.callRequests()
		if len(requests) != 1 {
			t.Fatalf("remote service calls = %d, want one", len(requests))
		}
		call := requests[0]
		if call.Call.JobID == "" || !call.Call.Service {
			t.Errorf("remote service call metadata = %+v, want a job id and Service true", call.Call)
		}
		if !call.Policy.Background {
			t.Errorf("remote service policy Background = false, want true")
		}
		if hasArgument(t, call.Arguments, "background") {
			t.Errorf("remote service arguments carry stripped background: %s", call.Arguments)
		}
	})

	t.Run("preparation policy snapshot", func(t *testing.T) {
		const gate = "policy-gate"
		scenario := []pootest.Call{
			integrationCall("c1", "bash", map[string]any{
				"command":    "while [ ! -f " + gate + " ]; do sleep 0.02; done",
				"background": true,
			}),
			integrationCall("c2", "bash", map[string]any{
				"command": "printf fg > fg.out; printf done > " + gate,
			}),
		}
		for i := range scenario {
			scenario[i].Arguments = addWorkspace(t, scenario[i].Arguments, "ws")
		}
		p := prepareParity(t, nil, scenario, func(opts *core.Options) {
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		})
		const guard = 10 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), guard)
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				for _, root := range []string{p.localRoot, p.hostRoot} {
					_ = os.WriteFile(filepath.Join(root, gate), []byte("done"), 0o600)
				}
			})
		}
		defer release()
		released := make(chan struct{})
		go func() {
			defer close(released)
			<-ctx.Done()
			release()
		}()
		defer func() {
			cancel()
			<-released
		}()
		runErr := runParitySessionsWithContext(ctx, p)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("foreground marker %q was not written within %s; released both roots to stop the background job: %v", gate, guard, runErr)
		}
		if runErr != nil {
			t.Fatalf("running parity sessions: %v", runErr)
		}
		if err := p.local.WaitJobs(ctx); err != nil {
			t.Fatalf("local WaitJobs: %v", err)
		}
		if err := p.remote.WaitJobs(ctx); err != nil {
			t.Fatalf("remote WaitJobs: %v", err)
		}
		p.expectPosts(t, scenario)
		requests := p.capture.callRequests()
		if len(requests) != 2 {
			t.Fatalf("remote calls = %d, want a job and a foreground call", len(requests))
		}
		jobIdx, fgIdx := -1, -1
		for i, req := range requests {
			if req.Call.JobID != "" {
				if jobIdx >= 0 {
					t.Fatalf("remote calls carry two job ids: %+v and %+v", requests[jobIdx].Call, req.Call)
				}
				jobIdx = i
				continue
			}
			if fgIdx >= 0 {
				t.Fatalf("remote calls carry two foreground requests: %+v and %+v", requests[fgIdx].Call, req.Call)
			}
			fgIdx = i
		}
		if jobIdx < 0 || fgIdx < 0 {
			t.Fatalf("remote calls job=%d foreground=%d, want one of each", jobIdx, fgIdx)
		}
		jobReq, fgReq := requests[jobIdx], requests[fgIdx]
		if !jobReq.Policy.Background {
			t.Errorf("job policy Background = false, want true")
		}
		if len(jobReq.Policy.RunningJobs) != 0 {
			t.Errorf("job policy RunningJobs = %v, want the empty preparation snapshot", jobReq.Policy.RunningJobs)
		}
		if fgReq.Call.JobID != "" {
			t.Errorf("foreground job id = %q, want empty", fgReq.Call.JobID)
		}
		if fgReq.Policy.Background {
			t.Errorf("foreground policy Background = true, want false")
		}
		if len(fgReq.Policy.RunningJobs) != 1 || fgReq.Policy.RunningJobs[0] != jobReq.Call.JobID {
			t.Errorf("foreground policy RunningJobs = %v, want [%s]", fgReq.Policy.RunningJobs, jobReq.Call.JobID)
		}
		if hasArgument(t, jobReq.Arguments, "background") || hasArgument(t, fgReq.Arguments, "background") {
			t.Errorf("remote arguments carry stripped background: job=%s fg=%s", jobReq.Arguments, fgReq.Arguments)
		}
	})

	t.Run("cancellation before dispatch", func(t *testing.T) {
		localRoot := t.TempDir()
		hostRoot := t.TempDir()
		tool := bashTool(t)
		raw := []byte(`{"command":"printf ran > cancelled.txt"}`)
		prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: localRoot})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		localResult, err := tool.Call(ctx, prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: localRoot}, Env: remoteSessionEnv()})
		if err != nil {
			t.Fatalf("local cancelled call: %v", err)
		}
		if !localResult.IsError {
			t.Errorf("local cancelled result = %+v, want an error result", localResult)
		}
		if fields := envelopeFields(t, localResult.Structured); string(fields["returncode"]) != "null" {
			t.Errorf("local cancelled returncode = %s, want null", fields["returncode"])
		}
		if _, err := os.Stat(filepath.Join(localRoot, "cancelled.txt")); !os.IsNotExist(err) {
			t.Errorf("local cancelled call wrote a file (err %v)", err)
		}
		h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
		d, capture := integrationDialerWithTransport(t, h.Addr(), integrationCredEnv, integrationCredential)
		client, err := d(context.Background(), core.WorkspaceTarget{Name: "ws", Address: h.Addr(), CredentialEnv: integrationCredEnv})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer client.Close()
		_, err = client.Call(ctx, core.WorkspaceRequest{
			Workspace: "ws", Root: client.Info().Root, Tool: "bash", Arguments: raw, Env: []string{},
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("remote cancelled error = %v, want context.Canceled", err)
		}
		if got := len(capture.callRequests()); got != 0 {
			t.Errorf("cancelled remote call sent %d requests, want none", got)
		}
		if _, err := os.Stat(filepath.Join(hostRoot, "cancelled.txt")); !os.IsNotExist(err) {
			t.Errorf("cancelled remote call wrote a file (err %v)", err)
		}
	})
}

func bashTool(t *testing.T) *bash.Tool {
	t.Helper()
	return bash.New()
}

func jobEnded(t *testing.T, sink *pootest.Sink) *core.JobEndedRecord {
	t.Helper()
	for _, rec := range sink.Records() {
		if end, ok := rec.(*core.JobEndedRecord); ok {
			return end
		}
	}
	t.Fatal("missing job.ended record")
	return nil
}

func addWorkspace(t *testing.T, raw json.RawMessage, name string) json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(name)
	fields["workspace"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func lastResultText(sink *pootest.Sink, tool string) string {
	results := integrationResults(sink, tool)
	if len(results) == 0 {
		return ""
	}
	return results[len(results)-1].Text
}

func lastResultRecord(sink *pootest.Sink, tool string) *core.ToolResultRecord {
	results := integrationResults(sink, tool)
	if len(results) == 0 {
		return nil
	}
	return results[len(results)-1]
}

func envelopeFields(t *testing.T, structured json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(structured, &fields); err != nil {
		t.Fatalf("decoding bash envelope %s: %v", structured, err)
	}
	return fields
}

func envelopeHint(t *testing.T, fields map[string]json.RawMessage) string {
	t.Helper()
	var hint string
	if len(fields["hint"]) == 0 {
		return ""
	}
	if err := json.Unmarshal(fields["hint"], &hint); err != nil {
		t.Fatalf("decoding bash hint: %v", err)
	}
	return hint
}

func hasArgument(t *testing.T, raw json.RawMessage, name string) bool {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decoding arguments %s: %v", raw, err)
	}
	_, ok := fields[name]
	return ok
}
