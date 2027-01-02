package fileio

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/safety/protect"
)

// TestWriteAtomicSyncsTheFileBeforeTheRename covers the durability of a
// file-tool write: the content is synced while still in the temporary file,
// and the directory is synced after the rename.
func TestWriteAtomicSyncsTheFileBeforeTheRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.txt")
	target, err := OpenTarget(path, true, nil)
	if err != nil {
		t.Fatalf("OpenTarget: %v", err)
	}
	defer target.Close()

	var events []string
	origFile, origDir := syncFile, syncDir
	t.Cleanup(func() { syncFile, syncDir = origFile, origDir })
	syncFile = func(f *os.File) error {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the target exists during the file sync; it was renamed before the sync")
		}
		events = append(events, "file")
		return f.Sync()
	}
	syncDir = func(d *protect.Dir) error {
		events = append(events, "dir")
		return origDir(d)
	}

	if err := target.WriteAtomic("hello", 0o644); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	if got := strings.Join(events, ","); got != "file,dir" {
		t.Errorf("sync order = %q, want file,dir", got)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "hello" {
		t.Errorf("ReadFile = %q, %v; want hello", data, err)
	}
}

// TestCommitSyncsTheDirectory covers the staged write path: Stage syncs the
// temporary file, and Commit syncs the directory after the rename.
func TestCommitSyncsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.txt")
	target, err := OpenTarget(path, true, nil)
	if err != nil {
		t.Fatalf("OpenTarget: %v", err)
	}
	defer target.Close()

	var events []string
	origFile, origDir := syncFile, syncDir
	t.Cleanup(func() { syncFile, syncDir = origFile, origDir })
	syncFile = func(f *os.File) error {
		events = append(events, "file")
		return f.Sync()
	}
	syncDir = func(d *protect.Dir) error {
		events = append(events, "dir")
		return origDir(d)
	}

	temp, err := target.Stage("staged", 0o644)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if err := target.Commit(temp); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got := strings.Join(events, ","); got != "file,dir" {
		t.Errorf("sync order = %q, want file,dir", got)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "staged" {
		t.Errorf("ReadFile = %q, %v; want staged", data, err)
	}
}

// TestDeleteSyncsTheDirectory covers removal durability: a deletion is only
// durable once the directory that held the entry is synced.
func TestDeleteSyncsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("bye"), 0o644); err != nil {
		t.Fatal(err)
	}
	target, err := OpenTarget(path, false, nil)
	if err != nil {
		t.Fatalf("OpenTarget: %v", err)
	}
	defer target.Close()

	var events []string
	origDir := syncDir
	t.Cleanup(func() { syncDir = origDir })
	syncDir = func(d *protect.Dir) error {
		events = append(events, "dir")
		return origDir(d)
	}

	if err := target.Delete(); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := strings.Join(events, ","); got != "dir" {
		t.Errorf("directory syncs = %q, want dir", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat after Delete = %v, want not exist", err)
	}
}

// TestPostMutationSyncFailureIsReported covers a failed directory sync after
// the rename or removal landed: the error wraps ErrDirSync and the underlying
// sync error, while the mutation stays.
func TestPostMutationSyncFailureIsReported(t *testing.T) {
	injected := errors.New("dir sync failed")
	t.Run("WriteAtomic", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "note.txt")
		target, err := OpenTarget(path, true, nil)
		if err != nil {
			t.Fatalf("OpenTarget: %v", err)
		}
		defer target.Close()
		origDir := syncDir
		t.Cleanup(func() { syncDir = origDir })
		syncDir = func(*protect.Dir) error { return injected }

		err = target.WriteAtomic("new", 0o644)
		if err == nil || !errors.Is(err, ErrDirSync) || !errors.Is(err, injected) {
			t.Fatalf("error = %v, want ErrDirSync wrapping the sync error", err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
			t.Errorf("ReadFile = %q, %v; want new", data, err)
		}
	})
	t.Run("Commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "note.txt")
		target, err := OpenTarget(path, true, nil)
		if err != nil {
			t.Fatalf("OpenTarget: %v", err)
		}
		defer target.Close()
		temp, err := target.Stage("staged", 0o644)
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		origDir := syncDir
		t.Cleanup(func() { syncDir = origDir })
		syncDir = func(*protect.Dir) error { return injected }

		err = target.Commit(temp)
		if err == nil || !errors.Is(err, ErrDirSync) || !errors.Is(err, injected) {
			t.Fatalf("error = %v, want ErrDirSync wrapping the sync error", err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "staged" {
			t.Errorf("ReadFile = %q, %v; want staged", data, err)
		}
	})
	t.Run("Delete", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "note.txt")
		if err := os.WriteFile(path, []byte("bye"), 0o644); err != nil {
			t.Fatal(err)
		}
		target, err := OpenTarget(path, false, nil)
		if err != nil {
			t.Fatalf("OpenTarget: %v", err)
		}
		defer target.Close()
		origDir := syncDir
		t.Cleanup(func() { syncDir = origDir })
		syncDir = func(*protect.Dir) error { return injected }

		err = target.Delete()
		if err == nil || !errors.Is(err, ErrDirSync) || !errors.Is(err, injected) {
			t.Fatalf("error = %v, want ErrDirSync wrapping the sync error", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Stat after Delete = %v, want not exist", err)
		}
	})
}
