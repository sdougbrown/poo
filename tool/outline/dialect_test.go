package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/outline"
)

func TestOutlinePicksAHeaderDialectAndNamesItsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		path    string
		args    string
		want    []string
		omitted string
	}{
		{
			name:  "c++ syntax in the header",
			files: map[string]string{"api.h": "namespace api {\nclass Store {\n public:\n  void close();\n};\n}\n"},
			path:  "api.h",
			want:  []string{"c++ syntax in the header", "class Store", "method close()"},
		},
		{
			name:  "c-only syntax in the header",
			files: map[string]string{"api.h": "static inline int slot(int *restrict key);\n"},
			path:  "api.h",
			want:  []string{"c syntax in the header", "prototype slot(int *restrict key)"},
		},
		{
			name:  "sources beside the header",
			files: map[string]string{"api.h": "int slot(int key);\n", "main.c": "int main(void) { return 0; }\n"},
			path:  "api.h",
			want:  []string{"c from the sources beside it", "prototype slot(int key)"},
		},
		{
			name:  "compile_commands outranks the header and its neighbours",
			files: map[string]string{"api.h": "class Store {};\n", "main.c": "int main(void) { return 0; }\n", "compile_commands.json": `[{"file": "src/main.c"}, {"file": "third_party/x.cc"}]`},
			path:  "api.h",
			want:  []string{"c++ from compile_commands.json"},
		},
		{
			name:  "the caller's dialect wins over every signal",
			files: map[string]string{"api.h": "class Store {};\n"},
			path:  "api.h",
			args:  `{"path":"api.h","dialect":"c"}`,
			want:  []string{"c as asked"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, text := range tc.files {
				source(t, dir, name, text)
			}
			args := tc.args
			if args == "" {
				args = `{"path":"` + tc.path + `"}`
			}
			got := query(t, poo.PrepareEnv{WorkingDir: dir}, args)
			if got.IsError || strings.Contains(got.Text, "partial") {
				t.Fatalf("unexpected header outline: %q", got.Text)
			}
			for _, want := range tc.want {
				if !strings.Contains(got.Text, want) {
					t.Errorf("want %q in %q", want, got.Text)
				}
			}
		})
	}
}

func newTestTool(t *testing.T) *outline.Tool {
	t.Helper()
	return outline.New()
}

func TestTheHeaderDialectArgumentAppliesOnlyToHeaders(t *testing.T) {
	tool := newTestTool(t)
	env := poo.PrepareEnv{WorkingDir: t.TempDir()}
	if _, err := tool.Prepare([]byte(`{"path":"main.cpp","dialect":"c"}`), env); err == nil || !strings.Contains(err.Error(), "dialect") {
		t.Fatalf("a dialect on a .cpp file should be refused, got %v", err)
	}
	if _, err := tool.Prepare([]byte(`{"path":"api.h","dialect":"cobol"}`), env); err == nil || !strings.Contains(err.Error(), "auto, c or cpp") {
		t.Fatalf("an unknown dialect should be refused, got %v", err)
	}
}
