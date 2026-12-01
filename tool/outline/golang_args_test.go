package outline_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

func TestOutlineListsGoTypesVariablesAndConstants(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\n\ntype Slot struct{}\n\nvar limit = 4\n\nconst (\n\tModeFast = 1\n)\n\nfunc Reserve() {}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"slots.go"}`)
	if got.IsError || strings.Contains(got.Text, "partial") {
		t.Fatalf("unexpected Go outline: %q", got.Text)
	}
	_, rows, _ := strings.Cut(got.Text, "\n")
	want := "3-3 type Slot\n5-5 var limit\n8-8 const ModeFast\n11-11 func Reserve()"
	if rows != want {
		t.Fatalf("got rows %q, want %q", rows, want)
	}
}

func TestOutlineNarrowsToTheDeclarationsBetweenTheRequestedLines(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "slots.go", "package schedule\n\nfunc First() {}\n\nfunc Second() {\n\tprintln(1)\n}\n\nfunc Third() {}\n")
	got := query(t, poo.PrepareEnv{WorkingDir: dir}, `{"path":"slots.go","line":5,"end_line":8}`)
	if got.IsError || !strings.Contains(got.Text, "5-7 func Second()") || strings.Contains(got.Text, "First") || strings.Contains(got.Text, "Third") {
		t.Fatalf("want only the declaration overlapping lines 5-8, got %q", got.Text)
	}
}

func TestOutlineRefusesArgumentsThatNameNothingItCanRead(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "notes.txt", "func NotGo() {}\n")
	source(t, dir, "slots.go", "package schedule\n")
	env := poo.PrepareEnv{WorkingDir: dir}
	for _, tc := range []struct{ name, args, want string }{
		{"empty path", `{"path":""}`, "path is required"},
		{"line zero", `{"path":"slots.go","line":0}`, "positive line"},
		{"end before start", `{"path":"slots.go","line":9,"end_line":4}`, "positive line"},
		{"end without start", `{"path":"slots.go","end_line":4}`, "positive line"},
		{"unknown extension", `{"path":"notes.txt"}`, "unsupported source file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := query(t, env, tc.args); !got.IsError || !strings.Contains(got.Text, tc.want) {
				t.Fatalf("want %q, got %+v", tc.want, got)
			}
		})
	}
}
