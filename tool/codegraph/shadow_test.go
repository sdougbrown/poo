package codegraph_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/lsp"
	"github.com/sdougbrown/poo/tool/codegraph"
)

// shadowPath returns the prepared call's canonical path.
func shadowPath(t *testing.T, p core.Prepared) string {
	t.Helper()
	keyer, ok := p.(core.CanonicalKeyer)
	if !ok {
		t.Fatal("prepared call has no canonical key")
	}
	var key struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(keyer.CanonicalKey(), &key); err != nil {
		t.Fatalf("canonical key: %v", err)
	}
	return key.Path
}

// shadowEvidencePath returns the path in the call's evidence arguments.
func shadowEvidencePath(t *testing.T, p core.Prepared) string {
	t.Helper()
	evidencer, ok := p.(core.EvidenceArgumenter)
	if !ok {
		t.Fatal("prepared call has no evidence arguments")
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(evidencer.EvidenceArguments(), &args); err != nil {
		t.Fatalf("evidence arguments: %v", err)
	}
	return args.Path
}

func shadowGraph(t *testing.T, path string, env core.PrepareEnv) (core.Prepared, error) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"verb": "defs", "symbol": "Foo", "path": path})
	if err != nil {
		t.Fatal(err)
	}
	return codegraph.New().Prepare(raw, env)
}

// TestShadowPrepareUsesNoLocalFS covers the remote shadow path. Metadata is
// built before any local stat, with no local filesystem access, home
// expansion or symlink resolution. Errors render lexically.
func TestShadowPrepareUsesNoLocalFS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	hostRoot := filepath.Join(t.TempDir(), "missing", "host-root")
	env := core.PrepareEnv{WorkingDir: hostRoot, Remote: true}
	for _, tc := range []struct{ arg, want string }{
		{"src", filepath.Join(hostRoot, "src")},
		{"", hostRoot},
		{"~/note.txt", filepath.Join(hostRoot, "~", "note.txt")},
	} {
		prep, err := shadowGraph(t, tc.arg, env)
		if err != nil {
			t.Fatalf("Prepare(%q) on a nonexistent client root: %v", tc.arg, err)
		}
		if got := shadowPath(t, prep); got != tc.want {
			t.Errorf("Prepare(%q) path = %q, want %q", tc.arg, got, tc.want)
		}
		if got := shadowEvidencePath(t, prep); got != tc.arg {
			t.Errorf("Prepare(%q) evidence path = %q, want the given spelling", tc.arg, got)
		}
		where := tc.arg
		if where == "" {
			where = "."
		}
		if got := prep.Summary(); !strings.Contains(got, where) || strings.Contains(got, hostRoot) {
			t.Errorf("Prepare(%q) summary = %q, want the given spelling without the host root", tc.arg, got)
		}
	}

	clientRoot := t.TempDir()
	secret := filepath.Join(clientRoot, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(clientRoot, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(clientRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	shadow := core.PrepareEnv{WorkingDir: clientRoot, Remote: true, ProtectedPaths: []string{secret}, RestrictRead: true}
	for _, tc := range []struct{ arg, want string }{
		{"link", filepath.Join(clientRoot, "link")},
		{"escape/file.go", filepath.Join(clientRoot, "escape", "file.go")},
	} {
		prep, err := shadowGraph(t, tc.arg, shadow)
		if err != nil {
			t.Fatalf("shadow Prepare(%q) resolved or protected the local symlink: %v", tc.arg, err)
		}
		if got := shadowPath(t, prep); got != tc.want {
			t.Errorf("shadow Prepare(%q) path = %q, want lexical %q", tc.arg, got, tc.want)
		}
		if got := shadowEvidencePath(t, prep); got != tc.arg {
			t.Errorf("shadow Prepare(%q) evidence path = %q, want the given spelling", tc.arg, got)
		}
		if got := prep.Summary(); !strings.Contains(got, tc.arg) || strings.Contains(got, clientRoot) {
			t.Errorf("shadow Prepare(%q) summary = %q, want the given spelling without the host root", tc.arg, got)
		}
	}

	guarded := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "secret", "key.go")}}
	if _, err := shadowGraph(t, "secret/key.go", guarded); err == nil || !strings.Contains(err.Error(), "protected by configuration: secret/key.go") {
		t.Errorf("protected error = %v, want the lexical relative spelling", err)
	}
	if _, err := shadowGraph(t, ".ssh/id_rsa", core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{"~/.ssh/**"}}); err != nil {
		t.Errorf("home glob expanded on the client: %v", err)
	}
	if _, err := shadowGraph(t, "../outside", core.PrepareEnv{WorkingDir: hostRoot, Remote: true, RestrictRead: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory: ../outside") {
		t.Errorf("restrict error = %v, want the lexical relative spelling", err)
	}
}

// remoteCountingLocator reports whether a local language server was
// consulted for a remote call.
type remoteCountingLocator struct {
	calls int
}

func (l *remoteCountingLocator) SymbolAnswers(context.Context, string, string, string, string, string) ([]lsp.Answer, bool, string) {
	l.calls++
	return nil, false, "local server consulted"
}
func (l *remoteCountingLocator) Outline(context.Context, string, string, string) ([]lsp.Answer, bool, string) {
	l.calls++
	return nil, false, "local server consulted"
}
func (l *remoteCountingLocator) AnsweredExtensions() map[string]bool { return nil }

func TestACallWithRemoteEnvDoesNotLaunchALanguageServer(t *testing.T) {
	dir := t.TempDir()
	locator := &remoteCountingLocator{}
	tool := codegraph.New().WithLocator(locator)
	env := core.PrepareEnv{WorkingDir: dir, Remote: true}
	prep, err := tool.Prepare(json.RawMessage(`{"verb":"defs","symbol":"Foo"}`), env)
	if err != nil {
		t.Fatalf("shadow Prepare: %v", err)
	}
	if _, err := tool.Call(context.Background(), prep, core.ToolEnv{PrepareEnv: env}); err != nil {
		t.Fatalf("remote-env Call: %v", err)
	}
	if locator.calls != 0 {
		t.Errorf("the call consulted a local language server %d time(s), want none for remote env", locator.calls)
	}
}
