package bash_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestWorkspaceCannotChangeExecutorMounts(t *testing.T) {
	tool := bash.New(bash.WithExecutor(instantExecutor{}))
	_, err := tool.Prepare([]byte(`{"command":"pwd"}`), core.PrepareEnv{Workspace: &core.Workspace{Name: "other", Path: t.TempDir()}})
	if err == nil {
		t.Fatal("nonlocal executor accepted a new root")
	}
}

// TestRemoteWorkspacePrepareAllowsNonLocalClientExecutor covers the remote
// workspace. The host owns containment, so any client executor prepares a
// remote bash call. A local workspace selection still requires the local
// executor.
func TestRemoteWorkspacePrepareAllowsNonLocalClientExecutor(t *testing.T) {
	tool := bash.New(bash.WithExecutor(instantExecutor{}))
	workspace := &core.Workspace{Name: "other", Path: t.TempDir()}
	local := core.PrepareEnv{Workspace: workspace, WorkingDir: "/host/root"}
	remote := local
	remote.Remote = true
	prepared, err := tool.Prepare([]byte(`{"command":"pwd"}`), remote)
	if err != nil {
		t.Fatalf("remote workspace was refused: %v", err)
	}
	if prepared == nil {
		t.Fatal("Prepare returned no prepared call")
	}
	if _, err := tool.Prepare([]byte(`{"command":"pwd"}`), local); err == nil {
		t.Fatal("non-local executor accepted a local workspace")
	}
}

