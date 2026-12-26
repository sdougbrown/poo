package edit_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/edit"
)

func prepareEdit(t *testing.T, args map[string]any, env core.PrepareEnv) (*edit.Tool, core.Prepared) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	tool := edit.New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return tool, prepared
}

// TestEditRefusesATargetSwappedToAProtectedSymlink covers the TOCTOU window:
// the file passed Prepare as an ordinary file and is replaced by a symlink
// to a protected file before Call reads and writes it.
func TestEditRefusesATargetSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "a.txt", "one\n")
	secret := writeFile(t, secretDir, "secret.txt", "protected\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	tool, prepared := prepareEdit(t, map[string]any{"path": "a.txt", "old": "one", "new": "two"}, env)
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
	if !res.IsError {
		t.Fatalf("the swapped target was edited: %q", res.Text)
	}
	if got := readFile(t, secret); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
	if strings.Contains(res.Text, "protected") && !strings.Contains(res.Text, "protected by configuration") {
		t.Errorf("the refusal leaked content: %q", res.Text)
	}
	if !strings.Contains(res.Text, "protected by configuration") {
		t.Errorf("the refusal is %q, want it to name the protection", res.Text)
	}
}

// TestEditBatchRefusesATargetSwappedToAProtectedSymlink covers the batch
// read-then-write path as well.
func TestEditBatchRefusesATargetSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "a.txt", "one\ntwo\n")
	secret := writeFile(t, secretDir, "secret.txt", "protected\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	args := map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "ONE"},
			{"old": "two", "new": "TWO"},
		},
	}
	tool, prepared := prepareEdit(t, args, env)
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
	if !res.IsError {
		t.Fatalf("the swapped target was batch-edited: %q", res.Text)
	}
	if got := readFile(t, secret); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
}

// TestEditRefusesAParentDirSwappedToAProtectedSymlink covers an ancestor
// directory swapped to a symlink to a protected directory between Prepare
// and Call.
func TestEditRefusesAParentDirSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	vaultFile := writeFile(t, vault, "a.txt", "protected\n")
	writeFile(t, sub, "a.txt", "one\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	tool, prepared := prepareEdit(t, map[string]any{"path": "sub/a.txt", "old": "one", "new": "two"}, env)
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
	if !res.IsError {
		t.Fatalf("the swapped parent dir was edited: %q", res.Text)
	}
	if got := readFile(t, vaultFile); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
}

// TestEditAllowsALegitimateSymlinkTarget checks that a symlink to an allowed
// file still edits the file it names.
func TestEditAllowsALegitimateSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	real := writeFile(t, dir, "real.txt", "one\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictEdit: true}
	tool, prepared := prepareEdit(t, map[string]any{"path": "link.txt", "old": "one", "new": "two"}, env)
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil || res.IsError {
		t.Fatalf("Call = %q (err=%v, isErr=%v)", res.Text, err, res.IsError)
	}
	if got := readFile(t, real); got != "two\n" {
		t.Errorf("the allowed target holds %q, want two", got)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced (err=%v)", err)
	}
}
