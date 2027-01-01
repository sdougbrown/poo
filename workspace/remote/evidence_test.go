package remote_test

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/host"
)

type evidenceHook struct {
	mu       sync.Mutex
	infos    []core.ToolCallInfo
	contexts []core.HookContext
}

func (h *evidenceHook) BeforeTool(hctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.infos = append(h.infos, info)
	h.contexts = append(h.contexts, hctx)
	return core.Allow(), nil
}

// argvRecordingExecutor wraps a real executor and records every child
// command it launches, so a test can observe the launch argv directly.
type argvRecordingExecutor struct {
	base pooexec.Executor
	mu   sync.Mutex
	argv [][]string
}

func (e *argvRecordingExecutor) Name() string { return e.base.Name() }

func (e *argvRecordingExecutor) Capabilities() pooexec.Capabilities {
	return pooexec.CapabilitiesOf(e.base)
}

func (e *argvRecordingExecutor) Start(ctx context.Context, command pooexec.Command, out io.Writer) (pooexec.Process, error) {
	e.mu.Lock()
	e.argv = append(e.argv, slices.Clone(command.Argv))
	e.mu.Unlock()
	return e.base.Start(ctx, command, out)
}

func (e *argvRecordingExecutor) argvs() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]string, len(e.argv))
	for i, argv := range e.argv {
		out[i] = slices.Clone(argv)
	}
	return out
}

type manualCompactor struct{}

func (manualCompactor) ShouldCompact(core.View, core.ContextBudget) bool { return false }
func (manualCompactor) Compact(context.Context, core.CompactionEnv) (core.Compaction, error) {
	return core.Compaction{
		Strategy: "manual",
		Replace: &core.RangeReplacement{
			Cut:      core.TurnRange{First: 1, Last: 1},
			Messages: []core.Message{core.NewTextMessage(core.RoleUser, "compacted summary")},
		},
	}, nil
}

func integrationSessionHeader(t *testing.T, opts core.Options) *core.SessionCreatedRecord {
	t.Helper()
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:     core.FormatVersion,
			SessionID:  opts.SessionID,
			Mode:       "logged",
			CreatedAt:  "2026-01-01T00:00:00Z",
			WorkingDir: opts.WorkingDir,
		},
	}
}

func codecRecords(t *testing.T, records []core.Record) ([]string, []core.Record) {
	t.Helper()
	codec := session.JSONLCodec{}
	lines := make([]string, 0, len(records))
	decoded := make([]core.Record, 0, len(records))
	for _, rec := range records {
		data, err := codec.Encode(rec)
		if err != nil {
			t.Fatalf("encoding %s: %v", rec.Meta().Record, err)
		}
		lines = append(lines, string(data))
		back, err := codec.Decode(data)
		if err != nil {
			t.Fatalf("decoding %s: %v", rec.Meta().Record, err)
		}
		decoded = append(decoded, back)
	}
	return lines, decoded
}

func assertNoSentinels(t *testing.T, surface, text string, sentinels []string) {
	t.Helper()
	for _, sentinel := range sentinels {
		if sentinel != "" && strings.Contains(text, sentinel) {
			t.Errorf("%s leaks %q", surface, sentinel)
		}
	}
}

