package gitstatus

import (
	"context"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/client"
)

// TestPorcelainCountsEachSideOfAnEntry covers the parse: the branch and
// its distance from the upstream, staged and unstaged counted per side of
// each entry, unmerged entries as unstaged work, and a detached head as
// no branch.
func TestPorcelainCountsEachSideOfAnEntry(t *testing.T) {
	out := "# branch.oid 1234\n" +
		"# branch.head tui/4-viewhost\n" +
		"# branch.upstream origin/tui/4-viewhost\n" +
		"# branch.ab +2 -1\n" +
		"1 M. N... 100644 100644 100644 aaa bbb staged.go\n" +
		"1 .M N... 100644 100644 100644 aaa bbb unstaged.go\n" +
		"1 MM N... 100644 100644 100644 aaa bbb both.go\n" +
		"2 R. N... 100644 100644 100644 aaa bbb R100 new.go\told.go\n" +
		"u UU N... 100644 100644 100644 100644 aaa bbb ccc conflict.go\n" +
		"? new file.txt\n" +
		"! ignored.log\n"
	want := client.Git{Branch: "tui/4-viewhost", Ahead: 2, Behind: 1, Staged: 3, Unstaged: 3, Untracked: 1}
	if got := Parse([]byte(out)); got != want {
		t.Errorf("parsed %+v, want %+v", got, want)
	}

	detached := Parse([]byte("# branch.oid 1234\n# branch.head (detached)\n"))
	if detached.Branch != "" {
		t.Errorf("a detached head reads as the branch %q", detached.Branch)
	}

	spaced := Parse([]byte("# branch.oid 1234\n# branch.head main wip\n"))
	if spaced.Branch != "main wip" {
		t.Errorf("a branch name with an interior space read as %q, want the full name", spaced.Branch)
	}
}

// TestReadNamesADetachedHeadByItsCommit covers the read's fallback: a
// detached head has no branch name to read, so the read names it by the
// commit's short hash — the way a footer can show where the session
// works even with nothing checked out.
func TestReadNamesADetachedHeadByItsCommit(t *testing.T) {
	run := func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		if len(argv) > 1 && argv[1] == "rev-parse" {
			return []byte("f0fb4272\n"), nil
		}
		return []byte("# branch.oid 1234\n# branch.head (detached)\n"), nil
	}
	git := Read(context.Background(), run, "/repo")
	if git == nil || git.Branch != "f0fb4272" {
		t.Errorf("a detached head read as %+v, want the commit for a branch", git)
	}
}

// TestReadReadsNothingWithoutARepository covers the read's nil answers: no
// runner, no directory, or a read that failed is no repository to report.
func TestReadReadsNothingWithoutARepository(t *testing.T) {
	if git := Read(context.Background(), nil, "/repo"); git != nil {
		t.Errorf("a read without a runner read %+v", git)
	}
	run := func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		return nil, errors.New("no git here")
	}
	if git := Read(context.Background(), run, "/repo"); git != nil {
		t.Errorf("a failed read read %+v", git)
	}
	if git := Read(context.Background(), run, ""); git != nil {
		t.Errorf("a read without a directory read %+v", git)
	}
}
