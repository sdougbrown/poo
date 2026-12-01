package outline_test

import (
	"os"
	"path/filepath"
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

func TestTheHeaderDialectArgumentAppliesOnlyToHeaders(t *testing.T) {
	tool := outline.New()
	env := poo.PrepareEnv{WorkingDir: t.TempDir()}
	if _, err := tool.Prepare([]byte(`{"path":"main.cpp","dialect":"c"}`), env); err == nil || !strings.Contains(err.Error(), "dialect") {
		t.Fatalf("a dialect on a .cpp file should be refused, got %v", err)
	}
	if _, err := tool.Prepare([]byte(`{"path":"api.h","dialect":"cobol"}`), env); err == nil || !strings.Contains(err.Error(), "auto, c or cpp") {
		t.Fatalf("an unknown dialect should be refused, got %v", err)
	}
}

func TestHeaderDialectFallsBackAndSaysWhichWay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		path  string
		want  string
	}{
		{
			name:  "both dialects appear",
			files: map[string]string{"api.h": "namespace api {\nint slot(int *restrict key);\n}\n"},
			path:  "api.h",
			want:  "ambiguous: both dialects appear",
		},
		{
			name:  "nothing names the dialect",
			files: map[string]string{"api.h": "int slot(int key);\n"},
			path:  "api.h",
			want:  "no evidence: assumed",
		},
		{
			name:  "the build description sits above the header",
			files: map[string]string{"include/api.h": "int slot(int key);\n", "compile_commands.json": `[{"file": "src/main.c"}]`},
			path:  "include/api.h",
			want:  "c from compile_commands.json",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, text := range tc.files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
					t.Fatal(err)
				}
				source(t, dir, name, text)
			}
			got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"`+tc.path+`"}`)
			if got.IsError || !strings.Contains(got.Text, tc.want) {
				t.Fatalf("want %q in %q", tc.want, got.Text)
			}
		})
	}
}

// A path whose ancestors hold no build description must end the walk, not run it forever.
func TestTheBuildDescriptionWalkEndsAtTheRoot(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "api.h", "int slot(int key);\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"api.h"}`)
	if got.IsError || !strings.Contains(got.Text, "no evidence: assumed") {
		t.Fatalf("want the walk to end and report its assumption, got %q", got.Text)
	}
}
