package read_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/read"
)

// TestAPathOutsideTheWorkingDirectoryIsRefused covers the boundary the
// file tools share: a relative escape, an absolute path and a symlinked
// parent all resolve outside the working directory and are refused.
func TestAPathOutsideTheWorkingDirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("the secret\n"), 0o644); err != nil {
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
		raw, err := json.Marshal(map[string]any{"path": path})
		if err != nil {
			t.Fatalf("marshalling: %v", err)
		}
		_, err = read.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictRead: true})
		if err == nil {
			t.Errorf("the path %q was accepted", path)
			continue
		}
		if !strings.Contains(err.Error(), "outside the working directory") {
			t.Errorf("the error for %q is %q, want it to name the boundary", path, err)
		}
	}
}

// TestAPathInAReadRootIsAccepted covers the root a session offers: a
// skill lives outside the tree the session works in, and the prompt
// tells the model to read it.
func TestAPathInAReadRootIsAccepted(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	skillPath := filepath.Join(root, "review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		t.Fatalf("making the skill directory: %v", err)
	}
	if err := os.WriteFile(skillPath, []byte("Read the diff first.\n"), 0o644); err != nil {
		t.Fatalf("writing the skill: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"path": skillPath})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	if _, err := read.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictRead: true, ReadRoots: []string{root}}); err != nil {
		t.Fatalf("the skill path was refused: %v", err)
	}
	// The root is the directory it names, not everything beside it.
	sibling := filepath.Join(filepath.Dir(root), "elsewhere.txt")
	if err := os.WriteFile(sibling, []byte("not a skill\n"), 0o644); err != nil {
		t.Fatalf("writing the sibling: %v", err)
	}
	raw, err = json.Marshal(map[string]any{"path": sibling})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	if _, err := read.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictRead: true, ReadRoots: []string{root}}); err == nil {
		t.Errorf("the path %q beside the root was accepted", sibling)
	}
}

// TestReadExpandsLeadingTilde covers ~/ expansion, leaves ~user alone, honors
// RestrictRead and ProtectedPaths, and errors when HOME is unset.
func TestReadExpandsLeadingTilde(t *testing.T) {
	work := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	target := filepath.Join(home, "note.txt")
	if err := os.WriteFile(target, []byte("from home\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := read.New()
	raw, _ := json.Marshal(map[string]any{"path": "~/note.txt"})
	prep, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work})
	if err != nil {
		t.Fatalf("Prepare ~/note.txt: %v", err)
	}
	res, err := tool.Call(context.Background(), prep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: work}})
	if err != nil || res.IsError || !strings.Contains(res.Text, "from home") {
		t.Fatalf("Call ~/note.txt = %q (err=%v, isErr=%v), want from home", res.Text, err, res.IsError)
	}

	// ~user is not expanded.
	userDir := filepath.Join(work, "~nobody")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "u.txt"), []byte("literal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userRaw, _ := json.Marshal(map[string]any{"path": "~nobody/u.txt"})
	userPrep, err := tool.Prepare(userRaw, core.PrepareEnv{WorkingDir: work})
	if err != nil {
		t.Fatalf("Prepare ~nobody/u.txt: %v", err)
	}
	userRes, err := tool.Call(context.Background(), userPrep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: work}})
	if err != nil || userRes.IsError || !strings.Contains(userRes.Text, "literal") {
		t.Fatalf("Call ~nobody/u.txt = %q (err=%v, isErr=%v), want literal", userRes.Text, err, userRes.IsError)
	}

	// RestrictRead refuses ~/note.txt when HOME is outside work.
	if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work, RestrictRead: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Errorf("restricted read ~/note.txt err = %v, want outside the working directory", err)
	}

	// ProtectedPaths matches ~/note.txt.
	if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work, ProtectedPaths: []string{"~/note.txt"}}); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("protected read ~/note.txt err = %v, want protected", err)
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
			t.Error("read ~/note.txt succeeded with unset HOME, want error")
		}
	})
}
