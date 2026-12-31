package read_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/read"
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

// TestShadowPrepareUsesNoLocalFS covers the remote shadow path: paths join
// the host root lexically, with no local filesystem access, home expansion
// or symlink resolution.
func TestShadowPrepareUsesNoLocalFS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	hostRoot := filepath.Join(t.TempDir(), "missing", "host-root")
	env := core.PrepareEnv{WorkingDir: hostRoot, Remote: true}
	for _, tc := range []struct{ arg, given, want string }{
		{`{"path":"src/main.go"}`, "src/main.go", filepath.Join(hostRoot, "src", "main.go")},
		{`{"path":"~/note.txt"}`, "~/note.txt", filepath.Join(hostRoot, "~", "note.txt")},
	} {
		prep, err := read.New().Prepare(json.RawMessage(tc.arg), env)
		if err != nil {
			t.Fatalf("Prepare(%s) on a nonexistent client root: %v", tc.arg, err)
		}
		if got := shadowPath(t, prep); got != tc.want {
			t.Errorf("Prepare(%s) path = %q, want %q", tc.arg, got, tc.want)
		}
		if got := shadowEvidencePath(t, prep); got != tc.given {
			t.Errorf("Prepare(%s) evidence path = %q, want the given spelling %q", tc.arg, got, tc.given)
		}
		if got := prep.Summary(); !strings.Contains(got, tc.given) || strings.Contains(got, hostRoot) {
			t.Errorf("Prepare(%s) summary = %q, want the given spelling without the host root", tc.arg, got)
		}
	}

	clientRoot := t.TempDir()
	secret := filepath.Join(clientRoot, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(clientRoot, "link.txt")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(clientRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	shadow := core.PrepareEnv{WorkingDir: clientRoot, Remote: true, ProtectedPaths: []string{secret}, RestrictRead: true}
	for _, tc := range []struct{ arg, given, want string }{
		{`{"path":"link.txt"}`, "link.txt", filepath.Join(clientRoot, "link.txt")},
		{`{"path":"escape/file.txt"}`, "escape/file.txt", filepath.Join(clientRoot, "escape", "file.txt")},
	} {
		prep, err := read.New().Prepare(json.RawMessage(tc.arg), shadow)
		if err != nil {
			t.Fatalf("shadow Prepare(%s) resolved or protected the local symlink: %v", tc.arg, err)
		}
		if got := shadowPath(t, prep); got != tc.want {
			t.Errorf("shadow Prepare(%s) path = %q, want lexical %q", tc.arg, got, tc.want)
		}
		if got := shadowEvidencePath(t, prep); got != tc.given {
			t.Errorf("shadow Prepare(%s) evidence path = %q, want the given spelling %q", tc.arg, got, tc.given)
		}
		if got := prep.Summary(); !strings.Contains(got, tc.given) || strings.Contains(got, clientRoot) {
			t.Errorf("shadow Prepare(%s) summary = %q, want the given spelling without the host root", tc.arg, got)
		}
	}

	guarded := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "secret", "key.txt")}}
	if _, err := read.New().Prepare(json.RawMessage(`{"path":"secret/key.txt"}`), guarded); err == nil || !strings.Contains(err.Error(), "protected by configuration: secret/key.txt") {
		t.Errorf("protected error = %v, want the given spelling", err)
	}
	if _, err := read.New().Prepare(json.RawMessage(`{"path":".ssh/id_rsa"}`), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{"~/.ssh/**"}}); err != nil {
		t.Errorf("home glob expanded on the client: %v", err)
	}
	if _, err := read.New().Prepare(json.RawMessage(`{"path":"../outside.txt"}`), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, RestrictRead: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory: ../outside.txt") {
		t.Errorf("restrict error = %v, want the given spelling", err)
	}
}
