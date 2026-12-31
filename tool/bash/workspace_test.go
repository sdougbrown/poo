package bash_test

import (
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
	"testing"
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
