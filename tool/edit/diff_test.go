package edit_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/diff"
	"github.com/sdougbrown/poo/tool/edit"
)

// TestAnEditIncludesAUnifiedDiff covers the singular success result: the
// summary line is followed by a unified diff of the change.
func TestAnEditIncludesAUnifiedDiff(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "one\ntwo\nthree\n")

	res := call(t, edit.New(), map[string]any{"path": "a.txt", "old": "two", "new": "TWO"}, dir)
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	want := strings.Join([]string{
		"edited a.txt: 1 replacement",
		"@@ -1,3 +1,3 @@",
		" one",
		"-two",
		"+TWO",
		" three",
	}, "\n")
	if res.Text != want {
		t.Errorf("the result is\n%s\nwant\n%s", res.Text, want)
	}
}

// TestABatchEditIncludesCombinedUnifiedDiff covers the batched success
// result: one diff spans the original file and the final written file.
func TestABatchEditIncludesCombinedUnifiedDiff(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "one\ntwo\nthree\nfour\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "ONE"},
			{"old": "four", "new": "FOUR"},
		},
	}, dir)
	if res.IsError {
		t.Fatalf("the batch failed: %s", res.Text)
	}
	want := strings.Join([]string{
		"edited a.txt: 2 replacements across 2 edits",
		"@@ -1,4 +1,4 @@",
		"-one",
		"+ONE",
		" two",
		" three",
		"-four",
		"+FOUR",
	}, "\n")
	if res.Text != want {
		t.Errorf("the result is\n%s\nwant\n%s", res.Text, want)
	}
}

// TestAHugeEditTruncatesTheDiffCleanly covers the output cap: a large
// replacement keeps the summary and a bounded, cleanly truncated diff.
func TestAHugeEditTruncatesTheDiffCleanly(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&b, "line %03d\n", i)
	}
	writeFile(t, dir, "a.txt", b.String())

	replacement := strings.Repeat("replacement line\n", 200)
	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"old":  "line 050",
		"new":  replacement,
	}, dir)
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	first, diffPart, ok := strings.Cut(res.Text, "\n")
	if !ok {
		t.Fatalf("the result has no diff: %q", res.Text)
	}
	if first != "edited a.txt: 1 replacement" {
		t.Errorf("the summary is %q, want the replacement count", first)
	}
	if n := utf8.RuneCountInString(diffPart); n > diff.DefaultMaxChars {
		t.Errorf("the diff has %d runes, want at most %d", n, diff.DefaultMaxChars)
	}
	if !strings.HasSuffix(diffPart, diff.TruncatedNotice) {
		t.Errorf("the truncated diff does not end with the notice: %q", diffPart[len(diffPart)-80:])
	}
	if !strings.Contains(diffPart, "+replacement line") {
		t.Errorf("the truncated diff lost the changed lines:\n%s", diffPart)
	}
}

// TestARestrictedReadWithholdsTheEditDiff covers the read-exposure
// boundary: an edit outside the working directory still succeeds, but
// its result carries no file context when read cannot reach it.
func TestARestrictedReadWithholdsTheEditDiff(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("making the working dir: %v", err)
	}
	writeFile(t, parent, "outside.txt", "one\ntwo\nthree\n")

	raw, _ := json.Marshal(map[string]any{
		"path": "../outside.txt",
		"old":  "two",
		"new":  "TWO",
	})
	env := core.PrepareEnv{WorkingDir: dir}
	prepared, err := edit.New().Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	restricted := env
	restricted.RestrictRead = true
	res, err := edit.New().Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: restricted})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	if want := "edited ../outside.txt: 1 replacement"; res.Text != want {
		t.Errorf("the result is %q, want only the summary %q", res.Text, want)
	}
	if strings.Contains(res.Text, "@@") {
		t.Errorf("the restricted result leaked a diff: %q", res.Text)
	}
}

// TestCreatingAFileReportsLinesAndBytes covers the create result's
// counts, including singular units.
func TestCreatingAFileReportsLinesAndBytes(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: "created a.txt (0 lines, 0 bytes)"},
		{name: "one line one byte", content: "x", want: "created a.txt (1 line, 1 byte)"},
		{name: "one line with newline", content: "hello\n", want: "created a.txt (1 line, 6 bytes)"},
		{name: "two lines no trailing newline", content: "a\nb", want: "created a.txt (2 lines, 3 bytes)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			res := call(t, edit.New(), map[string]any{"path": "a.txt", "old": "", "new": tc.content}, dir)
			if res.IsError {
				t.Fatalf("the create failed: %s", res.Text)
			}
			if res.Text != tc.want {
				t.Errorf("the result is %q, want %q", res.Text, tc.want)
			}
		})
	}
}