func requestText(reqs []core.ChatRequest) string {
	var b strings.Builder
	for _, req := range reqs {
		data, _ := json.Marshal(struct {
			Messages []core.Message
			Tools    []core.ToolSpec
		}{Messages: req.Messages, Tools: req.Tools})
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.String()
}

func recordTexts(t *testing.T, sink *pootest.Sink, sentinels []string) string {
	t.Helper()
	records := sink.Records()
	lines, _ := codecRecords(t, records)
	assertNoSentinels(t, "serialized records", strings.Join(lines, "\n"), sentinels)
	return strings.Join(lines, "\n")
}

func hookEvidenceText(t *testing.T, hook *evidenceHook) string {
	t.Helper()
	hook.mu.Lock()
	defer hook.mu.Unlock()
	var b strings.Builder
	for i, info := range hook.infos {
		fields := map[string]any{
			"tool":       info.Spec.Name,
			"arguments":  string(info.Arguments),
			"summary":    info.Prepared.Summary(),
			"workingdir": info.WorkingDir,
			"remote":     info.Remote,
			"workspace":  info.Workspace,
		}
		if ev, ok := info.Prepared.(core.EvidenceArgumenter); ok {
			fields["evidence"] = string(ev.EvidenceArguments())
		}
		data, _ := json.Marshal(fields)
		b.Write(data)
		b.WriteByte('\n')
		if i < len(hook.contexts) {
			hctx := hook.contexts[i]
			ctxData, _ := json.Marshal(map[string]any{
				"workingdir": hctx.WorkingDir,
				"remote":     hctx.Remote,
				"workspace":  hctx.Workspace,
			})
			b.Write(ctxData)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func TestRemoteBindingNeverLeaksConnectionMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Unix socket address sentinel needs a Unix socket path")
	}
	addressToken := "remote-address-sentinel-4f8e2c"
	envName := "POO_S6_ENV_SENTINEL_7D9A"
	secret := "remote-secret-sentinel-3b1c9e2d7f"
	presetValue := "remote-preset-sentinel-5e2d"
	sentinels := []string{addressToken, "unix://", envName, secret, presetValue}

	sockDir := filepath.Join(shortSocketDir(t, addressToken), addressToken)
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	listen := (&url.URL{Scheme: "unix", Path: filepath.Join(sockDir, "ws.sock")}).String()
	hostRoot := t.TempDir()
	writeTestFile(t, filepath.Join(hostRoot, "probe.txt"), "remote-probe-content")
	localDir := t.TempDir()
	writeTestFile(t, filepath.Join(localDir, "local.txt"), "LOCAL-POISON-SENTINEL")
	startIntegrationHost(t, listen, hostRoot, envName, secret, nil)

	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: listen, CredentialEnv: envName, Preset: "dev", Description: "api tree"},
		},
		Presets: map[string]map[string]string{"dev": {"POO_S6_PRESET": presetValue}},
		Default: "api",
	}
	hook := &evidenceHook{}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "scripts", map[string]any{"action": "save", "name": "emit", "command": "printf script-ok"}),
		integrationCall("c2", "bash", map[string]any{"workspace": "api", "saved": "emit", "args": []string{"one"}}),
		integrationCall("c3", "read", map[string]any{"workspace": "api", "path": "probe.txt"}),
		integrationCall("c4", "workspaces", map[string]any{"action": "list"}),
		integrationCall("c5", "workspaces", map[string]any{"action": "inspect", "name": "api"}),
	)...)
	sink := pootest.NewSink()
	captures := newDialCapture()
	opts := integrationOptions(t, tr, sink, localDir, ws, capturingDialer(t, map[string]string{envName: secret}, captures))
	opts.BeforeTool = []core.BeforeToolHook{hook}
	opts.Compactor = manualCompactor{}
	original := startIntegrationSession(t, opts)
	runIntegrationSession(t, original, "evidence run")

	// Serialized records, events, tool results, requests and evidence.
	recordText := recordTexts(t, sink, sentinels)
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.IsError {
			t.Errorf("unexpected error result for %s: %s", r.Tool, r.Text)
		}
	}
	eventsJSON, _ := json.Marshal(original.Events())
	assertNoSentinels(t, "events", string(eventsJSON), sentinels)
	assertNoSentinels(t, "model requests", requestText(tr.Requests()), sentinels)
	assertNoSentinels(t, "bash evidence", hookEvidenceText(t, hook), sentinels)

	// The notice, list and inspect show the sanitized binding only.
	notices := 0
	for _, req := range tr.Requests() {
		for _, msg := range req.Messages {
			text := msg.Text()
			if strings.Contains(text, "Saved workspaces:") {
				notices++
				assertNoSentinels(t, "notice", text, sentinels)
				for _, want := range []string{"api", "remote", "default", "preset: dev", "api tree"} {
					if !strings.Contains(text, want) {
						t.Errorf("notice = %q, want %q", text, want)
					}
				}
			}
		}
	}
	if notices == 0 {
		t.Error("no workspace notice reached the model")
	}
	results := integrationResults(sink, "workspaces")
	if len(results) != 2 {
		t.Fatalf("workspaces results = %d, want 2", len(results))
	}
	listText, inspectText := results[0].Text, results[1].Text
	assertNoSentinels(t, "workspace list", listText, sentinels)
	assertNoSentinels(t, "workspace inspect", inspectText, sentinels)
	for _, want := range []string{"Saved workspaces:", "api", "remote", "default"} {
		if !strings.Contains(listText, want) {
			t.Errorf("workspaces list = %q, want %q", listText, want)
		}
	}
	for _, want := range []string{"api", "remote", "default", "api tree", "preset: dev"} {
		if !strings.Contains(inspectText, want) {
			t.Errorf("workspace inspect = %q, want %q", inspectText, want)
		}
	}
	if strings.Contains(inspectText, "Saved workspaces:") {
		t.Errorf("inspect = %q, want a single workspace line", inspectText)
	}

	// Saved-script evidence carries the sanitized projection and the root.
	evText := hookEvidenceText(t, hook)
	if !strings.Contains(evText, `"workspace":{"name":"api"`) || !strings.Contains(evText, hostRoot) {
		t.Errorf("bash evidence = %s, want sanitized workspace metadata", evText)
	}

	// Compaction rebuilds the notice and keeps every surface clean. Only
	// requests made after the compaction boundary are scanned for the rebuilt
	// notice.
	boundary := len(tr.Requests())
	if _, err := original.Compact(context.Background(), core.CompactOptions{}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	runIntegrationSession(t, original, "after compaction")
	afterRequests := tr.Requests()
	if len(afterRequests) <= boundary {
		t.Fatalf("model requests = %d, want at least one after the compaction boundary %d", len(afterRequests), boundary)
	}
	afterRequests = afterRequests[boundary:]
	assertNoSentinels(t, "requests after compaction", requestText(afterRequests), sentinels)
	compactNotices := 0
	for _, req := range afterRequests {
		for _, msg := range req.Messages {
			if strings.Contains(msg.Text(), "Saved workspaces:") {
				compactNotices++
				assertNoSentinels(t, "compaction notice", msg.Text(), sentinels)
			}
		}
	}
	if compactNotices == 0 {
		t.Error("no workspace notice after compaction")
	}
	eventsJSON, _ = json.Marshal(original.Events())
	assertNoSentinels(t, "events after compaction", string(eventsJSON), sentinels)
	recordTexts(t, sink, sentinels)

	// Close and restore with the binding changed to a new host. Only the new
	// host is contacted, and the restored session keeps metadata off every
	// surface.
	records := append([]core.Record{integrationSessionHeader(t, opts)}, sink.Records()...)
	_, decoded := codecRecords(t, records)
	oldCapture := captures.captureAt(listen)
	if oldCapture == nil {
		t.Fatal("the original session never contacted the old host")
	}
	oldRequests := oldCapture.callRequests()
	oldCalls, oldInfo := len(oldRequests), oldCapture.infoRequestCount()
	if oldCalls != 2 || oldInfo != 1 {
		t.Errorf("old host contacts = %d calls/%d handshakes, want 2/1", oldCalls, oldInfo)
	}
	if err := original.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	targetsBefore := len(captures.targetsSnapshot())
	newSock := filepath.Join(shortSocketDir(t), "ws.sock")
	newListen := (&url.URL{Scheme: "unix", Path: newSock}).String()
	newHostRoot := t.TempDir()
	writeTestFile(t, filepath.Join(newHostRoot, "after.txt"), "new-host-content")
	newEnv := "POO_S6_NEW_ENV_SENTINEL"
	newSecret := "remote-new-secret-sentinel"
	newSentinels := []string{newListen, "unix://", newEnv, newSecret, addressToken, envName, secret, presetValue}
	newHost := startIntegrationHost(t, newListen, newHostRoot, newEnv, newSecret, nil)
	newWS := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: newHost.Addr(), CredentialEnv: newEnv, Preset: "dev", Description: "new api tree"},
		},
		Presets: map[string]map[string]string{"dev": {"POO_S6_PRESET": presetValue}},
		Default: "api",
	}
	newTr := integrationTransport(integrationTurns(
		integrationCall("r1", "read", map[string]any{"workspace": "api", "path": "after.txt"}),
	)...)
	newSink := pootest.NewSink()
	newDial := capturingDialer(t, map[string]string{newEnv: newSecret}, captures)
	restoreOpts := integrationOptions(t, newTr, newSink, localDir, newWS, newDial)
	restoreOpts.BeforeTool = []core.BeforeToolHook{hook}
	restored, _, err := core.Restore(restoreOpts, decoded)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	runIntegrationSession(t, restored, "after restore")
	got := lastResultText(newSink, "read")
	if !strings.Contains(got, "new-host-content") {
		t.Fatalf("restored read = %q, want the new host's content", got)
	}
	if strings.Contains(got, "remote-probe-content") || strings.Contains(got, "LOCAL-POISON-SENTINEL") {
		t.Errorf("restored read = %q, want no old host or local content", got)
	}
	if got := readTestFile(t, filepath.Join(hostRoot, "probe.txt")); got != "remote-probe-content" {
		t.Errorf("old host tree changed: %q", got)
	}
	restoredTargets := captures.targetsSnapshot()[targetsBefore:]
	if len(restoredTargets) != 1 {
		t.Fatalf("restored dials = %d, want one: %+v", len(restoredTargets), restoredTargets)
	}
	if restoredTargets[0].Address != newHost.Addr() || restoredTargets[0].CredentialEnv != newEnv {
		t.Errorf("restored dial target = %+v, want the new host binding", restoredTargets[0])
	}
	newCapture := captures.captureAt(newHost.Addr())
	if newCapture == nil {
		t.Fatal("the restored session never contacted the new host")
	}
	newRequests := newCapture.callRequests()
	newInfo := newCapture.infoRequestCount()
	if len(newRequests) != 1 || newInfo != 1 {
		t.Errorf("new host calls=%d info=%d, want one call and one handshake; old records text=%q", len(newRequests), newInfo, recordText)
	}
	if len(newRequests) == 1 && newRequests[0].Tool != "read" {
		t.Errorf("new host call tool = %q, want read", newRequests[0].Tool)
	}
	if len(oldCapture.callRequests()) != oldCalls || oldCapture.infoRequestCount() != oldInfo {
		t.Errorf("old host contacted after restore: calls=%d info=%d, want %d/%d", len(oldCapture.callRequests()), oldCapture.infoRequestCount(), oldCalls, oldInfo)
	}
	recordTexts(t, newSink, newSentinels)
	assertNoSentinels(t, "restored requests", requestText(newTr.Requests()), newSentinels)
	restoredEvents, _ := json.Marshal(restored.Events())
	assertNoSentinels(t, "restored events", string(restoredEvents), newSentinels)
	assertNoSentinels(t, "restored bash evidence", hookEvidenceText(t, hook), newSentinels)
}

