package viewhost

import (
	"testing"

	"github.com/sdougbrown/poo/client"
)

// TestPorcelainCountsEachSideOfAnEntry covers the git provider's parse: the
// branch and its distance from the upstream, staged and unstaged counted per
// side of each entry, unmerged entries as unstaged work, and a detached head
// as no branch.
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
	if got := parsePorcelain([]byte(out)); got != want {
		t.Errorf("parsed %+v, want %+v", got, want)
	}

	detached := parsePorcelain([]byte("# branch.oid 1234\n# branch.head (detached)\n"))
	if detached.Branch != "" {
		t.Errorf("a detached head reads as the branch %q", detached.Branch)
	}
}
