package core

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

// writeInto records one call writing into path, the way noteFocus does:
// the path is resolved to its repository root first, and a path outside any
// repository counts for nothing.
func writeInto(tracker *focusTracker, path, own string) (*Focus, bool) {
	root := tracker.rootOf(path)
	focus := tracker.touch(root, own)
	return focus, focus != nil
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

	if _, moved := writeInto(tracker, file, own); moved {
		t.Fatal("one touch moved the focus")
	}
	focus, moved := writeInto(tracker, file, own)
	if !moved || focus.Root != worktree || !focus.Linked {
		t.Fatalf("the second touch moved the focus to %+v moved=%v, want %q linked", focus, moved, worktree)
	}
	if _, moved := writeInto(tracker, filepath.Join(own, "a.go"), own); moved {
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
		if _, moved := writeInto(tracker, filepath.Join(scratch, "shot.png"), own); moved {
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
		if _, moved := writeInto(tracker, filepath.Join(other, "a.go"), own); moved {
			t.Fatal("a touch moved a pinned focus")
		}
	}
	if got := tracker.focusOf(); got.Root != pinned {
		t.Errorf("the focus moved to %q while pinned at %q", got.Root, pinned)
	}

	tracker.clearPin()
	for i := 0; i < 2; i++ {
		writeInto(tracker, filepath.Join(other, "a.go"), own)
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
		writeInto(tracker, filepath.Join(first, "a.go"), own)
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
		if _, moved := writeInto(tracker, filepath.Join(second, "a.go"), own); moved {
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

// TestOneCallCountsOncePerRepository covers the per-call count through the
// path production takes: one prepared call naming three files in one
// repository is one touch of it, not three. Counting each path would let one
// patch outvote a session that had worked elsewhere twice.
func TestOneCallCountsOncePerRepository(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	worktree := repoAt(t, filepath.Join(t.TempDir(), "wt", "feature"), true)
	paths := []string{"a.go", "b.go", "c.go"}
	for _, name := range paths {
		if err := os.WriteFile(filepath.Join(worktree, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plan := callPlan{prepared: targetsOf{abs: []string{
		filepath.Join(worktree, "a.go"),
		filepath.Join(worktree, "b.go"),
		filepath.Join(worktree, "c.go"),
	}}}
	s := &Session{focus: newFocusTracker(), opts: Options{WorkingDir: own}}
	// A live owner: a sealed one owns no focus, so it publishes nothing.
	s.noteFocus(&callOwner{}, plan)

	roots := s.FocusRoots()
	if len(roots) != 1 || roots[0] != worktree {
		t.Fatalf("the call named the roots %v, want the one repository it wrote in", roots)
	}
	// The count itself is what a missing dedup would inflate, and
	// FocusRoots only lists the roots. The touch count is the tracker's.
	s.focus.mu.Lock()
	touches := s.focus.touches[worktree]
	s.focus.mu.Unlock()
	if touches != 1 {
		t.Errorf("one call of %d files counted %d touches of the repository, want 1", len(paths), touches)
	}
	if focus := s.CurrentFocus(); focus.Root != "" {
		t.Errorf("one call moved the focus to %q, want the second touch to move it", focus.Root)
	}
}

// targetsOf is a prepared call that names the paths it writes.
type targetsOf struct{ abs []string }

func (t targetsOf) Summary() string   { return "test call" }
func (t targetsOf) Targets() []string { return t.abs }

// TestASessionOpenedInASubdirectoryKnowsItsOwnRoot covers the opening
// directory: a session opened in a subdirectory of a checkout works in that
// checkout, so a write there is not a move to another repository.
func TestASessionOpenedInASubdirectoryKnowsItsOwnRoot(t *testing.T) {
	checkout := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	sub := filepath.Join(checkout, "pkg", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	tracker := newFocusTracker()
	own := tracker.ownRoot(sub)
	if own != checkout {
		t.Fatalf("a session opened in %s names its own root as %q, want the checkout %q", sub, own, checkout)
	}
	for i := 0; i < 3; i++ {
		if _, moved := writeInto(tracker, filepath.Join(sub, "a.go"), own); moved {
			t.Error("a write inside the session's own checkout moved the focus")
		}
	}
}

// TestTheDecisionModelNeverOverridesAPersonsPin covers who outranks whom:
// the model settles only what the arithmetic could not, and a person's pin
// or a person's clear wins over an answer in flight.
func TestTheDecisionModelNeverOverridesAPersonsPin(t *testing.T) {
	first := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	second := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	tracker := newFocusTracker()

	// A person pins one root. The answer asked about an earlier state, and
	// the generation it carries no longer holds.
	generation, _ := tracker.claimQuestion(nil)
	tracker.releaseQuestion(false)
	tracker.setPin(first, true)
	if tracker.applyModelLocked(Focus{Root: second, Linked: true}, generation) {
		t.Error("the model took a person's pin")
	}
	if got := tracker.focusOf(); got.Root != first {
		t.Errorf("the focus is %q, want the person's pin %q", got.Root, first)
	}

	// A person clears it. An answer asked about the pinned state must not
	// put a focus back.
	generation, _ = tracker.claimQuestion(nil)
	tracker.releaseQuestion(false)
	tracker.clearPin()
	if tracker.applyModelLocked(Focus{Root: second, Linked: true}, generation) {
		t.Error("a model answer put a focus back after a person cleared it")
	}
	if got := tracker.focusOf(); got.Root != "" {
		t.Errorf("the focus is %q, want it cleared", got.Root)
	}

	// With no person involved, the generation holds and the model's answer
	// is the focus.
	generation, _ = tracker.claimQuestion(nil)
	if !tracker.applyModelLocked(Focus{Root: second, Linked: true}, generation) {
		t.Error("the model's answer was not applied")
	}
	if got := tracker.focusOf(); got.Root != second {
		t.Errorf("the focus is %q, want the model's answer %q", got.Root, second)
	}
}

// TestClearingAPinRestoresTheDeterministicFocus covers /cd -: clearing a
// pin leaves the footer on the root the arithmetic alone names, rather than
// blank while a contest no root can win suppresses the model.
func TestClearingAPinRestoresTheDeterministicFocus(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	only := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	tracker := newFocusTracker()
	for i := 0; i < focusThreshold; i++ {
		writeInto(tracker, filepath.Join(only, "a.go"), own)
	}
	if got := tracker.focusOf(); got.Root != only {
		t.Fatalf("the derivation is %q, want %q", got.Root, only)
	}

	// A person pins the session's own root, then clears it: the derivation's
	// answer comes back.
	tracker.setPin(own, false)
	tracker.clearPin()
	if got := tracker.focusOf(); got.Root != only {
		t.Errorf("after clearing the pin the focus is %q, want the derivation's %q", got.Root, only)
	}

	// With two established roots the derivation falls back to the one that
	// reached the threshold first, not to a blank row.
	second := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	for i := 0; i < focusThreshold; i++ {
		writeInto(tracker, filepath.Join(second, "a.go"), own)
	}
	tracker.setPin(second, true)
	tracker.clearPin()
	if got := tracker.focusOf(); got.Root != only {
		t.Errorf("after clearing a pin over two established roots the focus is %q, want the first %q", got.Root, only)
	}
}

// TestTheFallbackIsFirstToTheThresholdNotMostTouched covers the root the
// fallback names: a later root touched more often does not displace the one
// that reached the threshold first.
func TestTheFallbackIsFirstToTheThresholdNotMostTouched(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	first := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	later := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	tracker := newFocusTracker()
	for i := 0; i < focusThreshold; i++ {
		writeInto(tracker, filepath.Join(first, "a.go"), own)
	}
	for i := 0; i < 5; i++ {
		writeInto(tracker, filepath.Join(later, "a.go"), own)
	}
	// The focus stays on the first root, since it was already held.
	if got := tracker.focusOf(); got.Root != first {
		t.Fatalf("the focus is %q, want the first root %q", got.Root, first)
	}
	// Clearing restores the first-to-threshold, not the busier root.
	tracker.setPin(later, true)
	tracker.clearPin()
	if got := tracker.focusOf(); got.Root != first {
		t.Errorf("the fallback is %q, want the first root %q rather than the busier one", got.Root, first)
	}
}

// TestANestedWorktreeAndItsParentResolveApart covers the walk in both
// directions: a worktree under a checkout is its own root, and a file beside
// it belongs to the checkout, whichever is asked for first.
//
// The order matters because the answer is the nearest .git, and a walk that
// started from the caller's parent rather than the path would answer a file
// from its directory's own resolution — the worktree answering for its
// parent, or a file beside it landing inside the worktree.
func TestANestedWorktreeAndItsParentResolveApart(t *testing.T) {
	parent := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	worktree := repoAt(t, filepath.Join(parent, "wt"), true)
	file := filepath.Join(parent, "a.go")

	// The worktree is resolved first, then a file beside it.
	tracker := newFocusTracker()
	if got := tracker.rootOf(worktree); got != worktree {
		t.Fatalf("the worktree resolved to %q, want %q", got, worktree)
	}
	if got := tracker.rootOf(file); got != parent {
		t.Errorf("a file beside the worktree resolved to %q, want its checkout %q", got, parent)
	}

	// And the other order, so neither direction is a one-off.
	reverse := newFocusTracker()
	if got := reverse.rootOf(file); got != parent {
		t.Fatalf("the file resolved to %q, want %q", got, parent)
	}
	if got := reverse.rootOf(worktree); got != worktree {
		t.Errorf("the worktree resolved to %q after the file, want %q", got, worktree)
	}
}

// TestASealedRunCountsNoFocus covers the cancelled call: a run that settled
// while the filesystem walk ran owns no focus, so the tracker is not touched
// and the finalization's row is not overwritten.
func TestASealedRunCountsNoFocus(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "checkout"), false)
	worktree := repoAt(t, filepath.Join(t.TempDir(), "wt", "feature"), true)
	s := &Session{focus: newFocusTracker(), opts: Options{WorkingDir: own}}
	sealed := &callOwner{sealed: true}
	s.noteFocus(sealed, callPlan{prepared: targetsOf{abs: []string{filepath.Join(worktree, "a.go")}}})

	if roots := s.FocusRoots(); len(roots) != 0 {
		t.Errorf("a sealed run's call counted the roots %v, want none", roots)
	}
	if focus := s.CurrentFocus(); focus.Root != "" {
		t.Errorf("a sealed run's call moved the focus to %q", focus.Root)
	}
}

// TestARepositoryCreatedLaterIsFound covers the negative cache: a directory
// that held no repository is walked again, so a `git init` or a worktree
// added at a path the session had already written to is seen.
func TestARepositoryCreatedLaterIsFound(t *testing.T) {
	dir := t.TempDir()
	tracker := newFocusTracker()
	if got := tracker.rootOf(filepath.Join(dir, "a.go")); got != "" {
		t.Fatalf("a plain directory resolved to %q, want no root", got)
	}
	repoAt(t, dir, false)
	if got := tracker.rootOf(filepath.Join(dir, "a.go")); got != dir {
		t.Errorf("after the repository appeared the path resolved to %q, want %q", got, dir)
	}
}

// TestASecondRootNeverTakesAHeldFocus covers stickiness past the threshold:
// once a root holds the focus, a later root reaching the threshold does not
// displace it, which is the flap the threshold exists to stop.
func TestASecondRootNeverTakesAHeldFocus(t *testing.T) {
	own := repoAt(t, filepath.Join(t.TempDir(), "own"), false)
	first := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	later := repoAt(t, filepath.Join(t.TempDir(), "wt", "two"), true)
	tracker := newFocusTracker()
	for i := 0; i < focusThreshold; i++ {
		writeInto(tracker, filepath.Join(first, "a.go"), own)
	}
	for i := 0; i < 5; i++ {
		if _, moved := writeInto(tracker, filepath.Join(later, "a.go"), own); moved {
			t.Fatal("a later root took a focus another root already held")
		}
	}
	if got := tracker.focusOf(); got.Root != first {
		t.Errorf("the focus is %q, want it held at %q", got.Root, first)
	}
}

// TestAPinSuppressesTheModelQuestion covers the billing: a person's pin
// settles the focus, so no question is put to the model while it holds. An
// answer would be rejected at the commit, and the request paid for nothing.
func TestAPinSuppressesTheModelQuestion(t *testing.T) {
	first := repoAt(t, filepath.Join(t.TempDir(), "wt", "one"), true)
	tracker := newFocusTracker()
	tracker.setPin(first, true)
	if _, claimed := tracker.claimQuestion([]string{first, "/elsewhere"}); claimed {
		t.Error("a question was put to the model while a person's pin held the focus")
	}
	// And with no pin the same tie is asked.
	tracker.clearPin()
	if _, claimed := tracker.claimQuestion([]string{first, "/elsewhere"}); !claimed {
		t.Error("the tie was not offered to the model with no pin holding the focus")
	}
}

// TestANestedRepositoryCreatedLaterIsFound covers the positive cache: a path
// cached to its checkout must not keep answering that checkout once a
// repository appears between the path and it.
func TestANestedRepositoryCreatedLaterIsFound(t *testing.T) {
	outer := repoAt(t, filepath.Join(t.TempDir(), "outer"), false)
	nested := filepath.Join(outer, "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	tracker := newFocusTracker()
	file := filepath.Join(nested, "a.go")
	if got := tracker.rootOf(file); got != outer {
		t.Fatalf("the path resolved to %q, want the outer checkout %q", got, outer)
	}
	// The same directory becomes its own repository while the session runs.
	repoAt(t, nested, false)
	if got := tracker.rootOf(file); got != nested {
		t.Errorf("after the nested repository appeared the path resolved to %q, want %q", got, nested)
	}
}