func TestCredentialNeverInArgvTranscriptOrRecords(t *testing.T) {
	envName := "POO_S6_SECRET_ENV_SENTINEL"
	secret := "remote-credential-value-sentinel-8c4a1f"
	base, err := bwrap.New(bwrap.Options{})
	if err != nil {
		skipOrFailContainment(t, err)
	}
	recorder := &argvRecordingExecutor{base: base}
	hostRoot := t.TempDir()
	h := startIntegrationHost(t, "", hostRoot, envName, secret, func(cfg *host.Config) {
		tools := remoteHostTools()
		tools["bash"] = bash.New(bash.WithExecutor(recorder))
		cfg.Tools = tools
	})
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: h.Addr(), CredentialEnv: envName},
		},
		Default: "api",
	}
	hook := &evidenceHook{}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "bash", map[string]any{"workspace": "api", "command": "printf credential-ok"}),
		integrationCall("c2", "read", map[string]any{"workspace": "api", "path": "missing.txt"}),
	)...)
	sink := pootest.NewSink()
	opts := integrationOptions(t, tr, sink, t.TempDir(), ws, integrationDialer(envName, secret).Dial)
	opts.BeforeTool = []core.BeforeToolHook{hook}
	s := startIntegrationSession(t, opts)
	runIntegrationSession(t, s, "credential surfaces")

	sentinels := []string{secret}
	recordTexts(t, sink, sentinels)
	eventsJSON, _ := json.Marshal(s.Events())
	assertNoSentinels(t, "events", string(eventsJSON), sentinels)
	assertNoSentinels(t, "model requests", requestText(tr.Requests()), sentinels)
	assertNoSentinels(t, "bash evidence", hookEvidenceText(t, hook), sentinels)
	for _, rec := range sink.Records() {
		data, _ := json.Marshal(rec)
		assertNoSentinels(t, "record "+rec.Meta().Record, string(data), sentinels)
	}
	bash := integrationResults(sink, "bash")
	if len(bash) != 1 || bash[0].IsError || !strings.Contains(bash[0].Text, "credential-ok") {
		t.Fatalf("bash result = %+v", bash)
	}
	launches := recorder.argvs()
	if len(launches) != 1 {
		t.Fatalf("observed bash launches = %d, want 1", len(launches))
	}
	joinedArgv := strings.Join(launches[0], "\x00")
	if !strings.Contains(joinedArgv, "credential-ok") {
		t.Errorf("observed bash argv = %q, want the command", launches[0])
	}
	assertNoSentinels(t, "bash child argv", joinedArgv, sentinels)
	read := integrationResults(sink, "read")
	if len(read) != 1 || !read[0].IsError || !strings.Contains(read[0].Text, "missing.txt") {
		t.Fatalf("read result = %+v, want the error result without the secret", read)
	}
	binding := ws.Remotes["api"]
	if binding.CredentialEnv != envName || strings.Contains(binding.CredentialEnv, secret) {
		t.Errorf("binding credential field = %q, want only the environment variable name", binding.CredentialEnv)
	}
	if data, _ := json.Marshal(ws); strings.Contains(string(data), secret) {
		t.Errorf("workspace options carry the secret: %s", data)
	}
}

