package remote_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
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
	addressToken := "remote-address-sentinel-4f8e2c"
	envName := "POO_S6_ENV_SENTINEL_7D9A"
	secret := "remote-secret-sentinel-3b1c9e2d7f"
	presetValue := "remote-preset-sentinel-5e2d"
	sentinels := []string{addressToken, "unix://", envName, secret, presetValue}

	sockDir := filepath.Join(t.TempDir(), addressToken)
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
	opts := integrationOptions(t, tr, sink, localDir, ws, integrationDialer(envName, secret).Dial)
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
	list := lastResultText(sink, "workspaces")
	if !strings.Contains(list, "api") || !strings.Contains(list, "remote") || !strings.Contains(list, "default") {
		t.Errorf("workspaces list = %q, want the sanitized remote binding", list)
	}
	results := integrationResults(sink, "workspaces")
	if len(results) != 2 {
		t.Fatalf("workspaces results = %d, want 2", len(results))
	}
	for _, r := range results {
		assertNoSentinels(t, "list/inspect", r.Text, sentinels)
	}
	if !strings.Contains(results[1].Text, "api tree") || !strings.Contains(results[1].Text, "preset: dev") {
		t.Errorf("inspect = %q, want description and preset", results[1].Text)
	}

	// Saved-script evidence carries the sanitized projection and the root.
	evText := hookEvidenceText(t, hook)
	if !strings.Contains(evText, `"workspace":{"name":"api"`) || !strings.Contains(evText, hostRoot) {
		t.Errorf("bash evidence = %s, want sanitized workspace metadata", evText)
	}

	// Compaction rebuilds the notice and keeps every surface clean.
	if _, err := original.Compact(context.Background(), core.CompactOptions{}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	runIntegrationSession(t, original, "after compaction")
	afterRequests := tr.Requests()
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
	if err := original.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	newSock := filepath.Join(t.TempDir(), "ws.sock")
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
	newDialer, capture := integrationDialerWithTransport(t, newHost.Addr(), newEnv, newSecret)
	restoreOpts := integrationOptions(t, newTr, newSink, localDir, newWS, newDialer.Dial)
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
	if len(capture.requests) != 1 || capture.infoReqs != 1 {
		t.Errorf("new host calls=%d info=%d, want one call and one handshake; old records text=%q", len(capture.requests), capture.infoReqs, recordText)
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
	hostRoot := t.TempDir()
	h := startIntegrationHost(t, "", hostRoot, envName, secret, nil)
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
	opts := integrationOptions(t, tr, sink, t.TempDir(), ws, dialer.Dial)
	opts.Env = append(opts.Env, "KEEP=keep-value", clientEnv+"="+sharedSecret, hostEnv+"="+hostPlaceholder)
	opts.Tools = remoteSessionTools()
	opts.Tools["bash"] = bash.New(bash.WithScrub(bash.Scrub{Deny: []string{clientEnv}}))
	s := startIntegrationSession(t, opts)
	runIntegrationSession(t, s, "child env isolation")

	bash := integrationResults(sink, "bash")
	if len(bash) != 1 || bash[0].IsError || !strings.Contains(bash[0].Text, "keep-value|unset|unset") {
		t.Fatalf("bash result = %+v text=%q isError=%v, want scrubbed child environment", bash, bash[0].Text, bash[0].IsError)
	}
	for _, bad := range []string{sharedSecret, hostPlaceholder} {
		if strings.Contains(bash[0].Text, bad) {
			t.Errorf("bash result leaks %q: %s", bad, bash[0].Text)
		}
	}
	if len(capture.requests) != 1 {
		t.Fatalf("remote bash calls = %d, want one", len(capture.requests))
	}
	sentEnv := strings.Join(capture.requests[0].Env, "\n")
	if strings.Contains(sentEnv, clientEnv) || strings.Contains(sentEnv, sharedSecret) {
		t.Errorf("wire env carries the client credential: %v", capture.requests[0].Env)
	}
	recordTexts(t, sink, []string{sharedSecret, hostPlaceholder})
}
