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

func source(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func query(t *testing.T, env poo.PrepareEnv, args string) poo.ToolResult {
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

func TestCodegraphFindsDefsAndDistinguishesKinds(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\ntype Store struct{}\n\nfunc (s *Store) Save() {}\n\nfunc Load() {}\n\nconst StoreLimit = 3\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Store"}`)
	if got.IsError || !strings.Contains(got.Text, "a.go:3-3 type Store") {
		t.Fatalf("type def missing: %q", got.Text)
	}
	got = query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Save"}`)
	if got.IsError || !strings.Contains(got.Text, "method Save") {
		t.Fatalf("method def missing: %q", got.Text)
	}
	got = query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"StoreLimit"}`)
	if got.IsError || !strings.Contains(got.Text, "const StoreLimit") {
		t.Fatalf("const def missing: %q", got.Text)
	}
}

func TestCodegraphCallersNamesTheEnclosingFunction(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nfunc helper() {}\n\nfunc Run() {\n\thelper()\n\thelper()\n}\n\nfunc init() {\n\thelper()\n}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in Run") {
		t.Fatalf("caller in Run missing: %q", got.Text)
	}
	if !strings.Contains(got.Text, "call in init") {
		t.Fatalf("call site in init missing: %q", got.Text)
	}
	if strings.Contains(got.Text, "func helper") {
		t.Fatalf("callers leaked the declaration: %q", got.Text)
	}
}

func TestCodegraphRefsSkipTheDeclarationSite(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\ntype T struct{}\n\nfunc use() T { return T{} }\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"T"}`)
	if got.IsError || strings.Contains(got.Text, "func T") || strings.Contains(got.Text, "type T") {
		t.Fatalf("refs leaked the declaration: %q", got.Text)
	}
	if !strings.Contains(got.Text, "ref in use") {
		t.Fatalf("the use in use is missing: %q", got.Text)
	}
}

func TestCodegraphFlagsStringMentions(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nvar note = \"call helper here\"\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "in string literal") {
		t.Fatalf("string mention not flagged: %q", got.Text)
	}
}

func TestCodegraphDefsReachTreeLanguages(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "m.py", "class Meter:\n    def read(self):\n        return 1\n")
	source(t, dir, "s.ts", "export function score(n: number): number { return n }\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Meter"}`)
	if got.IsError || !strings.Contains(got.Text, "m.py") || !strings.Contains(got.Text, "class Meter") {
		t.Fatalf("python class def missing: %q", got.Text)
	}
	got = query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"score"}`)
	if got.IsError || !strings.Contains(got.Text, "s.ts") || !strings.Contains(got.Text, "function score") {
		t.Fatalf("ts function def missing: %q", got.Text)
	}
}

func TestCodegraphPathNarrowsToOneFile(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nfunc Target() {}\n")
	source(t, dir, "b.go", "package app\n\nfunc Target() {}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Target","path":"a.go"}`)
	if got.IsError || strings.Contains(got.Text, "b.go") || !strings.Contains(got.Text, "a.go") {
		t.Fatalf("path filter failed: %q", got.Text)
	}
}

func TestCodegraphPreparesLikeTheFileTools(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "secret.go", "package app\n\nfunc Hidden() {}\n")
	env := poo.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(dir, "secret.go")}}
	got := query(t, env, `{"verb":"defs","symbol":"Hidden"}`)
	if got.IsError || strings.Contains(got.Text, "func Hidden") {
		t.Fatalf("protected file searched: %q", got.Text)
	}
	if !strings.Contains(got.Text, "protected file skipped") {
		t.Fatalf("protected skip not disclosed: %q", got.Text)
	}
	if got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"nope","symbol":"x"}`); !got.IsError {
		t.Fatalf("bad verb accepted: %q", got.Text)
	}
	if got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs"}`); !got.IsError {
		t.Fatalf("missing symbol accepted: %q", got.Text)
	}
}

func TestCodegraphBadArgsAreRejected(t *testing.T) {
	dir := t.TempDir()
	if got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"x","extra":1}`); !got.IsError {
		t.Fatalf("unknown argument accepted: %q", got.Text)
	}
}
