//go:build windows

package protect_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/safety/protect"
)

// TestWindowsBackslashSeparatesBeforeAGlob covers filepath.Join(dir,
// "[a-z]*") producing `dir\[a-z]*`: the backslash separates the directory
// from the bracket glob rather than escaping the bracket.
func TestWindowsBackslashSeparatesBeforeAGlob(t *testing.T) {
	secret := absTestPath(t, "secret")
	glob := secret + `\[a-z]*`
	set, err := protect.Compile([]string{glob})
	if err != nil {
		t.Fatalf("compiling %q: %v", glob, err)
	}
	if !set.Match(filepath.Join(secret, "abc")) {
		t.Errorf("the glob %q does not protect a child of %s", glob, secret)
	}
	if set.Match(filepath.Join(secret, "123")) {
		t.Errorf("the glob %q matched a non-letter name", glob)
	}
	if set.Match(filepath.Join(secret, "sub", "abc")) {
		t.Errorf("the glob %q crossed a directory separator", glob)
	}
}

// TestWindowsLiteralBracketDirectory covers a directory whose name holds
// literal brackets: quotePatternPath quotes "[" as a bracket class, and a
// glob can name such a directory with `[[]`.
func TestWindowsLiteralBracketDirectory(t *testing.T) {
	dir := tempDir(t)
	real := filepath.Join(dir, "real[1]")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	target := writeFile(t, real, "private.txt", "private")

	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	set, err := protect.Compile([]string{filepath.Join(link, "*.txt")})
	if err != nil {
		t.Fatalf("compiling through the symlink: %v", err)
	}
	if !set.Match(target) {
		t.Errorf("the alias through %s does not protect %s", link, target)
	}

	set, err = protect.Compile([]string{filepath.Join(dir, "real[[]1]", "private.txt")})
	if err != nil {
		t.Fatalf("compiling the literal bracket glob: %v", err)
	}
	if !set.Match(target) {
		t.Errorf("the literal bracket glob does not protect %s", target)
	}
	other := writeFile(t, dir, "real1/private.txt", "other")
	if set.Match(other) {
		t.Errorf("the literal bracket glob matched %s", other)
	}
}

// TestWindowsMatchIsCaseInsensitive covers Windows' case-insensitive
// filesystem: a glob protects the same path spelled with different case.
func TestWindowsMatchIsCaseInsensitive(t *testing.T) {
	secret := absTestPath(t, "secret")
	set, err := protect.Compile([]string{filepath.Join(secret, "secret.txt")})
	if err != nil {
		t.Fatalf("compiling: %v", err)
	}
	for _, target := range []string{
		filepath.Join(secret, "Secret.txt"),
		filepath.Join(absTestPath(t, "SECRET"), "SECRET.TXT"),
	} {
		if !set.Match(target) {
			t.Errorf("the glob does not protect %s", target)
		}
	}
	if set.Match(filepath.Join(secret, "other.txt")) {
		t.Error("the glob matched a different name")
	}
}
