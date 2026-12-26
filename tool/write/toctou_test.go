package write_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	writetool "github.com/sdougbrown/poo/tool/write"
)

func prepareWrite(t *testing.T, args map[string]any, env core.PrepareEnv) (*writetool.Tool, core.Prepared) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	tool := writetool.New()
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return tool, prepared
}

// TestWriteRefusesATargetSwappedToAProtectedSymlink covers the TOCTOU
// window: the destination passed Prepare as an ordinary file and is replaced
// by a symlink to a protected file before Call writes it.
func TestWriteRefusesATargetSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(target, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("writing target: %v", err)
	}
	secret := filepath.Join(secretDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("protected\n"), 0o644); err != nil {
		t.Fatalf("writing secret: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	tool, prepared := prepareWrite(t, map[string]any{"path": "a.txt", "content": "new\n"}, env)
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
		t.Fatalf("the swapped target was written: %q", res.Text)
	}
	if got := mustRead(t, secret); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
	if !strings.Contains(res.Text, "protected by configuration") {
		t.Errorf("the refusal is %q, want it to name the protection", res.Text)
	}
}

// TestWriteRefusesAParentDirSwappedToAProtectedSymlink covers an ancestor
// directory swapped to a symlink to a protected directory between Prepare
// and Call.
func TestWriteRefusesAParentDirSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	vaultFile := filepath.Join(vault, "a.txt")
	if err := os.WriteFile(vaultFile, []byte("protected\n"), 0o644); err != nil {
		t.Fatalf("writing vault file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatalf("writing sub file: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	tool, prepared := prepareWrite(t, map[string]any{"path": "sub/a.txt", "content": "new\n"}, env)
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
		t.Fatalf("the swapped parent dir was written: %q", res.Text)
	}
	if got := mustRead(t, vaultFile); got != "protected\n" {
		t.Errorf("the protected file holds %q, want it unchanged", got)
	}
}

// TestWriteRefusesACreateUnderASwappedParentDir covers a new file (and its
// missing directories) under a parent swapped to a protected symlink.
func TestWriteRefusesACreateUnderASwappedParentDir(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	tool, prepared := prepareWrite(t, map[string]any{"path": "sub/new/deep/file.txt", "content": "new\n"}, env)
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
		t.Fatalf("the swapped parent dir was written: %q", res.Text)
	}
	if _, err := os.Stat(filepath.Join(vault, "new")); !os.IsNotExist(err) {
		t.Errorf("a directory was created inside the protected vault: %v", err)
	}
}

// TestWriteAllowsALegitimateSymlinkTarget checks that a symlink to an
// allowed file still writes the target it names.
func TestWriteAllowsALegitimateSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.txt")
	if err := os.WriteFile(real, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("writing real: %v", err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictWrite: true}
	tool, prepared := prepareWrite(t, map[string]any{"path": "link.txt", "content": "new\n"}, env)
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil || res.IsError {
		t.Fatalf("Call = %q (err=%v, isErr=%v)", res.Text, err, res.IsError)
	}
	if got := mustRead(t, real); got != "new\n" {
		t.Errorf("the allowed target holds %q, want new", got)
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced (err=%v)", err)
	}
}

// TestWriteThroughASymlinkedParentCreatesMissingChildren covers a legitimate
// symlinked parent directory with children that do not exist yet.
func TestWriteThroughASymlinkedParentCreatesMissingChildren(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("making real: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir}
	tool, prepared := prepareWrite(t, map[string]any{"path": "link/new/deep/file.txt", "content": "hello\n"}, env)
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil || res.IsError {
		t.Fatalf("Call = %q (err=%v, isErr=%v)", res.Text, err, res.IsError)
	}
	if got := mustRead(t, filepath.Join(real, "new", "deep", "file.txt")); got != "hello\n" {
		t.Errorf("the file holds %q, want hello", got)
	}
}
