package gosymbols_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/gosymbols"
)

func source(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func query(t *testing.T, env poo.PrepareEnv, args string) poo.ToolResult {
	t.Helper()
	tool := gosymbols.New()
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
	if got.IsError || !strings.Contains(got.Text, "3-5") || !strings.Contains(got.Text, "Reserve") || strings.Contains(got.Text, "Cancel") || strings.Contains(got.Text, "elsewhere.go") {
		t.Fatalf("got %q, want only the declaration spanning physical lines 3–5", got.Text)
	}
}

func TestReferencesFollowGenericMethodAcrossFilesButNotSameName(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\ntype Slots[T any] struct{}\nfunc (Slots[T]) Reserve() {}\ntype Other struct{}\nfunc (Other) Reserve() {}\n")
	source(t, dir, "caller.go", "package schedule\nfunc run() {\n\tSlots[int]{}.Reserve()\n\tOther{}.Reserve()\n}\n")
	source(t, dir, "slots_test.go", "package schedule\nfunc example() { Slots[string]{}.Reserve() }\n")
	source(t, dir, "excluded.go", "//go:build poo_gosymbols_impossible\n\npackage schedule\nfunc ignored() { Slots[int]{}.Reserve() }\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"slots.go","mode":"references","line":3,"column":18}`)
	if got.IsError || !strings.Contains(got.Text, "caller.go:3:") || !strings.Contains(got.Text, "slots_test.go:2:") || strings.Contains(got.Text, "caller.go:4:") || strings.Contains(got.Text, "excluded.go:") || strings.Contains(got.Text, "partial") {
		t.Fatalf("got %q, want the two statically resolved uses", got.Text)
	}
}

func TestReferencesExcludeCgoFiles(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\nfunc Reserve() {}\nfunc run() { Reserve() }\n")
	source(t, dir, "native.go", "package schedule\nimport \"C\"\nfunc native() { Reserve() }\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	got := query(t, env, `{"path":"slots.go","mode":"references","line":2,"column":6}`)
	if got.IsError || !strings.Contains(got.Text, "slots.go:3:") || strings.Contains(got.Text, "native.go:") || strings.Contains(got.Text, "partial") {
		t.Fatalf("got %q, want only the non-cgo use", got.Text)
	}
}

func TestReferencesReportPartialAnalysisWithoutLoadingImports(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\nimport \"fmt\"\nfunc Reserve() {}\nfunc run() { Reserve(); fmt.Println(1) }\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"slots.go","mode":"references","line":3,"column":6}`)
	if got.IsError || !strings.Contains(got.Text, "slots.go:4:") || !strings.Contains(got.Text, "partial") {
		t.Fatalf("got %q, want a resolved use and a partial warning", got.Text)
	}
}

func TestProtectedSourceIsNeverReportedAndReferencesArePartial(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\nfunc Reserve() {}\n")
	source(t, dir, "secret.go", "package schedule\nfunc Hidden() { Reserve() }\n")
	env := poo.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(dir, "secret.go")}}
	if got := query(t, env, `{"path":"secret.go"}`); !got.IsError || strings.Contains(got.Text, "Hidden") {
		t.Fatalf("protected outline: %+v", got)
	}
	got := query(t, env, `{"path":"slots.go","mode":"references","line":2,"column":6}`)
	if got.IsError || !strings.Contains(got.Text, "partial") || strings.Contains(got.Text, "secret.go") {
		t.Fatalf("protected references: %+v", got)
	}
}

func TestOutlineFitsObservationCapEvenWithLongPath(t *testing.T) {
	dir := t.TempDir()
	name := strings.Repeat("å", 80) + ".go"
	source(t, dir, name, "package schedule\nfunc Reserve() {}\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	tool := gosymbols.New()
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
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"link/secret.go"}`)
	if !got.IsError || strings.Contains(got.Text, "Hidden") {
		t.Fatalf("outside outline: %+v", got)
	}
}