func TestRemoteBashChildEnvironmentIsolation(t *testing.T) {
	clientEnv := "POO_REMOTE_CLIENT_CRED"
	hostEnv := "POO_REMOTE_HOST_CRED"
	sharedSecret := "remote-shared-credential-sentinel"
	hostPlaceholder := "remote-host-placeholder-value"
	hostRoot := t.TempDir()
	h := startIntegrationHost(t, "", hostRoot, hostEnv, sharedSecret, nil)
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: h.Addr(), CredentialEnv: clientEnv},
		},
		Default: "api",
	}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "bash", map[string]any{
			"workspace": "api",
			"command":   `printf '%s|%s|%s' "$KEEP" "${` + clientEnv + `-unset}" "${` + hostEnv + `-unset}"`,
		}),
	)...)
	sink := pootest.NewSink()
	dialer, capture := integrationDialerWithTransport(t, h.Addr(), clientEnv, sharedSecret)
	opts := integrationOptions(t, tr, sink, t.TempDir(), ws, dialer)
	opts.Env = append(opts.Env, "KEEP=keep-value", clientEnv+"="+sharedSecret, hostEnv+"="+hostPlaceholder)
	opts.Tools = remoteSessionTools()
	opts.Tools["bash"] = bash.New(bash.WithScrub(bash.Scrub{Deny: []string{clientEnv}}))
	s := startIntegrationSession(t, opts)
	runIntegrationSession(t, s, "child env isolation")

	bash := integrationResults(sink, "bash")
	if len(bash) != 1 {
		t.Fatalf("bash results = %+v, want one", bash)
	}
	if bash[0].IsError || !strings.Contains(bash[0].Text, "keep-value|unset|unset") {
		t.Fatalf("bash result = %+v text=%q isError=%v, want scrubbed child environment", bash[0], bash[0].Text, bash[0].IsError)
	}
	for _, bad := range []string{sharedSecret, hostPlaceholder} {
		if strings.Contains(bash[0].Text, bad) {
			t.Errorf("bash result leaks %q: %s", bad, bash[0].Text)
		}
	}
	requests := capture.callRequests()
	if len(requests) != 1 {
		t.Fatalf("remote bash calls = %d, want one", len(requests))
	}
	sentEnv := strings.Join(requests[0].Env, "\n")
	if strings.Contains(sentEnv, clientEnv) || strings.Contains(sentEnv, sharedSecret) {
		t.Errorf("wire env carries the client credential: %v", requests[0].Env)
	}
	recordTexts(t, sink, []string{sharedSecret, hostPlaceholder})
}

