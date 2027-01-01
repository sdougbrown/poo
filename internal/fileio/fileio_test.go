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

	// The symlink lives under the selected remote root, and the call
	// reaches it through an unclean absolute path. Neither the symlink
	// nor the dot segments may be resolved against the client filesystem.
	env := core.PrepareEnv{WorkingDir: dir, Remote: true}
	got, err := fileio.ResolveFor(env, "link/file.txt")
	if err != nil {
		t.Fatalf("ResolveFor: %v", err)
	}
	if want := filepath.Join(dir, "link", "file.txt"); got != want {
		t.Errorf("remote ResolveFor = %q, want %q", got, want)
	}
	if got, err := fileio.ResolveFor(env, "~/note.txt"); err != nil || got != filepath.Join(dir, "~", "note.txt") {
		t.Errorf("remote ResolveFor(~) = %q, %v; want the literal tilde under the host root", got, err)
	}
	unclean := dir + string(filepath.Separator) + "." + string(filepath.Separator) + "link" +
		string(filepath.Separator) + ".." + string(filepath.Separator) + "a.txt"
	if want := filepath.Join(dir, "a.txt"); unclean == want {
		t.Fatalf("test input %q is already clean, want an unclean absolute path", unclean)
	}
	if got, err := fileio.ResolveFor(env, unclean); err != nil || got != filepath.Join(dir, "a.txt") {
		t.Errorf("remote ResolveFor absolute = %q, %v; want the lexically cleaned absolute path", got, err)
	}
	missing := filepath.Join(t.TempDir(), "missing", "host-root")
	if got, err := fileio.ResolveFor(core.PrepareEnv{WorkingDir: missing, Remote: true}, "link/file.txt"); err != nil || got != filepath.Join(missing, "link", "file.txt") {
		t.Errorf("remote ResolveFor on a missing root = %q, %v; want %q", got, err, filepath.Join(missing, "link", "file.txt"))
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

// TestLexicalBoundaryIsOptIn covers the host's dual-containment switch.
// Without it, a resolved-inside path stays reachable by its spelling as
// before. With it, a spelling outside the working directory is refused
// even when its resolved target is inside.
func TestLexicalBoundaryIsOptIn(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "inside.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "inside.txt"), filepath.Join(outside, "into")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	spelling := filepath.Join(outside, "into")
	resolved, _, err := protect.Check(nil, spelling)
	if err != nil {
		t.Fatal(err)
	}
	local := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}
	if !fileio.Reachable(local, resolved) || !fileio.ReachableSpelling(local, spelling) || !fileio.WorkingDirSpellingReachable(local, spelling) {
		t.Error("local environment refused a resolved-inside path without a lexical boundary")
	}
	host := local
	host.LexicalBoundary = true
	if !fileio.Reachable(host, resolved) {
		t.Error("host boundary refused the resolved-inside target")
	}
	if fileio.ReachableSpelling(host, spelling) || fileio.WorkingDirSpellingReachable(host, spelling) {
		t.Errorf("host lexical boundary accepted outside spelling %q", spelling)
	}
	inside := filepath.Join(dir, "inside.txt")
	if !fileio.ReachableSpelling(host, inside) || !fileio.WorkingDirSpellingReachable(host, inside) {
		t.Error("host lexical boundary refused an inside spelling")
	}
}

// TestReachableRemoteIgnoresNonAbsoluteReadRoots covers remote read roots:
// only an absolute root can grant reachability. A relative, empty or
// home-prefixed root has no remote meaning and must not acquire the
// client's working directory.
func TestReachableRemoteIgnoresNonAbsoluteReadRoots(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	hostRoot := filepath.Join(t.TempDir(), "missing", "host-root")
	shared := t.TempDir()
	abs := filepath.Join(shared, "a.txt")
	for _, root := range []string{"", ".", "sub", "~/share"} {
		env := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ReadRoots: []string{root}}
		if fileio.Reachable(env, abs) {
			t.Errorf("remote Reachable accepted %q under non-absolute read root %q", abs, root)
		}
		clientPath := filepath.Join(wd, root, "a.txt")
		if fileio.Reachable(env, clientPath) {
			t.Errorf("remote Reachable matched client working-directory path %q via non-absolute read root %q", clientPath, root)
		}
	}

	valid := core.PrepareEnv{WorkingDir: hostRoot, Remote: true, ReadRoots: []string{shared}}
	if !fileio.Reachable(valid, abs) {
		t.Error("remote Reachable refused a path under an absolute read root")
	}
	if fileio.Reachable(valid, filepath.Join(t.TempDir(), "outside.txt")) {
		t.Error("remote Reachable accepted a path outside the absolute read root")
	}
	if fileio.WorkingDirReachable(core.PrepareEnv{WorkingDir: ".", Remote: true}, filepath.Join(wd, "a.txt")) {
		t.Error("remote WorkingDirReachable matched a relative working directory against the client CWD")
	}
}
