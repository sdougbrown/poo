package bash_test

import (
	"encoding/json"
	"strings"
	"testing"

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
