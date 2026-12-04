package tui

import "testing"

// TestThePorcelainStatusIsReadAsGitState covers the repository facts the client
// assembles: the branch, its distance from its upstream, and the counts the
// worktree's paths fall into.
func TestThePorcelainStatusIsReadAsGitState(t *testing.T) {
	status := "# branch.oid 1234567\n" +
		"# branch.head tui/8-tui\n" +
		"# branch.upstream origin/tui/8-tui\n" +
		"# branch.ab +2 -1\n" +
		"1 M. N... 100644 100644 100644 aaaa bbbb staged.go\n" +
		"1 .M N... 100644 100644 100644 aaaa bbbb unstaged.go\n" +
		"2 R. N... 100644 100644 100644 aaaa bbbb R100 renamed.go\told.go\n" +
		"u UU N... 100644 100644 100644 100644 aaaa bbbb cccc conflicted.go\n" +
		"? untracked.go\n"
	git := parseGitStatus(status)
	if git.Branch != "tui/8-tui" {
		t.Errorf("the branch is %q, want tui/8-tui", git.Branch)
	}
	if git.Ahead != 2 || git.Behind != 1 {
		t.Errorf("the distance is %d ahead and %d behind, want 2 and 1", git.Ahead, git.Behind)
	}
	if git.Staged != 3 {
		t.Errorf("the staged count is %d, want 3", git.Staged)
	}
	if git.Unstaged != 2 {
		t.Errorf("the unstaged count is %d, want 2", git.Unstaged)
	}
	if git.Untracked != 1 {
		t.Errorf("the untracked count is %d, want 1", git.Untracked)
	}
}

// TestADetachedHeadHasNoBranch covers the one branch git names without a
// branch: a detached head reads as no branch, so the footer draws none.
func TestADetachedHeadHasNoBranch(t *testing.T) {
	git := parseGitStatus("# branch.head (detached)\n")
	if git.Branch != "" {
		t.Errorf("a detached head names the branch %q", git.Branch)
	}
}
