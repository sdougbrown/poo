package patch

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
)

// TestAnUpdateIncludesAUnifiedDiff covers the successful update result:
// the summary line is followed by the file's unified diff section.
func TestAnUpdateIncludesAUnifiedDiff(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "one\ntwo\nthree\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@
 two
-three
+THREE
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	want := strings.Join([]string{
		"applied patch: update a.txt",
		"--- a.txt",
		"+++ a.txt",
		"@@ -1,3 +1,3 @@",
		" one",
		" two",
		"-three",
		"+THREE",
	}, "\n")
	if res.Text != want {
		t.Errorf("the result is\n%s\nwant\n%s", res.Text, want)
	}
	if got := readFile(t, filepath.Join(dir, "a.txt")); got != "one\ntwo\nTHREE\n" {
		t.Errorf("the file holds %q, want the update", got)
	}
}

// bigUpdate renders an update section that replaces n lines, enough to
// produce a diff larger than a small preview.
func bigUpdate(path string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*** Update File: %s\n@@\n", path)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "-old-%03d\n", i)
	}
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "+new-%03d\n", i)
	}
	return b.String()
}

// TestAMultiFilePatchSharesTheDiffCap covers the shared cap: two large
// update diffs are appended in order, the second truncates, and the
// appended sections stay within 3000 runes.
func TestAMultiFilePatchSharesTheDiffCap(t *testing.T) {
	dir := t.TempDir()
	var file strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&file, "old-%03d\n", i)
	}
	writeFile(t, dir, "a.txt", file.String())
	writeFile(t, dir, "b.txt", file.String())

	doc := "*** Begin Patch\n" + bigUpdate("a.txt", 80) + bigUpdate("b.txt", 80)
	res := call(t, doc, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	first := "applied patch: update a.txt; update b.txt"
	if !strings.HasPrefix(res.Text, first+"\n") {
		t.Fatalf("the result does not start with the summary: %q", res.Text)
	}
	diffPart := strings.TrimPrefix(res.Text, first+"\n")
	if n := utf8.RuneCountInString(diffPart); n > diff.DefaultMaxChars {
		t.Errorf("the appended diffs have %d runes, want at most %d", n, diff.DefaultMaxChars)
	}
	for _, want := range []string{"--- a.txt\n+++ a.txt", "--- b.txt\n+++ b.txt", diff.TruncatedNotice} {
		if !strings.Contains(diffPart, want) {
			t.Errorf("the appended diffs do not contain %q:\n%s", want, diffPart)
		}
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		var wantFile strings.Builder
		for i := 0; i < 80; i++ {
			fmt.Fprintf(&wantFile, "new-%03d\n", i)
		}
		if got := readFile(t, filepath.Join(dir, name)); got != wantFile.String() {
			t.Errorf("%s holds %q, want the updated content", name, got)
		}
	}
}

// TestARestrictedReadWithholdsThePatchDiff covers the read-exposure
// boundary: an update outside the working directory still succeeds, but
// its result carries no file diff when read cannot reach it.
func TestARestrictedReadWithholdsThePatchDiff(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("making the working dir: %v", err)
	}
	writeFile(t, parent, "outside.txt", "one\ntwo\nthree\n")

	doc := `*** Begin Patch
*** Update File: ../outside.txt
@@
 two
-three
+THREE
`
	raw, _ := json.Marshal(map[string]any{"patch": doc})
	env := core.PrepareEnv{WorkingDir: dir}
	prepared, err := New().Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	restricted := env
	restricted.RestrictRead = true
	res, err := New().Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: restricted})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	if want := "applied patch: update ../outside.txt"; res.Text != want {
		t.Errorf("the result is %q, want only the summary %q", res.Text, want)
	}
	if strings.Contains(res.Text, "---") {
		t.Errorf("the restricted result leaked a diff: %q", res.Text)
	}
}
