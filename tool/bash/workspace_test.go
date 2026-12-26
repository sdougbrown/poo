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
