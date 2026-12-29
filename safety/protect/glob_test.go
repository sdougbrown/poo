package protect_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/safety/protect"
)

// TestATrailingSlashStillProtects covers the way an operator writes a
// directory: "/etc/" protects /etc and what it holds.
func TestATrailingSlashStillProtects(t *testing.T) {
	etc := absTestPath(t, "etc")
	for _, glob := range []string{etc + string(filepath.Separator), etc, filepath.Join(etc, "**")} {
		set, err := protect.Compile([]string{glob})
		if err != nil {
			t.Fatalf("compiling %q: %v", glob, err)
		}
		for _, target := range []string{etc, filepath.Join(etc, "passwd")} {
			if !set.Match(target) {
				t.Errorf("the glob %q does not protect %s (%v)", glob, target, set.Globs())
			}
		}
	}
}

// TestTheRootGlobProtectsEveryChild covers a glob naming the filesystem
// root: it protects the root and every path under it.
func TestTheRootGlobProtectsEveryChild(t *testing.T) {
	root := absTestPath(t)
	child := filepath.Join(root, "etc")
	for _, glob := range []string{root, filepath.Join(root, "**")} {
		set, err := protect.Compile([]string{glob})
		if err != nil {
			t.Fatalf("compiling %q: %v", glob, err)
		}
		for _, target := range []string{root, child, filepath.Join(child, "passwd")} {
			if !set.Match(target) {
				t.Errorf("the glob %q does not protect %s (%v)", glob, target, set.Globs())
			}
		}
	}
}

// TestARootAliasProtectsEveryChild covers a glob written through a symlink
// that resolves to the filesystem root: the alias keeps matching children
// of the root.
func TestARootAliasProtectsEveryChild(t *testing.T) {
	dir := tempDir(t)
	link := filepath.Join(dir, "root-link")
	root := absTestPath(t)
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("cannot link to the filesystem root: %v", err)
	}
	set, err := protect.Compile([]string{filepath.Join(link, "**")})
	if err != nil {
		t.Fatalf("compiling: %v", err)
	}
	for _, target := range []string{filepath.Join(root, "etc"), filepath.Join(root, "etc", "passwd")} {
		if !set.Match(target) {
			t.Errorf("the root alias does not protect %s (%v)", target, set.Globs())
		}
	}
}
