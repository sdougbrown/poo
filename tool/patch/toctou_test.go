package patch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func preparePatch(t *testing.T, doc string, env core.PrepareEnv) (*Tool, core.Prepared) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"patch": doc})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	tool := New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return tool, prepared
}

// TestPatchUpdateRefusesATargetSwappedToAProtectedSymlink covers the TOCTOU
// window: the file passed Prepare as an ordinary file and is replaced by a
// symlink to a protected file before Call reads and writes it.
func TestPatchUpdateRefusesATargetSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "a.txt", "one\n")
	secret := writeFile(t, secretDir, "secret.txt", "protected\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	doc := "*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+two\n*** End Patch\n"
	tool, prepared := preparePatch(t, doc, env)
	if err := os.Remove(target); err != nil {
		t.Fatalf("removing target: %v", err)
	}
	if err := os.Symlink(secret, target); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Fatalf("the swapped target was patched: %q", res.Text)
	}
	if got := readFile(t, secret); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
	if !strings.Contains(res.Text, "protected by configuration") {
		t.Errorf("the refusal is %q, want it to name the protection", res.Text)
	}
}

// TestPatchUpdateRefusesAParentDirSwappedToAProtectedSymlink covers an
// ancestor directory swapped to a symlink to a protected directory between
// Prepare and Call.
func TestPatchUpdateRefusesAParentDirSwappedToAProtectedSymlink(t *testing.T) {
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

	doc := "*** Begin Patch\n*** Update File: sub/a.txt\n@@\n-one\n+two\n*** End Patch\n"
	tool, prepared := preparePatch(t, doc, env)
	if err := os.Rename(sub, filepath.Join(dir, "sub-old")); err != nil {
		t.Fatalf("renaming sub: %v", err)
	}
	if err := os.Symlink(vault, sub); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Fatalf("the swapped parent dir was patched: %q", res.Text)
	}
	if got := readFile(t, vaultFile); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
}

// TestPatchAddRefusesASwappedParentDir covers a new file (and its missing
// directories) under a parent swapped to a protected symlink.
func TestPatchAddRefusesASwappedParentDir(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	doc := "*** Begin Patch\n*** Add File: sub/new/deep/file.txt\n+hello\n*** End Patch\n"
	tool, prepared := preparePatch(t, doc, env)
	if err := os.Rename(sub, filepath.Join(dir, "sub-old")); err != nil {
		t.Fatalf("renaming sub: %v", err)
	}
	if err := os.Symlink(vault, sub); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Fatalf("the swapped parent dir was written: %q", res.Text)
	}
	if _, err := os.Stat(filepath.Join(vault, "new")); !os.IsNotExist(err) {
		t.Errorf("a directory was created inside the protected vault: %v", err)
	}
}

// TestPatchMoveRefusesADestinationSwappedToAProtectedSymlink covers the move
// destination path swapped after Prepare.
func TestPatchMoveRefusesADestinationSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := writeFile(t, dir, "a.txt", "one\n")
	secret := writeFile(t, secretDir, "secret.txt", "protected\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	doc := "*** Begin Patch\n*** Update File: a.txt\n*** Move to: dest.txt\n@@\n-one\n+two\n*** End Patch\n"
	tool, prepared := preparePatch(t, doc, env)
	if err := os.Symlink(secret, filepath.Join(dir, "dest.txt")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	_ = target
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Fatalf("the swapped move destination was written: %q", res.Text)
	}
	if got := readFile(t, secret); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
}

// TestPatchAllowsALegitimateSymlinkTarget checks that a symlink to an allowed
// file still patches the file it names.
func TestPatchAllowsALegitimateSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	real := writeFile(t, dir, "real.txt", "one\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictPatch: true}
	doc := "*** Begin Patch\n*** Update File: link.txt\n@@\n-one\n+two\n*** End Patch\n"
	tool, prepared := preparePatch(t, doc, env)
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: env})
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
