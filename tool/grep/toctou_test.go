package grep_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/grep"
)

func prepareGrep(t *testing.T, args map[string]any, env core.PrepareEnv) (*grep.Tool, core.Prepared) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	tool := grep.New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return tool, prepared
}

// TestGrepSkipsAFileSwappedToAProtectedSymlink covers the TOCTOU window: a
// file that passed the path check is replaced by a symlink to a protected
// file before Call opens it.
func TestGrepSkipsAFileSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "target.txt", "needle public\n")
	writeFile(t, dir, "keep.txt", "needle keep\n")
	secret := writeFile(t, secretDir, "secret.txt", "needle secret\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	tool, prepared := prepareGrep(t, map[string]any{"pattern": "needle"}, env)
	if err := os.Remove(target); err != nil {
		t.Fatalf("removing target: %v", err)
	}
	if err := os.Symlink(secret, target); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if res.IsError {
		t.Fatalf("grep failed: %s", res.Text)
	}
	if strings.Contains(res.Text, "needle secret") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "needle keep") {
		t.Errorf("the allowed file vanished: %q", res.Text)
	}
	if !strings.Contains(res.Text, "1 protected files skipped") {
		t.Errorf("the protected skip is not counted: %q", res.Text)
	}
}

// TestGrepSkipsAnExplicitFileSwappedToAProtectedSymlink covers the same race
// for a search root that names one file.
func TestGrepSkipsAnExplicitFileSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "target.txt", "needle public\n")
	secret := writeFile(t, secretDir, "secret.txt", "needle secret\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	tool, prepared := prepareGrep(t, map[string]any{"pattern": "needle", "path": "target.txt"}, env)
	if err := os.Remove(target); err != nil {
		t.Fatalf("removing target: %v", err)
	}
	if err := os.Symlink(secret, target); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if strings.Contains(res.Text, "needle secret") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "1 protected files skipped") {
		t.Errorf("the protected skip is not counted: %q", res.Text)
	}
}

// TestGrepSkipsAFileUnderASwappedParentDir covers an ancestor directory
// replaced by a symlink to a protected directory between Prepare and Call.
func TestGrepSkipsAFileUnderASwappedParentDir(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatalf("making vault: %v", err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("making sub: %v", err)
	}
	writeFile(t, vault, "data.txt", "needle secret\n")
	writeFile(t, sub, "data.txt", "needle public\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	tool, prepared := prepareGrep(t, map[string]any{"pattern": "needle", "path": "sub/data.txt"}, env)
	if err := os.Rename(sub, filepath.Join(dir, "sub-old")); err != nil {
		t.Fatalf("renaming sub: %v", err)
	}
	if err := os.Symlink(vault, sub); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if strings.Contains(res.Text, "needle secret") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "1 protected files skipped") {
		t.Errorf("the protected skip is not counted: %q", res.Text)
	}
}

// TestGrepAllowsALegitimateSymlinkRoot keeps the existing allowed symlink
// behavior intact after the descriptor gate.
func TestGrepAllowsALegitimateSymlinkRoot(t *testing.T) {
	dir := t.TempDir()
	real := writeFile(t, dir, "real.txt", "needle allowed\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictGrep: true}
	raw, err := json.Marshal(map[string]any{"pattern": "needle", "path": "link.txt"})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	tool := grep.New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil || res.IsError || !strings.Contains(res.Text, "needle allowed") {
		t.Fatalf("Call = %q (err=%v, isErr=%v), want the allowed match", res.Text, err, res.IsError)
	}
}
