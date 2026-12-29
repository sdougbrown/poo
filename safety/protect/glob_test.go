package protect_test

import (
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
