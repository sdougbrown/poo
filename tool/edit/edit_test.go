package edit_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/edit"
)

// call runs an edit through the tool and returns the result.
func call(t *testing.T, tool *edit.Tool, args map[string]any, dir string) core.ToolResult {
	t.Helper()
	return callWith(t, tool, args, dir, nil)
}

// callWith runs an edit with protected paths and returns the result.
func callWith(t *testing.T, tool *edit.Tool, args map[string]any, dir string, protected []string) core.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: protected}
	prepared, err := tool.Prepare(raw, env)
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	return res
}

// writeFile writes a file and returns its path.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// readFile reads a file.
func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(content)
}

// TestTheOneMatchIsReplaced covers the ordinary edit.
func TestTheOneMatchIsReplaced(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\ntwo\nthree\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"old":  "two",
		"new":  "TWO",
	}, dir)
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "one\nTWO\nthree\n" {
		t.Errorf("the file holds %q, want the replaced text", got)
	}
}

// TestAMissingOldTextFailsLoudly covers the edit that changes nothing.
func TestAMissingOldTextFailsLoudly(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\ntwo\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"old":  "three",
		"new":  "THREE",
	}, dir)
	if !res.IsError {
		t.Fatalf("the edit succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "not found") {
		t.Errorf("the error is %q, want it to say the text was not found", res.Text)
	}
	if got := readFile(t, path); got != "one\ntwo\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestManyMatchesFailLoudly covers the edit that would change more than
// the model meant.
func TestManyMatchesFailLoudly(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "x\nx\nx\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"old":  "x",
		"new":  "y",
	}, dir)
	if !res.IsError {
		t.Fatalf("the edit succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "3 times") {
		t.Errorf("the error is %q, want it to name the number of matches", res.Text)
	}
	if got := readFile(t, path); got != "x\nx\nx\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestReplaceAllReplacesEveryMatch covers the flag that says so.
func TestReplaceAllReplacesEveryMatch(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "x\nx\nx\n")

	res := call(t, edit.New(), map[string]any{
		"path":        "a.txt",
		"old":         "x",
		"new":         "y",
		"replace_all": true,
	}, dir)
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "y\ny\ny\n" {
		t.Errorf("the file holds %q, want every match replaced", got)
	}
}

// TestAMissingFileIsCreated covers the edit with an empty old text.
func TestAMissingFileIsCreated(t *testing.T) {
	dir := t.TempDir()

	res := call(t, edit.New(), map[string]any{
		"path": "new.txt",
		"old":  "",
		"new":  "hello\n",
	}, dir)
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	path := filepath.Join(dir, "new.txt")
	if got := readFile(t, path); got != "hello\n" {
		t.Errorf("the file holds %q, want the new text", got)
	}
}

// TestAMissingFileWithAnOldTextFails covers the edit of a file that is
// not there.
func TestAMissingFileWithAnOldTextFails(t *testing.T) {
	dir := t.TempDir()

	res := call(t, edit.New(), map[string]any{
		"path": "missing.txt",
		"old":  "x",
		"new":  "y",
	}, dir)
	if !res.IsError {
		t.Fatalf("the edit succeeded: %s", res.Text)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.txt")); !os.IsNotExist(err) {
		t.Errorf("the file was created: %v", err)
	}
}

// TestAnExistingFileWithAnEmptyOldTextFails covers the edit that would
// have no old text to replace.
func TestAnExistingFileWithAnEmptyOldTextFails(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"old":  "",
		"new":  "two\n",
	}, dir)
	if !res.IsError {
		t.Fatalf("the edit succeeded: %s", res.Text)
	}
	if got := readFile(t, path); got != "one\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestTheProtectedPathIsRefused covers the protected paths: the call
// fails before the file is touched.
func TestTheProtectedPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "secret.txt", "one\n")

	raw, err := json.Marshal(map[string]any{"path": "secret.txt", "old": "one", "new": "two"})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	_, err = edit.New().Prepare(raw, core.PrepareEnv{
		WorkingDir:     dir,
		ProtectedPaths: []string{path},
	})
	if err == nil {
		t.Fatal("the protected path was accepted")
	}
	if !strings.Contains(err.Error(), "protected by configuration") {
		t.Errorf("the error is %q, want it to name the protection", err)
	}
	if got := readFile(t, path); got != "one\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestASymlinkToAProtectedPathIsRefused covers the protected path that
// is reached through a symlink.
func TestASymlinkToAProtectedPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := writeFile(t, dir, "secret.txt", "one\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	raw, err := json.Marshal(map[string]any{"path": "link.txt", "old": "one", "new": "two"})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	_, err = edit.New().Prepare(raw, core.PrepareEnv{
		WorkingDir:     dir,
		ProtectedPaths: []string{target},
	})
	if err == nil {
		t.Fatal("the protected path was accepted")
	}
	if got := readFile(t, target); got != "one\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestTheModeOfTheFileIsKept covers the change of a file that has a
