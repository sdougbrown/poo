package read_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/read"
)

// prepareRead prepares a read with env and returns the tool, prepared call
// and env for a Call after the test swaps something in between.
func prepareRead(t *testing.T, args map[string]any, env core.PrepareEnv) (*read.Tool, core.Prepared) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	tool := read.New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return tool, prepared
}

// TestReadRefusesATargetSwappedToAProtectedSymlink covers the TOCTOU window:
// the path passed Prepare as an ordinary file and is replaced by a symlink to
// a protected file before Call opens it.
func TestReadRefusesATargetSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "a.txt", "the public text\n")
	secret := writeFile(t, secretDir, "secret.txt", "the secret\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	tool, prepared := prepareRead(t, map[string]any{"path": "a.txt"}, env)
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
		t.Fatalf("the swapped target was read: %q", res.Text)
	}
	if strings.Contains(res.Text, "the secret") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "protected by configuration") {
		t.Errorf("the refusal is %q, want it to name the protection", res.Text)
	}
}

// TestReadRefusesAParentDirSwappedToAProtectedSymlink covers an ancestor
// directory replaced by a symlink to a protected directory between Prepare
// and Call.
func TestReadRefusesAParentDirSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	writeFile(t, vault, "data.txt", "the secret\n")
	writeFile(t, sub, "data.txt", "the public text\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	tool, prepared := prepareRead(t, map[string]any{"path": "sub/data.txt"}, env)
	keep := filepath.Join(dir, "sub-old")
	if err := os.Rename(sub, keep); err != nil {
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
		t.Fatalf("the swapped parent dir was read: %q", res.Text)
	}
	if strings.Contains(res.Text, "the secret") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "protected by configuration") {
		t.Errorf("the refusal is %q, want it to name the protection", res.Text)
	}
}

// TestReadRefusesAnOutOfScopeTargetSwappedAfterPrepare covers the same race
// for a read restricted to the working directory.
func TestReadRefusesAnOutOfScopeTargetSwappedAfterPrepare(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	target := writeFile(t, dir, "a.txt", "public\n")
	secret := writeFile(t, outside, "secret.txt", "outside secret\n")
	env := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}

	tool, prepared := prepareRead(t, map[string]any{"path": "a.txt"}, env)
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
		t.Fatalf("the out-of-scope target was read: %q", res.Text)
	}
	if strings.Contains(res.Text, "outside secret") {
		t.Errorf("the outside file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "outside the working directory") {
		t.Errorf("the refusal is %q, want it to name the boundary", res.Text)
	}
}

// TestReadAllowsALegitimateSymlinkToAnAllowedFile makes sure the new
// descriptor gate does not break a symlink that was already allowed.
func TestReadAllowsALegitimateSymlinkToAnAllowedFile(t *testing.T) {
	dir := t.TempDir()
	real := writeFile(t, dir, "real.txt", "public text\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}
	raw, err := json.Marshal(map[string]any{"path": "link.txt"})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	tool := read.New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil || res.IsError || !strings.Contains(res.Text, "public text") {
		t.Fatalf("Call = %q (err=%v, isErr=%v), want the allowed file", res.Text, err, res.IsError)
	}
}
