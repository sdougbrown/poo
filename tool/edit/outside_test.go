package edit_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/edit"
)

// TestAPathOutsideTheWorkingDirectoryIsRefused covers the boundary the
// file tools share: a relative escape, an absolute path and a symlinked
// parent all resolve outside the working directory and are refused before
// the file is touched.
func TestAPathOutsideTheWorkingDirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("one\n"), 0o644); err != nil {
		t.Fatalf("writing: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	for _, path := range []string{
		"..",
		filepath.Join("..", filepath.Base(target)),
		target,
		filepath.Join("link", "secret.txt"),
	} {
		raw, err := json.Marshal(map[string]any{"path": path, "old": "one", "new": "two"})
		if err != nil {
			t.Fatalf("marshalling: %v", err)
		}
		_, err = edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictEdit: true})
		if err == nil {
			t.Errorf("the path %q was accepted", path)
			continue
		}
		if !strings.Contains(err.Error(), "outside the working directory") {
			t.Errorf("the error for %q is %q, want it to name the boundary", path, err)
		}
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "one\n" {
		t.Errorf("the file outside the working directory changed: %q, %v", got, err)
	}
}

// TestEditExpandsLeadingTilde covers ~/ expansion, leaves ~user alone, honors
// RestrictEdit and ProtectedPaths, and errors when HOME is unset.
func TestEditExpandsLeadingTilde(t *testing.T) {
	work := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	target := filepath.Join(home, "note.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := edit.New()
	raw, _ := json.Marshal(map[string]any{"path": "~/note.txt", "old": "before", "new": "after"})
	prep, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work})
	if err != nil {
		t.Fatalf("Prepare ~/note.txt: %v", err)
	}
	res, err := tool.Call(context.Background(), prep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: work}})
	if err != nil || res.IsError {
		t.Fatalf("Call ~/note.txt = %q (err=%v, isErr=%v)", res.Text, err, res.IsError)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "after\n" {
		t.Fatalf("edited ~/note.txt = %q (err=%v), want after", got, err)
	}

	// ~user is not expanded.
	userDir := filepath.Join(work, "~nobody")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(userDir, "u.txt")
	if err := os.WriteFile(userFile, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userRaw, _ := json.Marshal(map[string]any{"path": "~nobody/u.txt", "old": "one", "new": "two"})
	userPrep, err := tool.Prepare(userRaw, core.PrepareEnv{WorkingDir: work})
	if err != nil {
		t.Fatalf("Prepare ~nobody/u.txt: %v", err)
	}
	userRes, err := tool.Call(context.Background(), userPrep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: work}})
	if err != nil || userRes.IsError {
		t.Fatalf("Call ~nobody/u.txt = %q (err=%v, isErr=%v)", userRes.Text, err, userRes.IsError)
	}
	if got, err := os.ReadFile(userFile); err != nil || string(got) != "two\n" {
		t.Fatalf("edited ~nobody/u.txt = %q (err=%v), want two", got, err)
	}

	// RestrictEdit refuses ~/note.txt when HOME is outside work.
	if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work, RestrictEdit: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Errorf("restricted edit ~/note.txt err = %v, want outside the working directory", err)
	}

	// ProtectedPaths matches ~/note.txt.
	if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work, ProtectedPaths: []string{"~/note.txt"}}); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("protected edit ~/note.txt err = %v, want protected", err)
	}

	t.Run("unset HOME fails closed", func(t *testing.T) {
		t.Setenv("HOME", "")
		if runtime.GOOS == "windows" {
			t.Setenv("USERPROFILE", "")
		}
		if _, err := os.UserHomeDir(); err == nil {
			t.Skip("this platform resolves a home directory without HOME")
		}
		if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work}); err == nil {
			t.Error("edit ~/note.txt succeeded with unset HOME, want error")
		}
	})
}
