package outline_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/outline"
)

func source(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func query(t *testing.T, env poo.PrepareEnv, args string) poo.ToolResult {
	t.Helper()
	tool := outline.New()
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

func TestOutlineFindsDeclarationOverlappingPhysicalLine(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\n//line elsewhere.go:99\nfunc Reserve() {\n\tprintln(1)\n}\nfunc Cancel() {}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"slots.go","line":4}`)
	if got.IsError || !strings.Contains(got.Text, "3-5 func Reserve()") || strings.Contains(got.Text, "Cancel") || strings.Contains(got.Text, "elsewhere.go") || strings.Contains(got.Text, "println") {
		t.Fatalf("got %q, want only the declaration spanning physical lines 3–5", got.Text)
	}
}

func TestOutlineRespectsProtectedPaths(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "secret.py", "def hidden(): pass\n")
	env := poo.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(dir, "secret.py")}}
	if got := query(t, env, `{"path":"secret.py"}`); !got.IsError || strings.Contains(got.Text, "hidden") {
		t.Fatalf("protected outline: %+v", got)
	}
}

func TestOutlineFitsObservationCapEvenWithLongPath(t *testing.T) {
	dir := t.TempDir()
	name := strings.Repeat("å", 80) + ".go"
	source(t, dir, name, "package schedule\nfunc Reserve() {}\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	tool := outline.New()
	raw, err := json.Marshal(map[string]string{"path": name})
	if err != nil {
		t.Fatal(err)
	}
	p, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tool.Call(context.Background(), p, poo.ToolEnv{
		PrepareEnv: env, Settings: poo.ToolSettings{ObservationCapChars: 60},
	})
	if err != nil || got.IsError || !utf8.ValidString(got.Text) || utf8.RuneCountInString(got.Text) > 60 {
		t.Fatalf("outline should fit the cap without splitting a character: %+v, %v", got, err)
	}
}

func TestOutlineRefusesSymlinkOutsideWorkingDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	source(t, outside, "secret.go", "package schedule\nfunc Hidden() {}\n")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	got := query(t, poo.PrepareEnv{WorkingDir: dir, RestrictRead: true}, `{"path":"link/secret.go"}`)
	if !got.IsError || strings.Contains(got.Text, "Hidden") {
		t.Fatalf("outside outline: %+v", got)
	}
}

func TestOutlineElidesRowsUnderTheObservationCap(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\n\nfunc Alpha() {}\n\nfunc Beta() {}\n\nfunc Gamma() {}\n\nfunc Delta() {}\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	tool := outline.New()
	p, err := tool.Prepare([]byte(`{"path":"slots.go"}`), env)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tool.Call(context.Background(), p, poo.ToolEnv{
		PrepareEnv: env, Settings: poo.ToolSettings{ObservationCapChars: 100},
	})
	if err != nil || got.IsError {
		t.Fatalf("call: %+v, %v", got, err)
	}
	if !strings.Contains(got.Text, "func Alpha()") || !strings.Contains(got.Text, "[more results elided]") {
		t.Fatalf("want the first rows and the elision notice, got %q", got.Text)
	}
	if strings.Contains(got.Text, "func Delta()") {
		t.Fatalf("the last row should be elided under the cap, got %q", got.Text)
	}
	if n := utf8.RuneCountInString(got.Text); n > 100 {
		t.Fatalf("output holds %d characters, over the 100-character cap: %q", n, got.Text)
	}
}
