//go:build windows

package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMakePrivateRefusesAReparsePoint covers the handle check: a link
// planted at the private file path is refused and its target is untouched.
func TestMakePrivateRefusesAReparsePoint(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("not the store's"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "test.db")
	if err := os.Symlink(victim, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := makePrivate(link); err == nil {
		t.Fatal("makePrivate accepted a symlink")
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "not the store's" {
		t.Fatalf("the victim changed: %q, %v", data, err)
	}
}

// TestMakePrivateRefusesADirectory covers the handle check for a directory
// at the private file path.
func TestMakePrivateRefusesADirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "test.db")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := makePrivate(dir); err == nil {
		t.Fatal("makePrivate accepted a directory")
	}
}

// TestMakePrivateCreatesARegularFile covers the ordinary case.
func TestMakePrivateCreatesARegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	if err := makePrivate(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("stat = %v, %v; want a regular file", info, err)
	}
}
