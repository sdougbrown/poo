package gitstatus

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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

// TestReadMetadataRunsNoContentFilter covers the security claim: a repository
// can name a program git runs from its own .gitattributes and config, and
// `status` executes it. The metadata read must not.
//
// The test is the proof, not the comment: it builds a repository whose filter
// writes a marker, and asserts the marker is absent after the metadata read
// and present after the full one.
func TestReadMetadataRunsNoContentFilter(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "PWNED")
	run := func(argv ...string) {
		t.Helper()
		cmd := exec.Command("git", argv...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}
	run("init", "-q", ".")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "filter.evil.clean", "sh -c 'touch "+marker+"; cat'")
	run("config", "filter.evil.smudge", "cat")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("* filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "f.txt")
	run("commit", "-qm", "one")

	// The metadata read touches nothing in the worktree.
	_ = os.Remove(marker)
	if git := ReadMetadata(context.Background(), plainRunner, dir); git == nil {
		t.Fatal("the metadata read named no repository")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the metadata read ran the repository's content filter")
	}

	// The full read does run it, which is why it is not the read for a root
	// the session chose.
	_ = os.Remove(marker)
	if git := Read(context.Background(), plainRunner, dir); git == nil {
		t.Fatal("the full read named no repository")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("the full read did not run the content filter, so this test proves nothing about the metadata read")
	}
}

// plainRunner runs git in dir with the test's own environment.
func plainRunner(ctx context.Context, dir string, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	return cmd.Output()
}