// mode of its own.
func TestTheModeOfTheFileIsKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.sh")
	if err := os.WriteFile(path, []byte("one\n"), 0o755); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	// The write honors the process umask, so pin the mode the test
	// asserts on.
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}

	res := call(t, edit.New(), map[string]any{"path": "a.sh", "old": "one", "new": "two"}, dir)
	if res.IsError {
		t.Fatalf("the edit failed: %s", res.Text)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("the mode is %v, want 0755", info.Mode().Perm())
	}
}

// TestAMissingOldTextReportsWhitespaceMismatch covers the diagnostic hint when
// the old text matches after normalizing whitespace.
func TestAMissingOldTextReportsWhitespaceMismatch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.go", "func f() {\n\treturn\n}\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.go",
		"old":  "func f() {\n    return\n}",
		"new":  "func f() {}",
	}, dir)
	if !res.IsError {
		t.Fatalf("the edit succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "whitespace or indentation differs") {
		t.Errorf("the error is %q, want a whitespace hint", res.Text)
	}
}

// TestAMissingOldTextReportsLineCount covers the diagnostic hint when the old
// text does not appear in the file at all.
func TestAMissingOldTextReportsLineCount(t *testing.T) {
	cases := []struct {
		name    string
		content string
		old     string
		want    string
	}{
		{name: "trailing newline", content: "one\ntwo\nthree\n", old: "four", want: "3 lines"},
		{name: "no trailing newline", content: "one\ntwo", old: "three", want: "2 lines"},
		{name: "empty file", content: "", old: "one", want: "0 lines"},
		{name: "whitespace-only old", content: "one\ntwo\n", old: "   \t", want: "2 lines"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "a.txt", tc.content)

			res := call(t, edit.New(), map[string]any{
				"path": "a.txt",
				"old":  tc.old,
				"new":  "FOUR",
			}, dir)
			if !res.IsError {
				t.Fatalf("the edit succeeded: %s", res.Text)
			}
			if !strings.Contains(res.Text, tc.want) {
				t.Errorf("the error is %q, want it to report %q", res.Text, tc.want)
			}
			if strings.Contains(res.Text, "whitespace or indentation differs") {
				t.Errorf("the error is %q, want no false whitespace hint", res.Text)
			}
		})
	}
}

// TestNormalizeArgsCoercesStringAliases verifies that old_string and new_string
// are rewritten to old and new when the canonical keys are absent, and left
// alone when canonical keys are already present.
func TestNormalizeArgsCoercesStringAliases(t *testing.T) {
	tool := edit.New()

	t.Run("coerces both aliases", func(t *testing.T) {
		raw := json.RawMessage(`{"path":"a.txt","old_string":"one","new_string":"ONE"}`)
		got := tool.NormalizeArgs(raw)
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["old"] != "one" || m["new"] != "ONE" {
			t.Fatalf("normalized = %v, want old=one new=ONE", m)
		}
		if _, ok := m["old_string"]; ok {
			t.Errorf("old_string remained in %v", m)
		}
		if _, ok := m["new_string"]; ok {
			t.Errorf("new_string remained in %v", m)
		}
	})

	t.Run("does not clobber canonical keys", func(t *testing.T) {
		raw := json.RawMessage(`{"path":"a.txt","old":"keep","old_string":"extra","new":"n"}`)
		got := tool.NormalizeArgs(raw)
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["old"] != "keep" {
			t.Errorf("old = %v, want keep", m["old"])
		}
		if _, ok := m["old_string"]; !ok {
			t.Errorf("old_string was dropped instead of left for schema validation")
		}
	})
}

// TestABatchAppliesInOrderAndWritesOnce covers the batch call: the
// replacements land in order, each against the result of the one
// before, and the file is written once.
func TestABatchAppliesInOrderAndWritesOnce(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "alpha\nbeta\ngamma\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "alpha", "new": "ALPHA"},
			{"old": "beta", "new": "BETA"},
			{"old": "gamma\n", "new": "GAMMA\n"},
		},
	}, dir)
	if res.IsError {
		t.Fatalf("the batch failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "ALPHA\nBETA\nGAMMA\n" {
		t.Errorf("the file holds %q, want the batched text", got)
	}
	if !strings.Contains(res.Text, "3 replacements across 3 edits") {
		t.Errorf("the result is %q, want the batch counts", res.Text)
	}
}

