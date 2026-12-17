package codegraph_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func TestSemanticSharedDeclarationLine(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "same.go", "package app\nfunc First() {}; func NeedleSecond() {}\n")
	e := &fakeEmbedder{}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle second"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError || !strings.Contains(r.Text, "NeedleSecond") || len(e.texts) != 3 || !strings.Contains(e.texts[1], "NeedleSecond") {
		t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
	}
}

func TestSemanticMultilineDecorator(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "decorated.py", "# uniquecomment\n@decorator(\n    uniqueoption=\")\",\n)\ndef worker():\n    pass\n")
	for _, word := range []string{"uniquecomment", "uniqueoption"} {
		t.Run(word, func(t *testing.T) {
			e := &fakeEmbedder{}
			env := core.PrepareEnv{WorkingDir: dir}
			tool := codegraph.New().WithEmbedder(e)
			p, err := tool.Prepare(jsonArgs(fmt.Sprintf(`{"verb":"semantic","symbol":%q}`, word)), env)
			if err != nil {
				t.Fatal(err)
			}
			r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
			if err != nil || r.IsError || !strings.Contains(r.Text, "worker") || len(e.texts) != 2 || !strings.Contains(e.texts[1], word) {
				t.Fatalf("result %q, texts %q, error %v", r.Text, e.texts, err)
			}
		})
	}
}

func TestSemanticUnusableContextLimit(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "x.go", "package app\nfunc Needle() {}\n")
	for _, limit := range []int{1, 64} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			e := &limitedEmbedder{limit: limit}
			env := core.PrepareEnv{WorkingDir: dir}
			tool := codegraph.New().WithEmbedder(e)
			p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
			if err != nil {
				t.Fatal(err)
			}
			r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
			if err != nil || !r.IsError || !strings.Contains(r.Text, "context_limit") || !strings.Contains(r.Text, fmt.Sprint(limit)) || len(e.texts) != 0 {
				t.Fatalf("result %+v, texts %q, error %v", r, e.texts, err)
			}
		})
	}
}

func TestSemanticPrefersProductionFilesOnRankTies(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 100; i++ {
		source(t, dir, fmt.Sprintf("a%03d_test.go", i), "package app\nfunc Needle() {}\n")
	}
	source(t, dir, "z.go", "package app\nfunc Needle() {}\n")
	e := &fakeEmbedder{}
	env := core.PrepareEnv{WorkingDir: dir}
	tool := codegraph.New().WithEmbedder(e)
	p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil || r.IsError || !strings.Contains(r.Text, "z.go") || len(e.texts) != 101 {
		t.Fatalf("result %q, texts %d, error %v", r.Text, len(e.texts), err)
	}
}

func TestSemanticTestFileConventions(t *testing.T) {
	for _, path := range []string{"a_test.go", "a.test.js", "a.spec.ts", "test_a.py", "a_test.py", "test/a.go", "tests/a.go", "__tests__/a.go", "testdata/a.go"} {
		t.Run(path, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o700); err != nil {
				t.Fatal(err)
			}
			body := "package app\nfunc Needle() {}\n"
			if strings.HasSuffix(path, ".py") {
				body = "def needle():\n    pass\n"
			} else if strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".ts") {
				body = "function needle() {}\n"
			}
			source(t, dir, path, body)
			source(t, dir, "z.go", "package app\nfunc Needle() {}\n")
			e := &fakeEmbedder{}
			env := core.PrepareEnv{WorkingDir: dir}
			tool := codegraph.New().WithEmbedder(e)
			p, err := tool.Prepare(jsonArgs(`{"verb":"semantic","symbol":"needle"}`), env)
			if err != nil {
				t.Fatal(err)
			}
			r, err := tool.Call(t.Context(), p, core.ToolEnv{PrepareEnv: env})
			if err != nil || r.IsError || !strings.Contains(r.Text, path) || !strings.Contains(r.Text, "z.go") || strings.Index(r.Text, "z.go") > strings.Index(r.Text, path) {
				t.Fatalf("result %q, error %v", r.Text, err)
			}
		})
	}
}