// TestRemoteWorkspaceProjectionInSummaryAndEvidence covers the sanitized
// tool-facing metadata a remote prepared Bash call shows.
func TestRemoteWorkspaceProjectionInSummaryAndEvidence(t *testing.T) {
	tool := bash.New()
	env := core.PrepareEnv{
		WorkingDir: "/srv/root",
		Remote:     true,
		WorkspaceProjection: &core.WorkspaceProjection{
			Name: "api", Path: "/srv/root", Preset: "dev", Description: "api tree",
		},
		WorkspaceEnv: map[string]string{"POO_WS": "1"},
	}
	prepared, err := tool.Prepare([]byte(`{"command":"echo hi"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	wantLocation := `[api: "/srv/root" preset "dev"] `
	if got := prepared.Summary(); got != wantLocation+"echo hi" {
		t.Errorf("summary = %q, want sanitized location %q", got, wantLocation)
	}
	asker, ok := prepared.(core.AskSummaryer)
	if !ok {
		t.Fatal("prepared call has no ask summary")
	}
	if got := asker.AskSummary(); got != wantLocation+"echo hi" {
		t.Errorf("ask summary = %q, want sanitized location %q", got, wantLocation)
	}
	evidencer, ok := prepared.(core.EvidenceArgumenter)
	if !ok {
		t.Fatal("prepared call has no evidence arguments")
	}
	var evidence struct {
		Workspace core.WorkspaceProjection `json:"workspace"`
	}
	if err := json.Unmarshal(evidencer.EvidenceArguments(), &evidence); err != nil {
		t.Fatalf("evidence arguments: %v", err)
	}
	if evidence.Workspace.Name != "api" || evidence.Workspace.Path != "/srv/root" || evidence.Workspace.Preset != "dev" || evidence.Workspace.Description != "api tree" {
		t.Errorf("evidence workspace = %+v, want the sanitized projection", evidence.Workspace)
	}
}

// TestRemoteSavedScriptPreservesArguments covers the arguments a remote
// Bash call sends. Only the saved script is replaced by the resolved
// source; args, stdin, timeout and description stay as they were.
func TestRemoteSavedScriptPreservesArguments(t *testing.T) {
	resolver := scriptEnv{"deploy": {
		Name: "deploy", Engine: core.ScriptEngineBash, Revision: 3, Sha256: "abc",
		Source: "printf '%s' \"$1\"",
	}}
	tool := bash.New()
	raw := []byte(`{"saved":"deploy","args":["one","two"],"input":"payload","timeout":2500,"description":"run deploy"}`)
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: t.TempDir(), Remote: true, Scripts: resolver})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	remoteArgs, ok := prepared.(core.RemoteArgumenter)
	if !ok {
		t.Fatal("prepared call has no remote arguments")
	}
	var original map[string]json.RawMessage
	if err := json.Unmarshal(raw, &original); err != nil {
		t.Fatal(err)
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(remoteArgs.RemoteArguments(raw), &sent); err != nil {
		t.Fatalf("remote arguments: %v", err)
	}
	if _, present := sent["saved"]; present {
		t.Error("remote arguments still carry saved")
	}
	var command string
	if err := json.Unmarshal(sent["command"], &command); err != nil || command != "printf '%s' \"$1\"" {
		t.Errorf("remote command = %q (err %v), want the resolved script source", command, err)
	}
	for _, key := range []string{"args", "input", "timeout", "description"} {
		if string(sent[key]) != string(original[key]) {
			t.Errorf("remote %s = %s, want %s", key, sent[key], original[key])
		}
	}
	for _, stripped := range []string{"workspace", "background"} {
		if _, present := sent[stripped]; present {
			t.Errorf("remote arguments restored stripped %q", stripped)
		}
	}

	inlineRaw := []byte(`{"command":"echo hi","description":"inline"}`)
	inline, err := tool.Prepare(inlineRaw, core.PrepareEnv{WorkingDir: t.TempDir(), Remote: true})
	if err != nil {
		t.Fatalf("preparing inline: %v", err)
	}
	if got := inline.(core.RemoteArgumenter).RemoteArguments(inlineRaw); string(got) != string(inlineRaw) {
		t.Errorf("inline remote arguments = %s, want unchanged %s", got, inlineRaw)
	}
}

// TestRemotePreparedTimeoutsMatchLocal covers the timeout bounds a remote
// Bash call resolves. The foreground bound, configured ceiling and job
// bound match the local preparation.
func TestRemotePreparedTimeoutsMatchLocal(t *testing.T) {
	tool := bash.New()
	raw := []byte(`{"command":"sleep 3","timeout":120000}`)
	local, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: "/srv/root", Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	settings := core.ToolSettings{BashTimeoutS: 30}
	if got, want := tool.ForegroundTimeout(remote, settings), tool.ForegroundTimeout(local, settings); got != want {
		t.Errorf("remote foreground timeout = %v, want local %v", got, want)
	}
	if got, want := tool.JobTimeout(remote, settings), tool.JobTimeout(local, settings); got != want {
		t.Errorf("remote job timeout = %v, want local %v", got, want)
	}
}

// TestRemoteTimeoutRoundTripPreservesDuration covers the timeout a client
// conveys to a remote host: fractional nanoseconds, the largest duration and
// a shorter call argument all resolve as they do locally.
func TestRemoteTimeoutRoundTripPreservesDuration(t *testing.T) {
	const fractional = 1500500000 * time.Nanosecond
	const maximum = time.Duration(math.MaxInt64)
	for _, tc := range []struct {
		name string
		tool time.Duration
		raw  string
		want time.Duration
	}{
		{"fractional milliseconds", fractional, `{"command":"true"}`, fractional},
		{"shorter call argument", fractional, `{"command":"true","timeout":1000}`, time.Second},
		{"maximum duration", maximum, `{"command":"true"}`, maximum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &bash.Tool{Timeout: tc.tool}
			host := bash.New()
			local, err := client.Prepare([]byte(tc.raw), core.PrepareEnv{WorkingDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			remote, err := host.Prepare([]byte(tc.raw), core.PrepareEnv{WorkingDir: "/srv/root", Remote: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := client.ForegroundTimeout(local, core.ToolSettings{}); got != tc.want {
				t.Errorf("local timeout = %v, want %v", got, tc.want)
			}
			settings := client.RemoteSettings(core.ToolSettings{})
			if settings.BashTimeoutNS != int64(tc.tool) {
				t.Errorf("remote settings timeout = %d, want %d", settings.BashTimeoutNS, int64(tc.tool))
			}
			if got := host.ForegroundTimeout(remote, settings); got != tc.want {
				t.Errorf("remote timeout = %v, want %v", got, tc.want)
			}
		})
	}
	session := &bash.Tool{Timeout: fractional}
	if got := session.RemoteSettings(core.ToolSettings{BashTimeoutS: 2}); got.BashTimeoutS != 2 || got.BashTimeoutNS != 0 {
		t.Errorf("session seconds timeout changed: %+v", got)
	}
	if got := session.RemoteSettings(core.ToolSettings{BashTimeoutNS: int64(2 * time.Second)}); got.BashTimeoutNS != int64(2*time.Second) {
		t.Errorf("session nanosecond timeout changed: %+v", got)
	}
}

// TestWorkspaceChildEnvAppliesPresetThenScrub covers the remote child
// environment: the preset is applied once over base, then the tool's scrub
// and editor defaults.
func TestWorkspaceChildEnvAppliesPresetThenScrub(t *testing.T) {
	tool := bash.New(bash.WithScrub(bash.Scrub{Names: []string{"POO_DROP"}}))
	env := tool.WorkspaceChildEnv([]string{"POO_WS=inherited", "POO_DROP=secret", "KEEP=1"}, map[string]string{"POO_WS": "from-preset"})
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "POO_WS=from-preset") || strings.Contains(joined, "POO_WS=inherited") {
		t.Errorf("preset did not replace the inherited variable: %v", env)
	}
	if strings.Contains(joined, "POO_DROP") || !strings.Contains(joined, "KEEP=1") {
		t.Errorf("scrub did not apply after the preset: %v", env)
	}
	if strings.Contains(joined, "GIT_EDITOR=") == false {
		t.Errorf("editor defaults did not apply: %v", env)
	}
	if got := tool.WorkspaceChildEnv(nil, nil); got == nil {
		t.Error("nil base with no preset returned nil, want a non-nil environment")
	}
}