// TestABatchChains covers a batch whose second item matches text an
// earlier item wrote.
func TestABatchChains(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "two"},
			{"old": "two", "new": "three"},
		},
	}, dir)
	if res.IsError {
		t.Fatalf("the batch failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "three\n" {
		t.Errorf("the file holds %q, want three", got)
	}
}

// TestABatchFailureLeavesTheFileUntouched covers the batch whose item
// does not match: no earlier item may land.
func TestABatchFailureLeavesTheFileUntouched(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "one\ntwo\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "ONE"},
			{"old": "missing", "new": "x"},
		},
	}, dir)
	if !res.IsError {
		t.Fatalf("the batch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "edits[1]") {
		t.Errorf("the error is %q, want it to name the failed item", res.Text)
	}
	if got := readFile(t, path); got != "one\ntwo\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestABatchManyMatchesFailLoudly covers a batch item that would change
// more than the model meant.
func TestABatchManyMatchesFailLoudly(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "x\nx\nx\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "x", "new": "y"},
		},
	}, dir)
	if !res.IsError {
		t.Fatalf("the batch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "replace_all") {
		t.Errorf("the error is %q, want it to name replace_all", res.Text)
	}
	if got := readFile(t, path); got != "x\nx\nx\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}

// TestABatchReplaceAllItem covers a batch item that replaces every
// occurrence.
func TestABatchReplaceAllItem(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.txt", "x\nx\nx\ny\n")

	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "x", "new": "z", "replace_all": true},
			{"old": "y", "new": "w"},
		},
	}, dir)
	if res.IsError {
		t.Fatalf("the batch failed: %s", res.Text)
	}
	if got := readFile(t, path); got != "z\nz\nz\nw\n" {
		t.Errorf("the file holds %q, want the batched text", got)
	}
}

// TestABatchCannotCreateOrMix covers the batch arguments that do not
// describe a batch: no empty old texts, no mixing with the singular
// fields.
func TestABatchCannotCreateOrMix(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "one\n")

	raw, _ := json.Marshal(map[string]any{
		"path": "a.txt",
		"old":  "one",
		"new":  "ONE",
		"edits": []map[string]any{
			{"old": "one", "new": "TWO"},
		},
	})
	tool := edit.New()
	_, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err == nil {
		t.Fatalf("the mixed call prepared")
	}
	if !strings.Contains(err.Error(), "not both") {
		t.Errorf("the error is %q, want it to reject the mix", err.Error())
	}

	raw, _ = json.Marshal(map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "", "new": "x"},
		},
	})
	_, err = tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err == nil {
		t.Fatalf("the empty-old batch prepared")
	}
	if !strings.Contains(err.Error(), "empty old text") {
		t.Errorf("the error is %q, want it to reject the empty old text", err.Error())
	}
}

// TestABatchRejectsDuplicateOldTexts covers two items that replace the
// same text, where the second would never do what the model meant.
func TestABatchRejectsDuplicateOldTexts(t *testing.T) {
	dir := t.TempDir()

	raw, _ := json.Marshal(map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "x"},
			{"old": "one", "new": "y"},
		},
	})
	_, err := edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err == nil {
		t.Fatalf("the duplicate batch prepared")
	}
	if !strings.Contains(err.Error(), "same old text") {
		t.Errorf("the error is %q, want it to name the duplicates", err.Error())
	}
}

// TestABatchSummaryCountsTheItems covers the summary a human sees.
func TestABatchSummaryCountsTheItems(t *testing.T) {
	dir := t.TempDir()
	raw, _ := json.Marshal(map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "x"},
			{"old": "two", "new": "y"},
		},
	})
	prepared, err := edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if got := prepared.Summary(); got != "a.txt (2 edits)" {
		t.Errorf("summary = %q, want the item count", got)
	}
}

