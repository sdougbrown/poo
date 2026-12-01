package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestOutlineReturnsPolyglotDeclarationsWithoutBodies(t *testing.T) {
	for _, tc := range []struct {
		file, text string
		rows       []string
		body       string
	}{
		{
			file: "service.py",
			text: "class Service:\n    @cached\n    def lookup(self, key):\n        return secret_lookup(key)\n",
			rows: []string{"1-4 class Service", "  2-4 method lookup(self, key)"},
			body: "secret_lookup",
		},
		{
			file: "service.ts",
			text: "export function add(n: number) {\n  return secret_sum(n);\n}\n\nexport const double = (n: number) => n * 2;\n",
			rows: []string{"1-3 function add(n: number)", "5-5 function double(n: number)"},
			body: "secret_sum",
		},
		{
			file: "view.tsx",
			text: "export function App() {\n  return <main>Hidden markup</main>;\n}\n",
			rows: []string{"1-3 function App()"},
			body: "Hidden markup",
		},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			source(t, dir, tc.file, tc.text)
			got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"`+tc.file+`"}`)
			if got.IsError || strings.Contains(got.Text, "partial") || strings.Contains(got.Text, tc.body) {
				t.Fatalf("unexpected outline: %q", got.Text)
			}
			_, rows, _ := strings.Cut(got.Text, "\n")
			if rows != strings.Join(tc.rows, "\n") {
				t.Fatalf("got %q, want %q", rows, tc.rows)
			}
		})
	}
}

func TestOutlineIncludesTheDeclarationAtADecoratorButNotItsSibling(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "service.py", "class Service:\n    @cached\n    def lookup(self, key):\n        return key\n    def cancel(self):\n        pass\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"service.py","line":2}`)
	if got.IsError || !strings.Contains(got.Text, "class Service") || !strings.Contains(got.Text, "method lookup") || strings.Contains(got.Text, "cancel") {
		t.Fatalf("want the class and decorated method only, got %q", got.Text)
	}
}

func TestOutlinePreservesDeclarationsBeforeASyntaxErrorAndRereadsEdits(t *testing.T) {
	dir := t.TempDir()
	env := poo.PrepareEnv{WorkingDir: dir}
	source(t, dir, "service.py", "def lookup():\n    return 1\n\ndef broken(\n")
	args := `{"path":"service.py"}`
	got := query(t, env, args)
	if got.IsError || !strings.Contains(got.Text, "1-2 function lookup()") || !strings.Contains(got.Text, "partial") {
		t.Fatalf("want recovered declaration and partial warning, got %q", got.Text)
	}
	source(t, dir, "service.py", "def fetch():\n    return 1\n")
	got = query(t, env, args)
	if got.IsError || !strings.Contains(got.Text, "1-2 function fetch()") || strings.Contains(got.Text, "lookup") || strings.Contains(got.Text, "partial") {
		t.Fatalf("want the updated declaration and no warning, got %q", got.Text)
	}
}
