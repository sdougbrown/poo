package write_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	writetool "github.com/sdougbrown/poo/tool/write"
)

// call runs a write through the tool and returns the result.
func call(t *testing.T, args map[string]any, dir string, protected []string) core.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	tool := writetool.New()
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: protected}
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		return core.ToolResult{Text: err.Error(), IsError: true}
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	return res
}

// mustRead reads a file the test expects to be there.
func mustRead(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(content)
}

// TestAWriteCreatesTheFileAndItsDirectories covers the ordinary call:
// the file holds the content, and missing parents arrive with it.
func TestAWriteCreatesTheFileAndItsDirectories(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "new", "deep", "file.txt")
	res := call(t, map[string]any{"path": path, "content": "hello\n"}, dir, nil)
	if res.IsError {
		t.Fatalf("the write failed: %s", res.Text)
	}
	if got := mustRead(t, path); got != "hello\n" {
		t.Errorf("the file holds %q, want the written content", got)
	}
}

// TestAWriteOverwritesAnExistingFileAndPreservesMode verifies that write
// replaces an existing file atomically while keeping its permission mode.
func TestAWriteOverwritesAnExistingFileAndPreservesMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(path, []byte("old\n"), 0o755); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	res := call(t, map[string]any{"path": path, "content": "new\n"}, dir, nil)
	if res.IsError {
		t.Fatalf("the overwrite failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "wrote") {
		t.Errorf("the result says %q, want it to say wrote", res.Text)
	}
	if got := mustRead(t, path); got != "new\n" {
		t.Errorf("the file holds %q, want the overwritten content", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Errorf("the file mode is %o, want 755", info.Mode().Perm())
	}
}

// TestAWriteOverADirectoryIsRefused verifies that write refuses directory targets.
func TestAWriteOverADirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "subdir")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	res := call(t, map[string]any{"path": sub, "content": "nope\n"}, dir, nil)
	if !res.IsError {
		t.Fatal("the write over a directory succeeded, want a refusal")
	}
	if !strings.Contains(res.Text, "directory") {
		t.Errorf("the refusal says %q, want it to say directory", res.Text)
	}
}

// TestAWriteOfAProtectedPathIsRefused covers the configuration boundary:
// a path under a protected directory is refused before anything is
// touched.
func TestAWriteOfAProtectedPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	res := call(t, map[string]any{"path": filepath.Join(dir, "secrets", "x.txt"), "content": "v"}, dir, []string{filepath.Join(dir, "secrets")})
	if !res.IsError {
		t.Fatal("the write to a protected path succeeded, want a refusal")
	}
	if !strings.Contains(res.Text, "protected") {
		t.Errorf("the refusal says %q, want it to name the protection", res.Text)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets", "x.txt")); !os.IsNotExist(err) {
		t.Error("the protected path was written anyway")
	}
}

// TestAWriteOutsideTheWorkingDirectoryIsRefused covers the confinement
// the settings can turn on: the path is refused before the file is
// touched.
func TestAWriteOutsideTheWorkingDirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	raw, err := json.Marshal(map[string]any{"path": filepath.Join(outside, "f.txt"), "content": "x"})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	tool := writetool.New()
	_, err = tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictWrite: true})
	if err == nil {
		t.Fatal("the write outside the working directory was prepared, want a refusal")
	}
	if !strings.Contains(err.Error(), "outside the working directory") {
		t.Errorf("the refusal says %q, want it to name the boundary", err.Error())
	}
}

// TestALinkNamedByAProtectedGlobIsRefused covers a glob that names the
// link's own spelling: the link is protected whatever its target is
// called.
func TestALinkNamedByAProtectedGlobIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.txt")
	if err := os.WriteFile(target, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	res := call(t, map[string]any{"path": "link.txt", "content": "two"}, dir, []string{link})
	if !res.IsError || !strings.Contains(res.Text, "protected by configuration") {
		t.Fatalf("a link named by a protected glob was not refused: %q", res.Text)
	}
	if got, _ := os.ReadFile(target); string(got) != "one\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}
