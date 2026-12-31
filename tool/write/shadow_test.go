package write_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	writetool "github.com/sdougbrown/poo/tool/write"
)

// shadowTargets returns the prepared call's targets.
func shadowTargets(t *testing.T, p core.Prepared) []string {
	t.Helper()
	lister, ok := p.(core.TargetLister)
	if !ok {
		t.Fatal("prepared call has no targets")
	}
	return lister.Targets()
}

func shadowArg(path string) json.RawMessage {
	return json.RawMessage(`{"path":` + mustJSONString(path) + `,"content":"x\n"}`)
}

func mustJSONString(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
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
	for _, tc := range []struct{ arg, want string }{
		{"src/main.go", filepath.Join(hostRoot, "src", "main.go")},
		{"~/note.txt", filepath.Join(hostRoot, "~", "note.txt")},
	} {
		prep, err := writetool.New().Prepare(shadowArg(tc.arg), env)
		if err != nil {
			t.Fatalf("Prepare(%q) on a nonexistent client root: %v", tc.arg, err)
		}
		if got := shadowTargets(t, prep); len(got) != 1 || got[0] != tc.want {
			t.Errorf("Prepare(%q) targets = %v, want [%q]", tc.arg, got, tc.want)
		}
		if got := shadowEvidencePath(t, prep); got != tc.arg {
			t.Errorf("Prepare(%q) evidence path = %q, want the given spelling", tc.arg, got)
		}
		if got := prep.Summary(); !strings.Contains(got, tc.arg) || strings.Contains(got, hostRoot) {
			t.Errorf("Prepare(%q) summary = %q, want the given spelling without the host root", tc.arg, got)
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
	shadow := core.PrepareEnv{WorkingDir: clientRoot, Remote: true, ProtectedPaths: []string{secret}, RestrictWrite: true}
	for _, tc := range []struct{ arg, want string }{
		{"link.txt", filepath.Join(clientRoot, "link.txt")},
		{"escape/file.txt", filepath.Join(clientRoot, "escape", "file.txt")},
	} {
		prep, err := writetool.New().Prepare(shadowArg(tc.arg), shadow)
		if err != nil {
			t.Fatalf("shadow Prepare(%q) resolved or protected the local symlink: %v", tc.arg, err)
		}
		if got := shadowTargets(t, prep); len(got) != 1 || got[0] != tc.want {
			t.Errorf("shadow Prepare(%q) targets = %v, want [%q]", tc.arg, got, tc.want)
		}
		if got := shadowEvidencePath(t, prep); got != tc.arg {
			t.Errorf("shadow Prepare(%q) evidence path = %q, want the given spelling", tc.arg, got)
		}
		if got := prep.Summary(); !strings.Contains(got, tc.arg) || strings.Contains(got, clientRoot) {
			t.Errorf("shadow Prepare(%q) summary = %q, want the given spelling without the host root", tc.arg, got)
		}
	}

	guarded := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "secret", "key.txt")}}
	if _, err := writetool.New().Prepare(shadowArg("secret/key.txt"), guarded); err == nil || !strings.Contains(err.Error(), "protected by configuration: secret/key.txt") {
		t.Errorf("protected error = %v, want the given spelling", err)
	}
	if _, err := writetool.New().Prepare(shadowArg(".ssh/id_rsa"), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{"~/.ssh/**"}}); err != nil {
		t.Errorf("home glob expanded on the client: %v", err)
	}
	if _, err := writetool.New().Prepare(shadowArg("../outside.txt"), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, RestrictWrite: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory: ../outside.txt") {
		t.Errorf("restrict error = %v, want the given spelling", err)
	}
}
