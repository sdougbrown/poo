package codegraph_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func treeSource(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func treeQuery(t *testing.T, env core.PrepareEnv, args string) core.ToolResult {
	t.Helper()
	tool := codegraph.New()
	p, err := tool.Prepare(json.RawMessage(args), env)
	if err != nil {
		return core.ToolResult{Text: err.Error(), IsError: true}
	}
	r, err := tool.Call(context.Background(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCodegraphPythonRefsAndCallers(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.py", "def helper():\n    return 1\n\ndef run():\n    helper()\n\nx = helper\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("python caller missing: %q", got.Text)
	}
	if strings.Contains(got.Text, "def helper") {
		t.Fatalf("callers leaked the declaration: %q", got.Text)
	}
	got = treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") || !strings.Contains(got.Text, "ref in -") {
		t.Fatalf("python refs incomplete: %q", got.Text)
	}
}

func TestCodegraphTypeScriptRefsAndCallers(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "s.ts", "export function score(n: number): number {\n  return n\n}\n\nexport function run() {\n  return score(1)\n}\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"score"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("ts caller missing: %q", got.Text)
	}
}

func TestCodegraphMethodCallAttributesTheReceiver(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.py", "class Meter:\n    def read(self):\n        return 1\n\n    def run(self):\n        return self.read()\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"read"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("method call not attributed: %q", got.Text)
	}
}

func TestCodegraphArrowFunctionScope(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "s.ts", "const run = () => {\n  return helper()\n}\n\nfunction helper() {}\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("arrow scope not attributed: %q", got.Text)
	}
}

func TestCodegraphPlainInitializerKeepsEnclosingScope(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.py", "def outer():\n    value = compute()\n    return value\n\ndef compute():\n    return 1\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"compute"}`)
	if got.IsError || !strings.Contains(got.Text, "call in outer") {
		t.Fatalf("plain initializer mis-scoped: %q", got.Text)
	}
}

func TestCodegraphTreeDefsUnchangedWithRefsLive(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "s.ts", "export interface Runner { run(): void }\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Runner"}`)
	if got.IsError || !strings.Contains(got.Text, "interface Runner") {
		t.Fatalf("ts defs regressed: %q", got.Text)
	}
}

func TestCodegraphCDefsAndCallers(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.c", "#include <stdio.h>\n\nint helper(int x) {\n    return x + 1;\n}\n\nint run(void) {\n    return helper(1);\n}\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "m.c") || !strings.Contains(got.Text, "function helper") {
		t.Fatalf("c function def missing: %q", got.Text)
	}
	got = treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("c caller missing: %q", got.Text)
	}
	if strings.Contains(got.Text, "function helper") {
		t.Fatalf("c callers leaked the declaration: %q", got.Text)
	}
}

func TestCodegraphCDeclaratorForms(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.c", "struct Meter {\n    int (*read)(void);\n    int total;\n};\n\nstatic const char *name = \"m\";\n\nint main(void) {\n    return 0;\n}\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Meter"}`)
	if got.IsError || !strings.Contains(got.Text, "struct Meter") {
		t.Fatalf("struct def missing: %q", got.Text)
	}
	got = treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"read"}`)
	if got.IsError || !strings.Contains(got.Text, "m.c") {
		t.Fatalf("field pointer declarator def missing: %q", got.Text)
	}
}

func TestCodegraphCppDefsAndScopes(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.cpp", "namespace app {\n\nclass Meter {\npublic:\n    int read();\n};\n\nint Meter::read() {\n    return 1;\n}\n\nint run() {\n    Meter m;\n    return m.read();\n}\n\n}\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Meter"}`)
	if got.IsError || !strings.Contains(got.Text, "class Meter") {
		t.Fatalf("cpp class def missing: %q", got.Text)
	}
	got = treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"read"}`)
	if got.IsError || !strings.Contains(got.Text, "call in run") {
		t.Fatalf("cpp method call not attributed: %q", got.Text)
	}
}

func TestCodegraphCppMemberDeclarations(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "shape.h", "int add(int a, int b);\nstruct point { int x; int (*callback)(int); };\n")
	treeSource(t, dir, "widget.cpp", "class Widget { public: int size() const; int value; int *data(); int (wrapped)(); };\nint Widget::size() const { return 3; }\nnamespace geo { int area(int w) { return w; } }\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","path":"."}`)
	if got.IsError {
		t.Fatal(got.Text)
	}
	for _, want := range []string{"prototype add", "struct point", "field x", "field callback", "class Widget", "method size", "field value", "method data", "method wrapped", "function size", "namespace geo", "function area"} {
		if strings.Count(got.Text, want) != 1 {
			t.Errorf("want exactly one %q in %q", want, got.Text)
		}
	}
	for _, unwanted := range []string{"method x", "method callback", "method value", "field size", "field data", "field wrapped"} {
		if strings.Contains(got.Text, unwanted) {
			t.Errorf("unexpected %q in %q", unwanted, got.Text)
		}
	}
}

func TestCodegraphCStructAndHeaderDeclarations(t *testing.T) {
	dir := t.TempDir()
	source := "typedef struct point { int x; int (*callback)(int); } point;\nint add(int a, int b);\n#define LIMIT 3\n"
	treeSource(t, dir, "shape.c", source)
	treeSource(t, dir, "shape.h", source)
	for _, file := range []string{"shape.c", "shape.h"} {
		got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","path":"`+file+`"}`)
		if got.IsError {
			t.Fatal(got.Text)
		}
		for _, want := range []string{"struct point", "field x", "field callback", "type point", "prototype add", "macro LIMIT"} {
			if strings.Count(got.Text, want) != 1 {
				t.Errorf("%s: want exactly one %q in %q", file, want, got.Text)
			}
		}
		if strings.Contains(got.Text, "method ") {
			t.Errorf("%s: unexpected method in %q", file, got.Text)
		}
	}
}

func TestCodegraphHeaderReadsAsCpp(t *testing.T) {
	dir := t.TempDir()
	treeSource(t, dir, "m.h", "class Widget {\npublic:\n    void draw();\n};\n")
	got := treeQuery(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Widget"}`)
	if got.IsError || !strings.Contains(got.Text, "class Widget") {
		t.Fatalf("header class def missing: %q", got.Text)
	}
}