func TestRemoteBashUsesFinalChildEnvironment(t *testing.T) {
	t.Run("custom and denied editor names", func(t *testing.T) {
		hostRoot := t.TempDir()
		h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
		ws := &core.WorkspaceOptions{
			Remotes: map[string]core.RemoteWorkspace{
				"api": {Address: h.Addr(), CredentialEnv: integrationCredEnv},
			},
			Default: "api",
		}
		tr := integrationTransport(integrationTurns(
			integrationCall("c1", "bash", map[string]any{
				"command": `printf '%s|%s|%s' "${EDITOR-unset}" "${GIT_EDITOR-unset}" "${VISUAL-unset}"`,
			}),
		)...)
		sink := pootest.NewSink()
		opts := integrationOptions(t, tr, sink, t.TempDir(), ws, integrationDialer(integrationCredEnv, integrationCredential).Dial)
		opts.Env = append(remoteSessionEnv(), "EDITOR=inherited-editor", "GIT_EDITOR=inherited-git", "VISUAL=inherited-visual")
		opts.Tools = remoteSessionTools()
		opts.Tools["bash"] = bash.New(bash.WithScrub(bash.Scrub{
			Set:  map[string]string{"EDITOR": "client-editor", "GIT_EDITOR": "client-git"},
			Deny: []string{"VISUAL"},
		}))
		s := startIntegrationSession(t, opts)
		runIntegrationSession(t, s, "final child environment")
		bashResults := integrationResults(sink, "bash")
		if len(bashResults) != 1 || bashResults[0].IsError {
			t.Fatalf("bash results = %+v", bashResults)
		}
		if got := bashResults[0].Text; !strings.Contains(got, "client-editor|client-git|unset") {
			t.Errorf("remote bash output = %q, want client-editor|client-git|unset", got)
		}
		if strings.Contains(bashResults[0].Text, "inherited-") {
			t.Errorf("remote bash output carries an inherited editor value: %q", bashResults[0].Text)
		}
	})

	t.Run("host credential overlapping an editor default", func(t *testing.T) {
		clientEnv := "POO_REMOTE_CLIENT_CRED"
		sharedSecret := "remote-editor-credential-sentinel"
		hostRoot := t.TempDir()
		h := startIntegrationHost(t, "", hostRoot, "EDITOR", sharedSecret, nil)
		ws := &core.WorkspaceOptions{
			Remotes: map[string]core.RemoteWorkspace{
				"api": {Address: h.Addr(), CredentialEnv: clientEnv},
			},
			Default: "api",
		}
		tr := integrationTransport(integrationTurns(
			integrationCall("c1", "bash", map[string]any{
				"command": `printf '%s|%s' "${EDITOR-unset}" "${GIT_EDITOR-unset}"`,
			}),
		)...)
		sink := pootest.NewSink()
		opts := integrationOptions(t, tr, sink, t.TempDir(), ws, integrationDialer(clientEnv, sharedSecret).Dial)
		opts.Tools = remoteSessionTools()
		opts.Tools["bash"] = bash.New(bash.WithScrub(bash.Scrub{
			Set: map[string]string{"EDITOR": "client-editor", "GIT_EDITOR": "client-git"},
		}))
		s := startIntegrationSession(t, opts)
		runIntegrationSession(t, s, "host credential editor")
		bashResults := integrationResults(sink, "bash")
		if len(bashResults) != 1 || bashResults[0].IsError {
			t.Fatalf("bash results = %+v", bashResults)
		}
		if got := bashResults[0].Text; !strings.Contains(got, "unset|client-git") {
			t.Errorf("remote bash output = %q, want unset|client-git", got)
		}
		if strings.Contains(bashResults[0].Text, sharedSecret) || strings.Contains(bashResults[0].Text, "client-editor") {
			t.Errorf("remote bash output leaks a credential or removed editor: %q", bashResults[0].Text)
		}
	})
}
