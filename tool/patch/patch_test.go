package patch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/fileio"
)

// call prepares and runs a patch in dir, returning the result.
func call(t *testing.T, doc string, dir string) core.ToolResult {
	t.Helper()
	tool := New()
	env := core.PrepareEnv{WorkingDir: dir}
	if strings.Contains(doc, "RESTRICT_PATCH") {
		env.RestrictPatch = true
	}
	raw, err := json.Marshal(map[string]any{"patch": doc})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		return core.ToolResult{Text: err.Error(), IsError: true}
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: env})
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

func TestContextOnlyHunkNamesTheFix(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\ntwo\n")
	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@ one
+new
@@ two
`, dir)
	if !res.IsError || !strings.Contains(res.Text, "add a + or - line") || !strings.Contains(res.Text, "any update section left empty") {
		t.Fatalf("want a refusal with retry instructions, got %q", res.Text)
	}
	if got := readFile(t, path); got != "one\ntwo\n" {
		t.Fatalf("file holds %q after rejected patch", got)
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
		tool := New()
		raw, _ := json.Marshal(map[string]any{"patch": doc})
		prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
		if err == nil {
			res, cerr := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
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
	if _, err := New().Prepare([]byte(`{"patch":"*** Add File: a.txt\n+x\n"}`), core.PrepareEnv{WorkingDir: dir}); err != nil {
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
	if runtime.GOOS != "windows" && info.Mode().Perm() != fileio.FileMode {
		t.Errorf("the mode is %v, want %v", info.Mode().Perm(), fileio.FileMode)
	}
}

// TestAMoveToAnExistingFileIsRefused covers the move whose destination
// exists: a rename cannot overwrite a file no hunk matched, and the
// source is untouched when it is refused.
func TestAMoveToAnExistingFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "old.txt", "keep\n")
	writeFile(t, dir, "new.txt", "mine\n")

	res := call(t, `*** Begin Patch
*** Update File: old.txt
*** Move to: new.txt
@@
-keep
+kept
`, dir)
	if !res.IsError {
		t.Fatalf("the move succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "move destination") {
		t.Errorf("the error is %q, want it to name the destination", res.Text)
	}
	if got := readFile(t, src); got != "keep\n" {
		t.Errorf("old.txt holds %q, want it untouched", got)
	}
	got := readFile(t, filepath.Join(dir, "new.txt"))
	if got != "mine\n" {
		t.Errorf("new.txt holds %q, want it untouched", got)
	}
}

// TestTrailingContentAfterEndPatchIsRefused covers the patch whose end
// marker holds prose after it: it is refused, not silently dropped.
func TestTrailingContentAfterEndPatchIsRefused(t *testing.T) {
	dir := t.TempDir()
	res := call(t, `*** Begin Patch
*** Add File: a.txt
+x
*** End Patch
The patch above fixes the timeout.`, dir)
	if !res.IsError {
		t.Fatalf("the trailing patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "after *** End Patch") {
		t.Errorf("the error is %q, want it to name the trailing lines", res.Text)
	}
}

// TestAPatchPreservesCRLFEndings covers the file written with CRLF
// endings: hunks change their lines, the endings stay.
func TestAPatchPreservesCRLFEndings(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\r\ntwo\r\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@
 one
-two
+TWO
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	got := readFile(t, path)
	if got != "one\r\nTWO\r\n" {
		t.Errorf("the file holds %q, want the CRLF endings kept", got)
	}
}

// TestAPatchRespectsItsOwnRestrictSetting covers the patch tool's
// reach: RestrictPatch confines it, and the edit flag does not.
func TestAPatchRespectsItsOwnRestrictSetting(t *testing.T) {
	dir := t.TempDir()
	doc := `*** Add File: ../outside.txt
+x
`
	tool := New()
	raw, _ := json.Marshal(map[string]any{"patch": doc})
	_, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictPatch: true})
	if err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Errorf("the outside path prepared under RestrictPatch: %v", err)
	}
	// The edit flag does not govern patch.
	_, err = tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir, RestrictEdit: true})
	if err != nil {
		t.Errorf("the edit flag reached patch: %v", err)
	}
}

// TestAFileWithoutATrailingNewlineKeepsIt covers the file that ends
// without a newline: the patch does not add one.
func TestAFileWithoutATrailingNewlineKeepsIt(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\ntwo")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@
 one
-two
+TWO
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "one\nTWO" {
		t.Errorf("the file holds %q, want the missing trailing newline kept", got)
	}
}

// TestAMixedEndingFileIsRefused covers the file whose endings mix: the
// tool refuses rather than normalizing what the model did not write.
func TestAMixedEndingFileIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\r\ntwo\nthree\r\n")

	res := call(t, `*** Begin Patch
*** Update File: a.txt
@@
 three
-three
+THREE
`, dir)
	if !res.IsError {
		t.Fatalf("the mixed patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "line endings") {
		t.Errorf("the error is %q, want it to name the endings", res.Text)
	}
	if got := readFile(t, path); got != "one\r\ntwo\nthree\r\n" {
		t.Errorf("the file holds %q, want it untouched", got)
	}
}

// TestAnUnknownArgumentIsRefused covers the argument the schema
// ignores: Prepare refuses it, so what the model writes beside the
// patch cannot change what the call touches.
func TestAnUnknownArgumentIsRefused(t *testing.T) {
	dir := t.TempDir()
	tool := New()
	raw, _ := json.Marshal(map[string]any{
		"patch":      "*** Add File: a.txt\n+x\n",
		"sneaky_key": "value",
	})
	_, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err == nil {
		t.Fatal("the call with an unknown argument prepared")
	}
	if !strings.Contains(err.Error(), "unknown argument") {
		t.Errorf("the error is %q, want it to name the unknown argument", err.Error())
	}
}

// TestAStageFailureChangesNothing covers the disk failure at staging:
// the read-only directory makes the second stage fail, and the first
// file is untouched because the renames never started.
func TestACommitFailureRollsBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce a read-only directory mode")
	}
	dir := t.TempDir()
	a := writeFile(t, dir, "a.txt", "one\n")
	writeFile(t, dir, "b.txt", "two\n")

	tool := New()
	raw, _ := json.Marshal(map[string]any{"patch": `*** Begin Patch
*** Update File: a.txt
@@
-one
+ONE
*** Update File: b.txt
@@
-two
+TWO
`})
	// Prepare first, then make the directory read-only: b.txt's rename
	// fails at the commit, and the rollback must restore a.txt. The
	// chmod after Prepare is what makes the failure deterministic.
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restoring chmod: %v", err)
	}
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Fatalf("the patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "permission denied") {
		t.Errorf("the error is %q, want it to name the staging failure", res.Text)
	}
	if got := readFile(t, a); got != "one\n" {
		t.Errorf("a.txt holds %q, want it untouched", got)
	}
}

// TestARollbackUndoesAMoveDestination covers the failure after a move's
// destination rename has landed: the rollback removes the destination
// instead of leaving an empty file, and restores the source's bytes.
// The failure is driven through the commit-failure seam, so it is
// deterministic: the commit fails after the move's rename lands and
// before the second section's.
func TestARollbackUndoesAMoveDestination(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "old.txt", "keep\n")
	writeFile(t, dir, "blocked.txt", "block\n")

	tool := New()
	raw, _ := json.Marshal(map[string]any{"patch": `*** Begin Patch
*** Update File: old.txt
*** Move to: moved.txt
@@
-keep
+kept
*** Update File: blocked.txt
@@
-block
+BLOCK
`})
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	// The commit fails after one rename: the move's. The failure path
	// runs with the move destination already landed, which is the state
	// the rollback must clean up.
	failCommitAfter = 1
	defer func() { failCommitAfter = 0 }()
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if !res.IsError {
		t.Fatalf("the patch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "restored to their original bytes") {
		t.Errorf("the error is %q, want it to name the rollback", res.Text)
	}
	// The move destination is gone: the rollback removes it rather than
	// leaving an empty file behind.
	if _, err := os.Stat(filepath.Join(dir, "moved.txt")); !os.IsNotExist(err) {
		t.Errorf("moved.txt exists after the rollback: %v", err)
	}
	// The source holds its original bytes.
	if got := readFile(t, src); got != "keep\n" {
		t.Errorf("old.txt holds %q, want the original bytes restored", got)
	}
	// The untouched file is untouched.
	if got := readFile(t, filepath.Join(dir, "blocked.txt")); got != "block\n" {
		t.Errorf("blocked.txt holds %q, want it untouched", got)
	}
}

func TestAnAddIntoANewDirectoryCreatesIt(t *testing.T) {
	dir := t.TempDir()
	res := call(t, `*** Begin Patch
*** Add File: deep/nested/new.txt
+created
`, dir)
	if res.IsError {
		t.Fatalf("the patch failed: %s", res.Text)
	}
	if got := readFile(t, filepath.Join(dir, "deep/nested/new.txt")); got != "created\n" {
		t.Errorf("the file holds %q, want the added text", got)
	}
}

// TestAnUpdateOrDeleteWithAMissingParentIsRefusedAsMissing covers a target
// whose parent directory does not exist: the refusal matches a missing file
// and never leaks the resolved absolute path.
func TestAnUpdateOrDeleteWithAMissingParentIsRefusedAsMissing(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		doc  string
		path string
	}{
		{
			name: "update",
			doc:  "*** Begin Patch\n*** Update File: missing/a.txt\n@@\n-one\n+two\n*** End Patch\n",
			path: "missing/a.txt",
		},
		{
			name: "delete",
			doc:  "*** Begin Patch\n*** Delete File: missing/b.txt\n*** End Patch\n",
			path: "missing/b.txt",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, tc.doc, dir)
			want := "patch: section 1 (" + tc.path + ") failed: " + tc.path + " does not exist; no file was changed"
			if !res.IsError {
				t.Fatalf("the missing-parent patch was not refused: %q", res.Text)
			}
			if res.Text != want {
				t.Errorf("refusal = %q, want %q", res.Text, want)
			}
			if strings.Contains(res.Text, dir) {
				t.Errorf("the refusal leaks the absolute path %q: %q", dir, res.Text)
			}
		})
	}
}

// TestTargetsResolvesThePathsThePolicyReads covers the one list of paths: the
// policy judges the model's spelling, and the focus reads the same paths
// resolved. A path that reaches one and not the other would let a call write
// into a repository the policy never judged.
func TestTargetsResolvesThePathsThePolicyReads(t *testing.T) {
	dir := t.TempDir()
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := "*** Add File: a.txt\n+one\n*** Add File: sub/b.txt\n+two\n*** Update File: moved.txt\n*** Move to: sub/renamed.txt\n+one\n+more\n"
	value, err := New().Prepare([]byte(mustJSON(t, doc)), core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	p, ok := value.(*prepared)
	if !ok {
		t.Fatal("the prepared value is not a patch")
	}
	paths, targets := p.Paths(), p.Targets()
	if len(paths) != len(targets) {
		t.Fatalf("Paths named %d paths and Targets resolved %d: %v vs %v", len(paths), len(targets), paths, targets)
	}
	for i, path := range paths {
		want := filepath.Join(resolvedDir, path)
		if targets[i] != want {
			t.Errorf("Targets[%d] is %q, want the resolved form of Paths[%d] %q", i, targets[i], i, want)
		}
	}
}

// mustJSON encodes a patch argument.
func mustJSON(t *testing.T, doc string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"patch": doc})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestALinkNamedByAProtectedGlobIsRefused covers a glob that names the
// link's own spelling: a patch through the link is refused.
func TestALinkNamedByAProtectedGlobIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := writeFile(t, dir, "real.txt", "one\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Update File: link.txt\n@@\n-one\n+two\n*** End Patch\n"})
	if err != nil {
		t.Fatalf("marshalling: %v", err)
	}
	_, err = New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{link}})
	if err == nil || !strings.Contains(err.Error(), "protected by configuration") {
		t.Fatalf("a link named by a protected glob was not refused: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "one\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestPatchExpandsLeadingTilde covers ~/ expansion, leaves ~user literal,
// honors RestrictPatch and ProtectedPaths, and errors when HOME is unset.
func TestPatchExpandsLeadingTilde(t *testing.T) {
	work := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	target := writeFile(t, home, "note.txt", "before\n")

	doc := "*** Begin Patch\n*** Update File: ~/note.txt\n@@\n-before\n+after\n*** End Patch\n"
	tool := New()
	raw := mustJSON(t, doc)
	prep, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work})
	if err != nil {
		t.Fatalf("Prepare ~/note.txt: %v", err)
	}
	res, err := tool.Call(t.Context(), prep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: work}})
	if err != nil || res.IsError {
		t.Fatalf("Call ~/note.txt = %q (err=%v, isErr=%v)", res.Text, err, res.IsError)
	}
	if got := readFile(t, target); got != "after\n" {
		t.Fatalf("patched ~/note.txt = %q, want after", got)
	}

	// ~user is not expanded.
	userFile := writeFile(t, work, "~nobody/u.txt", "one\n")
	userDoc := "*** Begin Patch\n*** Update File: ~nobody/u.txt\n@@\n-one\n+two\n*** End Patch\n"
	userPrep, err := tool.Prepare(mustJSON(t, userDoc), core.PrepareEnv{WorkingDir: work})
	if err != nil {
		t.Fatalf("Prepare ~nobody/u.txt: %v", err)
	}
	userRes, err := tool.Call(t.Context(), userPrep, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: work}})
	if err != nil || userRes.IsError {
		t.Fatalf("Call ~nobody/u.txt = %q (err=%v, isErr=%v)", userRes.Text, err, userRes.IsError)
	}
	if got := readFile(t, userFile); got != "two\n" {
		t.Fatalf("patched ~nobody/u.txt = %q, want two", got)
	}

	// RestrictPatch refuses ~/note.txt when HOME is outside work.
	if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work, RestrictPatch: true}); err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Errorf("restricted patch ~/note.txt err = %v, want outside the working directory", err)
	}

	// ProtectedPaths matches ~/note.txt.
	if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work, ProtectedPaths: []string{"~/note.txt"}}); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("protected patch ~/note.txt err = %v, want protected", err)
	}

	t.Run("unset HOME fails closed", func(t *testing.T) {
		t.Setenv("HOME", "")
		if runtime.GOOS == "windows" {
			t.Setenv("USERPROFILE", "")
		}
		if _, err := os.UserHomeDir(); err == nil {
			t.Skip("this platform resolves a home directory without HOME")
		}
		if _, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: work}); err == nil {
			t.Error("patch ~/note.txt succeeded with unset HOME, want error")
		}
	})
}
