package poo

import (
	"os"
	"path/filepath"
	"testing"
)

// repoAt creates a directory that holds a .git entry and returns it.
//
// The entry's kind is the test's point, not git's: the walk reads a
// directory as a checkout and a file as a linked worktree, and it asks
// nothing else of the entry.
func repoAt(t *testing.T, dir string, linked bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, ".git")
	if linked {
		if err := os.WriteFile(entry, []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if err := os.Mkdir(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRootWalksUpToTheRepositoryThatHoldsAPath covers the walk: a path
// inside a checkout names the checkout, and the .git entry's kind says
// whether it is a linked worktree.
func TestRootWalksUpToTheRepositoryThatHoldsAPath(t *testing.T) {
	root := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, linked := repositoryRootOf(filepath.Join(nested, "file.go")); got != root || linked {
		t.Errorf("a path in a checkout resolved to %q linked=%v, want %q linked=false", got, linked, root)
	}

	worktree := repoAt(t, filepath.Join(t.TempDir(), "wt", "feature"), true)
	if got, linked := repositoryRootOf(filepath.Join(worktree, "file.go")); got != worktree || !linked {
		t.Errorf("a path in a worktree resolved to %q linked=%v, want %q linked=true", got, linked, worktree)
	}
}

// TestRootNamesNoRepositoryOutsideOne covers the filter that keeps a
// session's writes to a scratch directory out of the focus: a path with
// no .git above it names no root at all.
func TestRootNamesNoRepositoryOutsideOne(t *testing.T) {
	scratch := t.TempDir()
	if got, _ := repositoryRootOf(filepath.Join(scratch, "shot.png")); got != "" {
		t.Errorf("a path outside any repository resolved to %q, want no root", got)
	}
}

// TestRootResolvesFromAPathThatDoesNotExistYet covers a call that
// creates a file: the walk starts from the nearest directory that is
// there, which is the tree the call creates the file in.
func TestRootResolvesFromAPathThatDoesNotExistYet(t *testing.T) {
	root := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	missing := filepath.Join(root, "new", "deeper", "file.go")
	if got, _ := repositoryRootOf(missing); got != root {
		t.Errorf("a path that does not exist yet resolved to %q, want %q", got, root)
	}
}

// TestFocusNeedsTwoTouchesAndStaysPut covers the derivation's shape: one
// touch of a root outside the session's own is not a move, the second is,
// and the focus does not retreat when the work moves back.
func TestFocusNeedsTwoTouchesAndStaysPut(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	worktree := repoAt(t, filepath.Join(t.TempDir(), "wt", "feature"), true)
	tracker := newFocusTracker()
	file := filepath.Join(worktree, "a.go")

	if _, moved := tracker.touch(file, own); moved {
		t.Fatal("one touch moved the focus")
	}
	focus, moved := tracker.touch(file, own)
	if !moved || focus.Root != worktree || !focus.Linked {
		t.Fatalf("the second touch moved the focus to %+v moved=%v, want %q linked", focus, moved, worktree)
	}
	if _, moved := tracker.touch(filepath.Join(own, "a.go"), own); moved {
		t.Error("a touch of the session's own root moved the focus")
	}
	if got := tracker.focusOf(); got.Root != worktree {
		t.Errorf("the focus retreated to %q, want it to stay at %q", got.Root, worktree)
	}
}

// TestFocusIgnoresAPathOutsideAnyRepository covers the scratch case: a
// session that writes to /tmp never names a root, so /tmp never competes.
func TestFocusIgnoresAPathOutsideAnyRepository(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	scratch := t.TempDir()
	tracker := newFocusTracker()
	for i := 0; i < 5; i++ {
		if _, moved := tracker.touch(filepath.Join(scratch, "shot.png"), own); moved {
			t.Fatal("a directory outside any repository moved the focus")
		}
	}
	if roots, _ := tracker.contenders(); len(roots) != 0 {
		t.Errorf("the derivation kept the roots %v, want none", roots)
	}
}

// TestFocusDoesNotMoveWhilePinned covers the pin: a person's choice, and
// the decision model's, outrank every later touch.
func TestFocusDoesNotMoveWhilePinned(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	pinned := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	other := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	tracker := newFocusTracker()
	tracker.setPin(pinned, true)

	for i := 0; i < 3; i++ {
		if _, moved := tracker.touch(filepath.Join(other, "a.go"), own); moved {
			t.Fatal("a touch moved a pinned focus")
		}
	}
	if got := tracker.focusOf(); got.Root != pinned {
		t.Errorf("the focus moved to %q while pinned at %q", got.Root, pinned)
	}

	tracker.clearPin()
	for i := 0; i < 2; i++ {
		tracker.touch(filepath.Join(other, "a.go"), own)
	}
	if got := tracker.focusOf(); got.Root != other {
		t.Errorf("after the pin cleared the focus is %q, want the touched root %q", got.Root, other)
	}
}

// TestFocusKeepsTheFirstRootToReachTheThreshold covers the derivation's
// deterministic half: the first root worked in twice takes the focus, and
// a second established root does not take it back. The contest is
// reported, so the decision model is asked about it rather than the
// focus flapping between the two.
func TestFocusKeepsTheFirstRootToReachTheThreshold(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	first := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	second := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	tracker := newFocusTracker()
	for i := 0; i < 2; i++ {
		tracker.touch(filepath.Join(first, "a.go"), own)
	}
	if got := tracker.focusOf(); got.Root != first {
		t.Fatalf("the first root to reach the threshold is the focus %q, want %q", got.Root, first)
	}
	tracker.mu.Lock()
	contested := tracker.contestedLocked(first)
	tracker.mu.Unlock()
	if contested {
		t.Fatal("the only root at the threshold reported a contest")
	}

	for i := 0; i < 3; i++ {
		if _, moved := tracker.touch(filepath.Join(second, "a.go"), own); moved {
			t.Fatal("a second established root took a focus the first one holds")
		}
	}
	if got := tracker.focusOf(); got.Root != first {
		t.Errorf("the focus moved to %q, want it left at %q", got.Root, first)
	}
	tracker.mu.Lock()
	contested = tracker.contestedLocked(first)
	tracker.mu.Unlock()
	if !contested {
		t.Error("two established roots did not report a contest for the decision model")
	}
}
