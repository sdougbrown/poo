package grep_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/grep"
)

// shadowRoot returns the prepared call's canonical search root.
func shadowRoot(t *testing.T, p core.Prepared) string {
	t.Helper()
	keyer, ok := p.(core.CanonicalKeyer)
	if !ok {
		t.Fatal("prepared call has no canonical key")
	}
	var key struct {
		Root string `json:"root"`
	}
	if err := json.Unmarshal(keyer.CanonicalKey(), &key); err != nil {
		t.Fatalf("canonical key: %v", err)
	}
	return key.Root
}

// shadowEvidenceRoot returns the search root in the call's evidence arguments.
func shadowEvidenceRoot(t *testing.T, p core.Prepared) string {
	t.Helper()
	evidencer, ok := p.(core.EvidenceArgumenter)
	if !ok {
		t.Fatal("prepared call has no evidence arguments")
	}
	var args struct {
		Root string `json:"root"`
	}
	if err := json.Unmarshal(evidencer.EvidenceArguments(), &args); err != nil {
		t.Fatalf("evidence arguments: %v", err)
	}
	return args.Root
}

func shadowGrep(t *testing.T, path string, env core.PrepareEnv) (core.Prepared, error) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"pattern": "needle", "path": path})
	if err != nil {
		t.Fatal(err)
	}
	return grep.New().Prepare(raw, env)
}

// TestShadowPrepareUsesNoLocalFS covers the remote shadow path. The search
// root joins the host root lexically, with no local filesystem access, home
// expansion or symlink resolution. It keeps its root spelling.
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
		prep, err := shadowGrep(t, tc.arg, env)
		if err != nil {
			t.Fatalf("Prepare(%q) on a nonexistent client root: %v", tc.arg, err)
		}
		if got := shadowRoot(t, prep); got != tc.want {
			t.Errorf("Prepare(%q) root = %q, want %q", tc.arg, got, tc.want)
		}
		if got := shadowEvidenceRoot(t, prep); got != tc.want {
			t.Errorf("Prepare(%q) evidence root = %q, want %q", tc.arg, got, tc.want)
		}
		if !strings.Contains(prep.Summary(), tc.want) {
			t.Errorf("Prepare(%q) summary = %q, want the root spelling %q", tc.arg, prep.Summary(), tc.want)
		}
	}

	clientRoot := t.TempDir()
	secret := filepath.Join(clientRoot, "secret.txt")
	if err := os.WriteFile(secret, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(clientRoot, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(clientRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	shadow := core.PrepareEnv{WorkingDir: clientRoot, Remote: true, RestrictGrep: true}
	for _, tc := range []struct{ arg, want string }{
		{"link", filepath.Join(clientRoot, "link")},
		{"escape/file.txt", filepath.Join(clientRoot, "escape", "file.txt")},
	} {
		prep, err := shadowGrep(t, tc.arg, shadow)
		if err != nil {
			t.Fatalf("shadow Prepare(%q) resolved the local symlink: %v", tc.arg, err)
		}
		if got := shadowRoot(t, prep); got != tc.want {
			t.Errorf("shadow Prepare(%q) root = %q, want lexical %q", tc.arg, got, tc.want)
		}
		if got := shadowEvidenceRoot(t, prep); got != tc.want {
			t.Errorf("shadow Prepare(%q) evidence root = %q, want lexical %q", tc.arg, got, tc.want)
		}
		if !strings.Contains(prep.Summary(), tc.want) {
			t.Errorf("shadow Prepare(%q) summary = %q, want the lexical root %q", tc.arg, prep.Summary(), tc.want)
		}
	}

	restricted := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, RestrictGrep: true}
	if _, err := shadowGrep(t, "../outside.txt", restricted); err == nil || !strings.Contains(err.Error(), "outside the working directory: ../outside.txt") {
		t.Errorf("restrict error = %v, want the given spelling", err)
	}

	// A protected search root is refused lexically, whether the call names
	// it explicitly or takes the default working directory.
	for _, tc := range []struct {
		name, path string
		env        core.PrepareEnv
		want       string
	}{
		{"explicit relative", "secret", core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "secret", "**")}}, "protected by configuration: secret"},
		{"explicit absolute", filepath.Join(hostRoot, "secret"), core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "secret", "**")}}, "protected by configuration: secret"},
		{"default root", "", core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{hostRoot}}, "protected by configuration: ."},
	} {
		if _, err := shadowGrep(t, tc.path, tc.env); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s protected root error = %v, want %q", tc.name, err, tc.want)
		}
	}
	malformed := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ProtectedPaths: []string{filepath.Join(hostRoot, "[a-")}}
	if _, err := shadowGrep(t, "src", malformed); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Errorf("malformed protected glob error = %v, want the compile error", err)
	}
}
