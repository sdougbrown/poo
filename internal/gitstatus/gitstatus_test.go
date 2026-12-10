package gitstatus

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// `status` can execute it. The metadata read must not ask git to do that.
//
// The assertion is on the commands, not on a marker file. Whether `status`
// runs the filter depends on git's stat cache: a worktree file whose stat
// matches the index is trusted, and one that does not is read through the
// filter. A marker-based test therefore passes or fails by timing, so it
// would report the security property as broken on some machines and as sound
// on others. The commands are the property.
func TestReadMetadataRunsNoContentFilter(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	dir := t.TempDir()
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
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "f.txt")
	run("commit", "-qm", "one")

	// A runner that records every command it is asked to make.
	var made [][]string
	record := func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		made = append(made, append([]string(nil), argv...))
		return plainRunner(ctx, dir, argv)
	}

	made = nil
	if git := ReadMetadata(context.Background(), record, dir); git == nil {
		t.Fatal("the metadata read named no repository")
	}
	for _, argv := range made {
		if slices.Contains(argv, "status") {
			t.Errorf("the metadata read ran %v, which can execute the repository's content filter", argv)
		}
	}
	if len(made) == 0 {
		t.Fatal("the metadata read ran no command")
	}
	// And the branch it names is the one the repository is on, so the
	// assertion above is not satisfied by a read that gives up immediately.
	if git := ReadMetadata(context.Background(), record, dir); git == nil || git.Branch == "" {
		t.Errorf("the metadata read named %+v, want the repository's branch", git)
	}

	// The full read does run status, which is why it is not the read for a
	// root the session chose.
	made = nil
	if git := Read(context.Background(), record, dir); git == nil {
		t.Fatal("the full read named no repository")
	}
	ranStatus := false
	for _, argv := range made {
		ranStatus = ranStatus || slices.Contains(argv, "status")
	}
	if !ranStatus {
		t.Error("the full read ran no status, so this test does not describe the read it warns about")
	}
}

// plainRunner runs git in dir with the test's own environment.
func plainRunner(ctx context.Context, dir string, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	return cmd.Output()
}
