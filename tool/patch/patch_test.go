package patch_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/tool/patch"
)

// call prepares and runs a patch in dir, returning the result.
func call(t *testing.T, doc string, dir string) poo.ToolResult {
	t.Helper()
	tool := patch.New()
	raw, err := json.Marshal(map[string]any{"patch": doc})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	prepared, err := tool.Prepare(raw, poo.PrepareEnv{WorkingDir: dir})
	if err != nil {
		return poo.ToolResult{Text: err.Error(), IsError: true}
	}
	res, err := tool.Call(t.Context(), prepared, poo.ToolEnv{PrepareEnv: poo.PrepareEnv{WorkingDir: dir}})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	return res
}

// json is imported for the marshal above.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// readFile reads a file, failing the test when it is missing.
func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(content)
}

// TestAnUpdateRewritesAndInserts covers the single-file hunk: the
// context anchors the place, removed lines leave, added lines land.
func TestAnUpdateRewritesAndInserts(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.go", "package main\n\nfunc main() {\n}\n")

	res := call(t, `*** Begin Patch
*** Update File: a.go
@@ func main() {
+	if true {
+		return
+	}
 }
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	want := "package main\n\nfunc main() {\n\tif true {\n\t\treturn\n\t}\n}\n"
	if got := readFile(t, path); got != want {
		t.Errorf("the file holds %q, want %q", got, want)
	}
}

// TestAMultiFilePatchIsAllOrNothing covers the transaction: a patch
// whose second file fails writes neither file.
func TestAMultiFilePatchIsAllOrNothing(t *testing.T) {
	dir := t.TempDir()
	a := writeFile(t, dir, "a.txt", "one\n")
	b := writeFile(t, dir, "b.txt", "two\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@ one
+ONE
*** Update File: b.txt
@@ three
+THREE
`, dir)
	if !res.IsError {
		t.Fatalf("the patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "section 2") || !strings.Contains(res.Text, "no file was changed") {
		t.Errorf("the error is %q, want it to name the failed section and the untouched files", res.Text)
	}
	if got := readFile(t, a); got != "one\n" {
		t.Errorf("a.txt holds %q, want it untouched", got)
	}
	if got := readFile(t, b); got != "two\n" {
		t.Errorf("b.txt holds %q, want it untouched", got)
	}
}

// TestAnInsertIsAPlusOnlyHunk covers the pure insertion: context above,
// the new lines, no removed lines.
func TestAnInsertIsAPlusOnlyHunk(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "first\nlast\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@ first
+middle
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "first\nmiddle\nlast\n" {
		t.Errorf("the file holds %q, want the inserted line", got)
	}
}

// TestAnAmbiguousHunkIsRefused covers the hunk whose context matches
// more than one place: the tool refuses rather than guessing.
func TestAnAmbiguousHunkIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "x\ny\nx\ny\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@ x
+X
`, dir)
	if !res.IsError {
		t.Fatalf("the patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "matches 2 places") {
		t.Errorf("the error is %q, want it to name the ambiguity", res.Text)
	}
	if got := readFile(t, path); got != "x\ny\nx\ny\n" {
		t.Errorf("the file holds %q, want it untouched", got)
	}
}

// TestAMissingHunkContextIsRefused covers the stale picture: the
// context is not in the file, the refusal says to re-read.
func TestAMissingHunkContextIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@ stale anchor
+X
`, dir)
	if !res.IsError {
		t.Fatalf("the patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "not found") || !strings.Contains(res.Text, "re-read") {
		t.Errorf("the error is %q, want it to say the context was not found and to re-read", res.Text)
	}
	if got := readFile(t, path); got != "one\n" {
		t.Errorf("the file holds %q, want it untouched", got)
	}
}

// TestAnAddAndADelete covers the file-level sections: create and remove
// in one patch.
func TestAnAddAndADelete(t *testing.T) {
	dir := t.TempDir()
	gone := writeFile(t, dir, "old.txt", "dust\n")

	res := call(t, `*** Begin Patch
*** Add File: new.txt
+created
*** Delete File: old.txt
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	if got := readFile(t, filepath.Join(dir, "new.txt")); got != "created\n" {
		t.Errorf("new.txt holds %q, want the added text", got)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("old.txt still exists: %v", err)
	}
}

// TestAMoveRenamesAndUpdate covers the Move to marker.
func TestAMoveRenamesAndUpdate(t *testing.T) {
	dir := t.TempDir()
	old := writeFile(t, dir, "old.txt", "keep\n")

	res := call(t, `*** Begin Patch
*** Update File: old.txt
*** Move to: new.txt
@@
-keep
+kept
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	if got := readFile(t, filepath.Join(dir, "new.txt")); got != "kept\n" {
		t.Errorf("new.txt holds %q, want the updated text", got)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old.txt still exists: %v", err)
	}
}

// TestPrepareRefusesMalformedPatches covers the parser's loud
// refusals: duplicate paths, empty hunks, unparseable lines.
func TestPrepareRefusesMalformedPatches(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"no sections":      "just prose\n",
		"duplicate path":   "*** Add File: a.txt\n+x\n*** Add File: a.txt\n+y\n",
		"update no hunks":  "*** Update File: a.txt\n",
		"update no change": "*** Update File: a.txt\n@@ one\n one\n",
		"stray line":       "not a section\n",
		"add exists":       "*** Add File: a.txt\n+x\n",
	}
	writeFile(t, dir, "a.txt", "one\n")
	for name, doc := range cases {
		tool := patch.New()
		raw, _ := json.Marshal(map[string]any{"patch": doc})
		prepared, err := tool.Prepare(raw, poo.PrepareEnv{WorkingDir: dir})
		if err == nil {
			res, cerr := tool.Call(t.Context(), prepared, poo.ToolEnv{PrepareEnv: poo.PrepareEnv{WorkingDir: dir}})
			if cerr != nil {
				t.Errorf("%s: the call errored instead of refusing: %v", name, cerr)
			} else if !res.IsError {
				t.Errorf("%s: the patch succeeded, want a refusal", name)
			}
			continue
		}
		if !strings.Contains(err.Error(), "patch:") {
			t.Errorf("%s: the error is %q, want it to name the tool", name, err.Error())
		}
	}
	// The add-exists case must be a Call refusal, not a Prepare one: it
	// reads the disk.
	if _, err := patch.New().Prepare([]byte(`{"patch":"*** Add File: a.txt\n+x\n"}`), poo.PrepareEnv{WorkingDir: dir}); err != nil {
		t.Errorf("add exists: the prepare refused before the disk read: %v", err)
	}
}

// TestACreateWriteHasTheFileMode covers the mode a created file gets.
func TestACreateWriteHasTheFileMode(t *testing.T) {
	dir := t.TempDir()
	res := call(t, `*** Begin Patch
*** Add File: a.txt
+x
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	info, err := os.Stat(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != fileio.FileMode {
		t.Errorf("the mode is %v, want %v", info.Mode().Perm(), fileio.FileMode)
	}
}
