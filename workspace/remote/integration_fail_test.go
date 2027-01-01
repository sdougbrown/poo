package remote_test

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

func closedTCPAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "tcp://" + addr
}

func TestDefaultRemoteWorkspaceUnreachableFailsEveryCall(t *testing.T) {
	local := t.TempDir()
	writeTestFile(t, filepath.Join(local, "marker"), "LOCAL-POISON-SENTINEL")
	addr := closedTCPAddress(t)
	ws := &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: addr, CredentialEnv: "WS_TOKEN"},
		},
		Default: "api",
	}
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "read", map[string]any{"path": "marker"}),
		integrationCall("c2", "write", map[string]any{"path": "created.txt", "content": "created"}),
		integrationCall("c3", "edit", map[string]any{"path": "marker", "old": "LOCAL-POISON-SENTINEL", "new": "changed"}),
		integrationCall("c4", "grep", map[string]any{"pattern": "LOCAL"}),
		integrationCall("c5", "patch", map[string]any{"patch": "*** Begin Patch\n*** Add File: patched.txt\n+new\n"}),
		integrationCall("c6", "codegraph", map[string]any{"verb": "defs", "path": "."}),
		integrationCall("c7", "bash", map[string]any{"command": "echo hi"}),
	)...)
	sink := pootest.NewSink()
	d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
	s := startIntegrationSession(t, integrationOptions(t, tr, sink, local, ws, d.Dial))
	runIntegrationSession(t, s, "default remote down")

	for _, tool := range remoteToolOrder {
		got := integrationResults(sink, tool)
		if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, `remote workspace "api"`) || !strings.Contains(got[0].Text, "unreachable") {
			t.Errorf("%s result = %+v, want a workspace-named unreachable error", tool, got)
		}
	}
	if got := readTestFile(t, filepath.Join(local, "marker")); got != "LOCAL-POISON-SENTINEL" {
		t.Errorf("local marker = %q, want the local tree untouched", got)
	}
	for _, name := range []string{"created.txt", "patched.txt"} {
		if _, err := os.Stat(filepath.Join(local, name)); !os.IsNotExist(err) {
			t.Errorf("local %s was created (err %v)", name, err)
		}
	}
}
