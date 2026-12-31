package perm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestIsOutsideDirLexical covers the remote workspace boundary: paths
// compare lexically, with no home expansion or symlink resolution, while
// the local helper keeps resolving both.
func TestIsOutsideDirLexical(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{"relative inside", "notes.txt", false},
		{"relative nested", "sub/notes.txt", false},
		{"relative escape", "../outside.txt", true},
		{"absolute outside", filepath.Join(filepath.Dir(dir), "outside.txt"), true},
		{"symlink spelling stays inside", "link/secret.txt", false},
		{"tilde stays literal", "~/note.txt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := isOutsideDirLexical(tc.path, dir)
			if err != nil {
				t.Fatalf("isOutsideDirLexical(%q, %q): %v", tc.path, dir, err)
			}
			if got != tc.want {
				t.Errorf("isOutsideDirLexical(%q, %q) = %v, want %v", tc.path, dir, got, tc.want)
			}
		})
	}

	if outside, err := isOutsideDir("link/secret.txt", dir); err != nil || !outside {
		t.Errorf("local isOutsideDir through a symlink = %v, %v; want outside", outside, err)
	}
	if outside, err := isOutsideDir("~/note.txt", dir); err != nil || !outside {
		t.Errorf("local isOutsideDir for ~ = %v, %v; want outside", outside, err)
	}
}

// TestAsksOutsideUsesLexicalForRemoteCall covers the remote call boundary:
// a remote ToolCallInfo judges its paths lexically against the host root and
// asks with that root as the working directory.
func TestAsksOutsideUsesLexicalForRemoteCall(t *testing.T) {
	p, err := New(Options{
		AskOutside: map[string]string{"read": "path"},
		WorkingDir: "/local/opening",
	})
	if err != nil {
		t.Fatal(err)
	}
	root := "/srv/remote/root"
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{"relative inside", "src/main.go", false},
		{"tilde stays literal", "~/note.txt", false},
		{"relative escape", "../outside.txt", true},
		{"absolute escape", "/srv/remote/elsewhere.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"path": tc.path})
			info := core.ToolCallInfo{
				Spec:       core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
				Arguments:  raw,
				WorkingDir: root,
				Remote:     true,
			}
			if got := p.workingDirOf(info); got != root {
				t.Errorf("workingDirOf = %q, want %q", got, root)
			}
			if got := p.asksOutside(info); got != tc.want {
				t.Errorf("asksOutside(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}
