package grep_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/grep"
)

// TestASearchRootOutsideTheWorkingDirectoryIsRefused covers the boundary
// the file tools share: a relative escape, an absolute path and a
// symlinked parent all resolve outside the working directory and are
// refused before the search runs.
func TestASearchRootOutsideTheWorkingDirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "a.txt"), []byte("the needle\n"), 0o644); err != nil {
		t.Fatalf("writing: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	for _, path := range []string{
		"..",
		filepath.Join("..", filepath.Base(outside)),
		outside,
		link,
	} {
		raw, err := json.Marshal(map[string]any{"pattern": "needle", "path": path})
		if err != nil {
			t.Fatalf("marshalling: %v", err)
		}
		_, err = grep.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictGrep: true})
		if err == nil {
			t.Errorf("the root %q was accepted", path)
			continue
		}
		if !strings.Contains(err.Error(), "outside the working directory") {
			t.Errorf("the error for %q is %q, want it to name the boundary", path, err)
		}
	}
}

// TestGrepExpandsLeadingTilde covers ~ and ~/ expansion, leaves ~user alone,
// enforces RestrictGrep against the expanded home directory, and errors when
// HOME is unset.
func TestGrepExpandsLeadingTilde(t *testing.T) {
	work := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	if err := os.WriteFile(filepath.Join(home, "note.txt"), []byte("the needle\n"), 0o644); err != nil {
		t.Fatalf("writing: %v", err)
	}

	got := reviewGrep(t, map[string]any{"pattern": "needle", "path": "~/note.txt"}, work)
	if !strings.Contains(got, "note.txt:1:the needle") {
		t.Errorf("grep ~/note.txt = %q, want match", got)
	}

	gotDir := reviewGrep(t, map[string]any{"pattern": "needle", "path": "~"}, work)
	if !strings.Contains(gotDir, "note.txt:1:the needle") {
		t.Errorf("grep ~ = %q, want match", gotDir)
	}

	// ~user is not expanded.
	userDir := filepath.Join(work, "~nobody")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "u.txt"), []byte("the needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotUser := reviewGrep(t, map[string]any{"pattern": "needle", "path": "~nobody/u.txt"}, work)
	if !strings.Contains(gotUser, "u.txt:1:the needle") {
		t.Errorf("grep ~nobody/u.txt = %q, want relative match", gotUser)
	}

	// RestrictGrep refuses ~/note.txt when HOME is outside work.
	raw, _ := json.Marshal(map[string]any{"pattern": "needle", "path": "~/note.txt"})
	if _, err := grep.New().Prepare(raw, core.PrepareEnv{WorkingDir: work, RestrictGrep: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Errorf("restricted grep ~/note.txt err = %v, want outside the working directory", err)
	}

	t.Run("unset HOME fails closed", func(t *testing.T) {
		t.Setenv("HOME", "")
		if runtime.GOOS == "windows" {
			t.Setenv("USERPROFILE", "")
		}
		if _, err := os.UserHomeDir(); err == nil {
			t.Skip("this platform resolves a home directory without HOME")
		}
		if _, err := grep.New().Prepare(raw, core.PrepareEnv{WorkingDir: work}); err == nil {
			t.Error("grep ~/note.txt succeeded with unset HOME, want error")
		}
	})
}
