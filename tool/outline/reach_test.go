package outline_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

// The outline tool reaches the files read reaches, so a skill root outside the working directory is readable in both.
func TestOutlineReachesAReadRootOutsideTheWorkingDirectory(t *testing.T) {
	dir, skills := t.TempDir(), t.TempDir()
	source(t, skills, "guide.py", "def guide():\n    pass\n")
	env := poo.PrepareEnv{WorkingDir: dir, RestrictRead: true, ReadRoots: []string{skills}}
	got := query(t, env, `{"path":"`+filepath.Join(skills, "guide.py")+`"}`)
	if got.IsError || !strings.Contains(got.Text, "function guide()") {
		t.Fatalf("a read root outside the tree should be reachable: %q", got.Text)
	}
	if restricted := query(t, poo.PrepareEnv{WorkingDir: dir, RestrictRead: true}, `{"path":"`+filepath.Join(skills, "guide.py")+`"}`); !restricted.IsError {
		t.Fatalf("a restricted session without the root should refuse: %q", restricted.Text)
	}
}
