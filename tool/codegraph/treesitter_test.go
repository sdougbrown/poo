package codegraph_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func treeSource(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func treeQuery(t *testing.T, env poo.PrepareEnv, args string) poo.ToolResult {
	t.Helper()
	tool := codegraph.New()
	p, err := tool.Prepare(json.RawMessage(args), env)
	if err != nil {
		return poo.ToolResult{Text: err.Error(), IsError: true}
	}
	r, err := tool.Call(context.Background(), p, poo.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCodegraphPythonRefsAndCallers(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.py", "def helper():\n    return 1\n\ndef run():\n    helper()\n\nx = helper\n")
	got := treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("python caller missing: %q", got.Text)
	}
	if strings.Contains(got.Text, "def helper") {
		t.Fatalf("callers leaked the declaration: %q", got.Text)
	}
	got = treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") || !strings.Contains(got.Text, "ref in -") {
		t.Fatalf("python refs incomplete: %q", got.Text)
	}
}

func TestCodegraphTypeScriptRefsAndCallers(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "s.ts", "export function score(n: number): number {\n  return n\n}\n\nexport function run() {\n  return score(1)\n}\n")
	got := treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"score"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("ts caller missing: %q", got.Text)
	}
}

func TestCodegraphMethodCallAttributesTheReceiver(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.py", "class Meter:\n    def read(self):\n        return 1\n\n    def run(self):\n        return self.read()\n")
	got := treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"read"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("method call not attributed: %q", got.Text)
	}
}

func TestCodegraphArrowFunctionScope(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "s.ts", "const run = () => {\n  return helper()\n}\n\nfunction helper() {}\n")
	got := treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("arrow scope not attributed: %q", got.Text)
	}
}

func TestCodegraphPlainInitializerKeepsEnclosingScope(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.py", "def outer():\n    value = compute()\n    return value\n\ndef compute():\n    return 1\n")
	got := treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"compute"}`)
	if got.IsError || !strings.Contains(got.Text, "call in outer") {
		t.Fatalf("plain initializer mis-scoped: %q", got.Text)
	}
}

func TestCodegraphTreeDefsUnchangedWithRefsLive(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "s.ts", "export interface Runner { run(): void }\n")
	got := treeQuery(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Runner"}`)
	if got.IsError || !strings.Contains(got.Text, "interface Runner") {
		t.Fatalf("ts defs regressed: %q", got.Text)
	}
}