// TestNormalizeArgsCoercesAliasesInsideBatchItems covers the alias
// rewrite within edits items.
func TestNormalizeArgsCoercesAliasesInsideBatchItems(t *testing.T) {
	tool := edit.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"path":"a.txt","edits":[{"old_string":"one","new_string":"x"}]}`))

	var m struct {
		Edits []map[string]any `json:"edits"`
	}
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(m.Edits) != 1 || m.Edits[0]["old"] != "one" || m.Edits[0]["new"] != "x" {
		t.Fatalf("normalized = %v, want the aliases coerced", m.Edits)
	}
	if _, ok := m.Edits[0]["old_string"]; ok {
		t.Errorf("old_string remained in %v", m.Edits[0])
	}
	if _, ok := m.Edits[0]["new_string"]; ok {
		t.Errorf("new_string remained in %v", m.Edits[0])
	}
}

// TestPrepareRequiresOldAndNew covers the batch shape: the schema
// requires only path, so Prepare refuses a singular call that names
// neither old and new nor edits.
func TestPrepareRequiresOldAndNew(t *testing.T) {
	tool := edit.New()
	_, err := tool.Prepare(json.RawMessage(`{"path":"a.txt"}`), core.PrepareEnv{WorkingDir: t.TempDir()})
	if err == nil {
		t.Fatal("the call without old and new prepared")
	}
	if !strings.Contains(err.Error(), "old and new are required") {
		t.Errorf("the error is %q, want it to name old and new", err.Error())
	}
}

// TestABatchWithTopLevelReplaceAllIsRefused covers the batch that sets
// the singular call's replace_all at the top level, where it would be
// silently ignored.
func TestABatchWithTopLevelReplaceAllIsRefused(t *testing.T) {
	dir := t.TempDir()
	raw, _ := json.Marshal(map[string]any{
		"path":        "a.txt",
		"replace_all": true,
		"edits": []map[string]any{
			{"old": "one", "new": "x"},
			{"old": "two", "new": "y"},
		},
	})
	_, err := edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err == nil {
		t.Fatal("the batch with a top-level replace_all prepared")
	}
	if !strings.Contains(err.Error(), "belongs to each item") {
		t.Errorf("the error is %q, want it to point at the items", err.Error())
	}
}

// TestABatchGrowthIsCapped covers an item whose replacement grows the
// content far past the batch's ceiling on the file's starting size.
func TestABatchGrowthIsCapped(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", strings.Repeat("x", 64)+"\n")
	res := call(t, edit.New(), map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "\n", "new": strings.Repeat("y", 10000)},
			{"old": "x", "new": "z"},
		},
	}, dir)
	if !res.IsError {
		t.Fatalf("the compounding batch succeeded: %s", res.Text)
	}
	if !strings.Contains(res.Text, "would grow") {
		t.Errorf("the error is %q, want it to name the growth", res.Text)
	}
	if got := readFile(t, filepath.Join(dir, "a.txt")); !strings.HasPrefix(got, "xxx") {
		t.Errorf("the file was changed: %q", got[:20])
	}
}

// TestABatchSummaryShowsTheReplacements covers the permission-ask text:
// it names each replacement so a human can decide about the batch.
func TestABatchSummaryShowsTheReplacements(t *testing.T) {
	dir := t.TempDir()
	raw, _ := json.Marshal(map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "x"},
			{"old": "two", "new": "y"},
		},
	})
	prepared, err := edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	asker, ok := prepared.(core.AskSummaryer)
	if !ok {
		t.Fatal("the prepared call does not implement AskSummaryer")
	}
	got := asker.AskSummary()
	for _, want := range []string{`replace the first "one" with "x"`, `replace the first "two" with "y"`, "a.txt"} {
		if !strings.Contains(got, want) {
			t.Errorf("the ask summary %q does not hold %q", got, want)
		}
	}

	raw, _ = json.Marshal(map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old": "one", "new": "x", "replace_all": true},
		},
	})
	prepared, err = edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	if got := prepared.(core.AskSummaryer).AskSummary(); !strings.Contains(got, `replace every "one" with "x"`) {
		t.Errorf("the ask summary %q does not name the every-occurrence scope", got)
	}
}

// TestAOneItemBatchMatchesTheSingularCall covers the exact repeat: the
// one-item batch form and the singular form land the same bytes.
func TestAOneItemBatchMatchesTheSingularCall(t *testing.T) {
	singular := func(edits bool) string {
		dir := t.TempDir()
		writeFile(t, dir, "a.txt", "one\ntwo\n")
		var args map[string]any
		if edits {
			args = map[string]any{"path": "a.txt", "edits": []map[string]any{{"old": "one", "new": "ONE"}}}
		} else {
			args = map[string]any{"path": "a.txt", "old": "one", "new": "ONE"}
		}
		res := call(t, edit.New(), args, dir)
		if res.IsError {
			t.Fatalf("the call failed: %s", res.Text)
		}
		return readFile(t, filepath.Join(dir, "a.txt"))
	}
	if got := singular(false); got != singular(true) {
		t.Errorf("the one-item batch wrote %q, want the singular result %q", got, singular(true))
	}
}

// TestALinkNamedByAProtectedGlobIsRefused covers a glob that names the
// link's own spelling: the link is protected whatever its target is
// called.
func TestALinkNamedByAProtectedGlobIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := writeFile(t, dir, "real.txt", "one\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"path": "link.txt", "old": "one", "new": "two"})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	_, err = edit.New().Prepare(raw, core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{link}})
	if err == nil || !strings.Contains(err.Error(), "protected by configuration") {
		t.Fatalf("a link named by a protected glob was not refused: %v", err)
	}
	if got := readFile(t, target); got != "one\n" {
		t.Errorf("the file holds %q, want it unchanged", got)
	}
}
