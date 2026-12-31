package fileio_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/safety/protect"
)

// TestResolveForRemoteSkipsLocalSymlinks covers the shadow-workspace resolve.
// A remote path joins the host root lexically without touching the local
// filesystem, expanding the client home or following a local symlink. Local
// resolution is unchanged.
func TestResolveForRemoteSkipsLocalSymlinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	root := filepath.Join(t.TempDir(), "missing", "host-root")
	env := core.PrepareEnv{WorkingDir: root, Remote: true}
	got, err := fileio.ResolveFor(env, "link/file.txt")
	if err != nil {
		t.Fatalf("ResolveFor: %v", err)
	}
	if want := filepath.Join(root, "link", "file.txt"); got != want {
		t.Errorf("remote ResolveFor = %q, want %q", got, want)
	}
	if got, err := fileio.ResolveFor(env, "~/note.txt"); err != nil || got != filepath.Join(root, "~", "note.txt") {
		t.Errorf("remote ResolveFor(~) = %q, %v; want the literal tilde under the host root", got, err)
	}
	if got, err := fileio.ResolveFor(env, filepath.Join(dir, ".", "link", "..", "a")); err != nil || got != filepath.Join(dir, "a") {
		t.Errorf("remote ResolveFor absolute = %q, %v; want the cleaned absolute path", got, err)
	}
	if _, err := fileio.ResolveFor(core.PrepareEnv{WorkingDir: "relative/root", Remote: true}, "a"); err == nil {
		t.Error("ResolveFor accepted a relative remote working directory")
	}
	if _, err := fileio.ResolveFor(core.PrepareEnv{Remote: true}, "a"); err == nil {
		t.Error("ResolveFor accepted an empty remote working directory")
	}

	// Local resolution still expands the home directory and joins relative
	// paths to the working directory.
	if got, err := fileio.ResolveFor(core.PrepareEnv{WorkingDir: dir}, "~/note.txt"); err != nil || got != filepath.Join(home, "note.txt") {
		t.Errorf("local ResolveFor(~) = %q, %v; want the expanded home path", got, err)
	}
	if got, err := fileio.ResolveFor(core.PrepareEnv{WorkingDir: dir}, "a/b"); err != nil || got != filepath.Join(dir, "a", "b") {
		t.Errorf("local ResolveFor = %q, %v; want the working-directory join", got, err)
	}
	// The local check still resolves through the symlink to its target.
	if _, protected, err := protect.Check([]string{filepath.Join(outside, "file.txt")}, filepath.Join(dir, "link", "file.txt")); err != nil || !protected {
		t.Errorf("local Check = %v, %v; want the symlink target protected", protected, err)
	}
}

// TestReachableRemoteIsLexical covers the remote reachability rule: paths
// compare lexically against the working directory and read roots, while a
// local environment still resolves symlinks.
func TestReachableRemoteIsLexical(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	remote := core.PrepareEnv{WorkingDir: dir, Remote: true, RestrictRead: true}
	got, err := fileio.ResolveFor(remote, "link/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !fileio.Reachable(remote, got) || !fileio.WorkingDirReachable(remote, got) {
		t.Errorf("remote reachability refused the lexically inside path %q", got)
	}
	if fileio.WorkingDirReachable(remote, filepath.Join(filepath.Dir(dir), "outside.txt")) {
		t.Error("remote WorkingDirReachable accepted a sibling path")
	}
	if !fileio.Reachable(core.PrepareEnv{WorkingDir: filepath.Join(dir, "other"), Remote: true, ReadRoots: []string{dir}}, got) {
		t.Error("remote Reachable refused a path under a lexical read root")
	}
	// A local environment still resolves the symlink target outside dir.
	local := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}
	resolved, _, err := protect.Check(nil, got)
	if err != nil {
		t.Fatal(err)
	}
	if fileio.Reachable(local, resolved) {
		t.Errorf("local Reachable(%q) = true, want the symlink target outside", resolved)
	}
}
