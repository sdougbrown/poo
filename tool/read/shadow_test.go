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

// TestShadowPrepareUsesNoLocalFS covers the remote shadow path: paths join
// the host root lexically, with no local filesystem access, home expansion
// or symlink resolution.
func TestShadowPrepareUsesNoLocalFS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	hostRoot := filepath.Join(t.TempDir(), "missing", "host-root")
	env := core.PrepareEnv{WorkingDir: hostRoot, Remote: true}
	for _, tc := range []struct{ arg, want string }{
		{`{"path":"src/main.go"}`, filepath.Join(hostRoot, "src", "main.go")},
		{`{"path":"~/note.txt"}`, filepath.Join(hostRoot, "~", "note.txt")},
	} {
		prep, err := read.New().Prepare(json.RawMessage(tc.arg), env)
		if err != nil {
			t.Fatalf("Prepare(%s) on a nonexistent client root: %v", tc.arg, err)
		}
		if got := shadowPath(t, prep); got != tc.want {
			t.Errorf("Prepare(%s) path = %q, want %q", tc.arg, got, tc.want)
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
	for _, tc := range []struct{ arg, want string }{
		{`{"path":"link.txt"}`, filepath.Join(clientRoot, "link.txt")},
		{`{"path":"escape/file.txt"}`, filepath.Join(clientRoot, "escape", "file.txt")},
	} {
		prep, err := read.New().Prepare(json.RawMessage(tc.arg), shadow)
		if err != nil {
			t.Fatalf("shadow Prepare(%s) resolved or protected the local symlink: %v", tc.arg, err)
		}
		if got := shadowPath(t, prep); got != tc.want {
			t.Errorf("shadow Prepare(%s) path = %q, want lexical %q", tc.arg, got, tc.want)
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
