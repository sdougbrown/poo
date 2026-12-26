package codegraph_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func prepareCodegraph(t *testing.T, tool *codegraph.Tool, env core.PrepareEnv, args string) core.Prepared {
	t.Helper()
	prepared, err := tool.Prepare(json.RawMessage(args), env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	return prepared
}

// TestCodegraphRefusesAFileSwappedToAProtectedSymlink covers the TOCTOU
// window: a file that passed the path check is replaced by a symlink to a
// protected file before Call opens it.
func TestCodegraphRefusesAFileSwappedToAProtectedSymlink(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := filepath.Join(dir, "a.go")
	source(t, dir, "a.go", "package app\n\nfunc Visible() {}\n")
	source(t, secretDir, "secret.go", "package app\n\nfunc Hidden() {}\n")
	secret := filepath.Join(secretDir, "secret.go")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}}

	tool := codegraph.New()
	prepared := prepareCodegraph(t, tool, env, `{"verb":"defs","symbol":"Hidden"}`)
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
	if strings.Contains(res.Text, "func Hidden") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "protected file skipped") {
		t.Errorf("the protected skip is not disclosed: %q", res.Text)
	}
}

// TestCodegraphSingleFileRefusesANamedTargetSwapped covers a single-file
// search whose file is replaced after Prepare.
func TestCodegraphSingleFileRefusesANamedTargetSwapped(t *testing.T) {
	dir := t.TempDir()
	secretDir := t.TempDir()
	target := filepath.Join(dir, "a.go")
	source(t, dir, "a.go", "package app\n\nfunc Visible() {}\n")
	source(t, secretDir, "secret.go", "package app\n\nfunc Hidden() {}\n")
	secret := filepath.Join(secretDir, "secret.go")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{secret}, RestrictRead: true}

	tool := codegraph.New()
	prepared := prepareCodegraph(t, tool, env, `{"verb":"defs","symbol":"Hidden","path":"a.go"}`)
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
	if strings.Contains(res.Text, "func Hidden") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
}

// TestCodegraphRefusesAFileUnderASwappedParentDir covers an ancestor
// directory swapped to a protected symlink between Prepare and Call.
func TestCodegraphRefusesAFileUnderASwappedParentDir(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	sub := filepath.Join(dir, "sub")
	for _, d := range []string{vault, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("making %s: %v", d, err)
		}
	}
	source(t, vault, "data.go", "package app\n\nfunc Hidden() {}\n")
	source(t, sub, "data.go", "package app\n\nfunc Visible() {}\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{vault}}

	tool := codegraph.New()
	prepared := prepareCodegraph(t, tool, env, `{"verb":"defs","symbol":"Hidden","path":"sub/data.go"}`)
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
	if strings.Contains(res.Text, "func Hidden") {
		t.Errorf("the protected file leaked: %q", res.Text)
	}
}

// TestCodegraphAllowsALegitimateSymlinkToAnAllowedFile checks that the
// authoritative gate keeps working for a symlink inside allowed scope.
func TestCodegraphAllowsALegitimateSymlinkToAnAllowedFile(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "real.go", "package app\n\nfunc Visible() {}\n")
	link := filepath.Join(dir, "link.go")
	if err := os.Symlink(filepath.Join(dir, "real.go"), link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}
	got := query(t, env, `{"verb":"defs","symbol":"Visible","path":"link.go"}`)
	if got.IsError || !strings.Contains(got.Text, "func Visible") {
		t.Fatalf("allowed symlink search = %q (err=%v), want Visible", got.Text, got.IsError)
	}
}
