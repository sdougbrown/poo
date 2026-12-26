package grep_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/grep"
)

// call runs a grep through the tool and returns the result.
func call(t *testing.T, tool *grep.Tool, args map[string]any, dir string) core.ToolResult {
	t.Helper()
	return callWith(t, tool, args, dir, nil)
}

// callWith runs a grep with protected paths and returns the result.
func callWith(t *testing.T, tool *grep.Tool, args map[string]any, dir string, protected []string) core.ToolResult {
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

// writeFile writes a file, making the directories it needs.
func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("making %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// initRepo makes a directory a git work tree.
func initRepo(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "init", "--quiet")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("no git here: %v: %s", err, out)
	}
}

// outsideAGitWorkTree reports whether a directory is inside a work tree.
func outsideAGitWorkTree(t *testing.T, dir string) bool {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(out)) == "true"
}

// TestTheIgnoreRulesHoldInsideAWorkTree covers the file selection of a
// work tree: the nested ignore rules hold, and an untracked file that
// they do not hide is searched.
func TestTheIgnoreRulesHoldInsideAWorkTree(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, dir, ".gitignore", "ignored.txt\nsub/*.log\n")
	writeFile(t, dir, "sub/.gitignore", "nested.txt\n")
	writeFile(t, dir, "found.txt", "a needle here\n")
	writeFile(t, dir, "ignored.txt", "a needle here\n")
	writeFile(t, dir, "sub/also.txt", "a needle here\n")
	writeFile(t, dir, "sub/nested.txt", "a needle here\n")
	writeFile(t, dir, "sub/out.log", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "found.txt:1:") {
		t.Errorf("the output is %q, want the untracked file", res.Text)
	}
	if !strings.Contains(res.Text, "sub/also.txt:1:") {
		t.Errorf("the output is %q, want the file in the subdirectory", res.Text)
	}
	for _, hidden := range []string{"ignored.txt", "sub/nested.txt", "sub/out.log"} {
		if strings.Contains(res.Text, hidden) {
			t.Errorf("the output holds the ignored file %s: %q", hidden, res.Text)
		}
	}
}

// TestTheDotDirectoriesAreSkippedOutsideAWorkTree covers the walk of a
// tree that is not a work tree.
func TestTheDotDirectoriesAreSkippedOutsideAWorkTree(t *testing.T) {
	dir := t.TempDir()
	if !outsideAGitWorkTree(t, dir) {
		t.Skip("the temporary directory is inside a work tree")
	}
	writeFile(t, dir, "visible.txt", "a needle here\n")
	writeFile(t, dir, ".hidden/secret.txt", "a needle here\n")
	writeFile(t, dir, ".dotfile.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "visible.txt:1:") {
		t.Errorf("the output is %q, want the visible file", res.Text)
	}
	if !strings.Contains(res.Text, ".dotfile.txt:1:") {
		t.Errorf("the output is %q, want the dot file", res.Text)
	}
	if strings.Contains(res.Text, "secret.txt") {
		t.Errorf("the output holds the file under the dot directory: %q", res.Text)
	}
}

// TestNoIgnoreFileIsAppliedOutsideAWorkTree covers the walk of a tree
// that is not a work tree: an ignore file is just a file.
func TestNoIgnoreFileIsAppliedOutsideAWorkTree(t *testing.T) {
	dir := t.TempDir()
	if !outsideAGitWorkTree(t, dir) {
		t.Skip("the temporary directory is inside a work tree")
	}
	writeFile(t, dir, ".gitignore", "hidden.txt\n")
	writeFile(t, dir, "hidden.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "hidden.txt:1:") {
		t.Errorf("the output is %q, want the file the ignore file names", res.Text)
	}
}

// TestTheSymlinksAreNotFollowed covers the symlinks: a link is not read.
func TestTheSymlinksAreNotFollowed(t *testing.T) {
	dir := t.TempDir()
	target := writeFile(t, dir, "target.txt", "a needle here\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	writeFile(t, dir, "plain.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "plain.txt:1:") {
		t.Errorf("the output is %q, want the plain file", res.Text)
	}
	if strings.Contains(res.Text, "link.txt") {
		t.Errorf("the output holds the symlink: %q", res.Text)
	}
}

// TestTheBinaryFilesAreSkipped covers the binary files: they are not
// searched.
func TestTheBinaryFilesAreSkipped(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "binary.bin", "a needle here\x00 and a needle there\n")
	writeFile(t, dir, "plain.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "plain.txt:1:") {
		t.Errorf("the output is %q, want the plain file", res.Text)
	}
	if strings.Contains(res.Text, "binary.bin") {
		t.Errorf("the output holds the binary file: %q", res.Text)
	}
}

// TestTheOutputIsSorted covers the order of the results.
func TestTheOutputIsSorted(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "c.txt", "a needle here\n")
	writeFile(t, dir, "a.txt", "a needle here\n")
	writeFile(t, dir, "b.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	lines := strings.Split(res.Text, "\n")
	var files []string
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		files = append(files, strings.SplitN(line, ":", 2)[0])
	}
	want := []string{"a.txt", "b.txt", "c.txt"}
	if strings.Join(files, ",") != strings.Join(want, ",") {
		t.Errorf("the files are %v, want %v", files, want)
	}
}

// TestTheGlobFilterHolds covers the filter on the relative path.
func TestTheGlobFilterHolds(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "main.go", "a needle here\n")
	writeFile(t, dir, "main.txt", "a needle here\n")
	writeFile(t, dir, "cmd/main.go", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "glob": "*.go"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "main.go:1:") {
		t.Errorf("the output is %q, want the go file", res.Text)
	}
	if strings.Contains(res.Text, "main.txt") {
		t.Errorf("the output holds the file the filter excludes: %q", res.Text)
	}
	// The filter is matched against the relative path, and a "*" does
	// not cross a separator.
	if strings.Contains(res.Text, "cmd/main.go") {
		t.Errorf("the output holds the file in the subdirectory: %q", res.Text)
	}
}

// TestTheEmptyPatternListsTheFiles covers the listing of the files mode.
func TestTheEmptyPatternListsTheFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "nothing here\n")
	writeFile(t, dir, "b.txt", "nothing here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "", "mode": "files_with_matches"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	lines := strings.Split(res.Text, "\n")
	if !strings.Contains(lines[0], "2 files") {
		t.Errorf("the header is %q, want the count of the files", lines[0])
	}
	if !strings.Contains(res.Text, "a.txt") || !strings.Contains(res.Text, "b.txt") {
		t.Errorf("the output is %q, want the files", res.Text)
	}
}

// TestTheFilesModeShowsTheFilesThatHoldAMatch covers the files mode.
func TestTheFilesModeShowsTheFilesThatHoldAMatch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "a needle here\n")
	writeFile(t, dir, "b.txt", "nothing here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "mode": "files_with_matches"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "a.txt") {
		t.Errorf("the output is %q, want the file that holds the match", res.Text)
	}
	if strings.Contains(res.Text, "b.txt") {
		t.Errorf("the output holds the file without a match: %q", res.Text)
	}
}

// TestTheCountModeCountsTheMatchesOfEachFile covers the count mode.
func TestTheCountModeCountsTheMatchesOfEachFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "a needle here\nanother needle\n")
	writeFile(t, dir, "b.txt", "nothing here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "mode": "count"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "a.txt:2") {
		t.Errorf("the output is %q, want the count of the file", res.Text)
	}
	if strings.Contains(res.Text, "b.txt") {
		t.Errorf("the output holds the file without a match: %q", res.Text)
	}
}

// TestTheResultCapHoldsAndTheElidedCountIsReported covers the cap on the
// results.
func TestTheResultCapHoldsAndTheElidedCountIsReported(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 300; i++ {
		b.WriteString("a needle here\n")
	}
	writeFile(t, dir, "many.txt", b.String())

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	lines := strings.Split(res.Text, "\n")
	var shown int
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "[grep") {
			continue
		}
		shown++
	}
	if shown != grep.DefaultMaxMatches {
		t.Errorf("the output holds %d results, want %d", shown, grep.DefaultMaxMatches)
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "50 more matches elided") {
		t.Errorf("the last line is %q, want the elided count", last)
	}
}

// TestTheObservationCapHolds covers the cap on the characters.
func TestTheObservationCapHolds(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString("a needle here, and a few more words to make the line long\n")
	}
	writeFile(t, dir, "many.txt", b.String())

	tool := &grep.Tool{ObservationCap: 500}
	res := call(t, tool, map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if len(res.Text) > 500 {
		t.Errorf("the output is %d chars, want at most 500", len(res.Text))
	}
	if !strings.Contains(res.Text, "elided") {
		t.Errorf("the output is %q, want the elision line", res.Text)
	}
}

// TestAnInvalidPatternIsAValidationError covers the pattern that does
// not compile.
func TestAnInvalidPatternIsAValidationError(t *testing.T) {
	tool := grep.New()
	_, err := tool.Prepare(json.RawMessage(`{"pattern":"a("}`), core.PrepareEnv{})
	if err == nil {
		t.Fatal("the invalid pattern was accepted")
	}
	if _, ok := err.(*core.ErrInvalidArgs); !ok {
		t.Errorf("the error is %T, want an ErrInvalidArgs", err)
	}
}

// TestAnUnknownModeIsAValidationError covers the mode that does not
// exist.
func TestAnUnknownModeIsAValidationError(t *testing.T) {
	tool := grep.New()
	if _, err := tool.Prepare(json.RawMessage(`{"pattern":"a","mode":"lines"}`), core.PrepareEnv{}); err == nil {
		t.Fatal("the unknown mode was accepted")
	}
}

// TestTheProtectedFilesAreSkippedAndCounted covers the protected paths:
// the file is skipped, and the count is reported.
func TestTheProtectedFilesAreSkippedAndCounted(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "open.txt", "a needle here\n")
	secret := writeFile(t, dir, "secret.txt", "a needle here\n")

	res := callWith(t, grep.New(), map[string]any{"pattern": "needle"}, dir, []string{secret})
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "open.txt:1:") {
		t.Errorf("the output is %q, want the file that is not protected", res.Text)
	}
	if strings.Contains(res.Text, "secret.txt") {
		t.Errorf("the output holds the protected file: %q", res.Text)
	}
	if !strings.Contains(res.Text, "1 protected files skipped") {
		t.Errorf("the output is %q, want the count of the protected files", res.Text)
	}
}

// TestTheSearchRootIsHonoured covers the path argument.
func TestTheSearchRootIsHonoured(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "sub/inside.txt", "a needle here\n")
	writeFile(t, dir, "outside.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "sub"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "inside.txt:1:") {
		t.Errorf("the output is %q, want the file under the root", res.Text)
	}
	if strings.Contains(res.Text, "outside.txt") {
		t.Errorf("the output holds the file outside the root: %q", res.Text)
	}
}

// TestAMissingRootIsAnError covers the root that is not there.
func TestAMissingRootIsAnError(t *testing.T) {
	dir := t.TempDir()
	res := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "missing"}, dir)
	if !res.IsError {
		t.Fatalf("the search succeeded: %s", res.Text)
	}
}

// TestARootThatIsAFileIsSearched covers searching a single file path.
func TestARootThatIsAFileIsSearched(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "sub/a.txt", "first line\na needle here\nlast line\n")
	writeFile(t, dir, "sub/b.txt", "a needle in another file\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "sub/a.txt"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "a.txt:2:a needle here") {
		t.Errorf("the output is %q, want the matching line from a.txt", res.Text)
	}
	if strings.Contains(res.Text, "b.txt") {
		t.Errorf("the output holds another file: %q", res.Text)
	}
	if !strings.Contains(res.Text, "1 matches in 1 files") {
		t.Errorf("the output is %q, want 1 match in 1 file", res.Text)
	}

	// Count mode on a single file.
	countRes := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "sub/a.txt", "mode": "count"}, dir)
	if countRes.IsError || !strings.Contains(countRes.Text, "a.txt:1") {
		t.Errorf("count mode output is %q (err=%v), want a.txt:1", countRes.Text, countRes.IsError)
	}

	// files_with_matches mode on a single file.
	filesRes := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "sub/a.txt", "mode": "files_with_matches"}, dir)
	if filesRes.IsError || !strings.Contains(filesRes.Text, "a.txt") {
		t.Errorf("files_with_matches output is %q (err=%v), want a.txt", filesRes.Text, filesRes.IsError)
	}
}

// TestAFilePathIgnoresGitignoreAndChecksProtection covers an explicitly named
// file inside a git work tree: gitignore does not hide it, and protected_paths
// still skips and counts it.
func TestAFilePathIgnoresGitignoreAndChecksProtection(t *testing.T) {
	dir := t.TempDir()
	initRepo(t, dir)
	writeFile(t, dir, ".gitignore", "ignored.txt\n")
	ignored := writeFile(t, dir, "ignored.txt", "a needle here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "ignored.txt"}, dir)
	if res.IsError || !strings.Contains(res.Text, "ignored.txt:1:a needle here") {
		t.Fatalf("explicit gitignored file search = %q (err=%v), want match", res.Text, res.IsError)
	}

	protRes := callWith(t, grep.New(), map[string]any{"pattern": "needle", "path": "ignored.txt"}, dir, []string{ignored})
	if protRes.IsError {
		t.Fatalf("protected file search returned error: %s", protRes.Text)
	}
	if strings.Contains(protRes.Text, "needle") {
		t.Errorf("protected file leaked match: %q", protRes.Text)
	}
	if !strings.Contains(protRes.Text, "1 protected files skipped") {
		t.Errorf("protected file output = %q, want skipped count", protRes.Text)
	}
}

// TestASymlinkedFilePathIsSearched covers a symlink directly named as path.
func TestASymlinkedFilePathIsSearched(t *testing.T) {
	dir := t.TempDir()
	realFile := writeFile(t, dir, "real.txt", "a needle here\n")
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(realFile, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	res := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "link.txt"}, dir)
	if res.IsError {
		t.Fatalf("symlinked file search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "real.txt:1:a needle here") {
		t.Errorf("symlinked file output = %q, want match", res.Text)
	}

	// Protection on the symlink spelling still skips it.
	protRes := callWith(t, grep.New(), map[string]any{"pattern": "needle", "path": "link.txt"}, dir, []string{link})
	if strings.Contains(protRes.Text, "needle") || !strings.Contains(protRes.Text, "1 protected files skipped") {
		t.Errorf("protected symlinked file output = %q, want skipped", protRes.Text)
	}
}

// TestGlobWithAFilePath covers glob matching against the file's basename.
func TestGlobWithAFilePath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "sub/main.go", "a needle here\n")

	matched := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "sub/main.go", "glob": "*.go"}, dir)
	if matched.IsError || !strings.Contains(matched.Text, "main.go:1:a needle here") {
		t.Errorf("matching glob output = %q (err=%v), want match", matched.Text, matched.IsError)
	}

	excluded := call(t, grep.New(), map[string]any{"pattern": "needle", "path": "sub/main.go", "glob": "*.txt"}, dir)
	if excluded.IsError || !strings.Contains(excluded.Text, "0 matches in 0 files") {
		t.Errorf("non-matching glob output = %q (err=%v), want 0 matches", excluded.Text, excluded.IsError)
	}
}

// TestIgnoreCaseAfterContextAndLimit covers the ignore_case, after_context, and
// limit arguments and their validation bounds.
func TestIgnoreCaseAfterContextAndLimit(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "Alpha\nbeta\ngamma\nALPHA\ndelta\nalpha\nepsilon\n")

	// ignore_case
	ci := call(t, grep.New(), map[string]any{"pattern": "alpha", "path": "a.txt", "ignore_case": true}, dir)
	if ci.IsError || !strings.Contains(ci.Text, "3 matches in 1 files") {
		t.Errorf("ignore_case output = %q (err=%v), want 3 matches", ci.Text, ci.IsError)
	}

	// after_context emits trailing lines without inflating match count.
	ctxRes := call(t, grep.New(), map[string]any{"pattern": "ALPHA", "path": "a.txt", "after_context": 2}, dir)
	if ctxRes.IsError {
		t.Fatalf("after_context failed: %s", ctxRes.Text)
	}
	for _, want := range []string{"a.txt:4:ALPHA", "a.txt-5-delta", "a.txt-6-alpha", "1 matches in 1 files"} {
		if !strings.Contains(ctxRes.Text, want) {
			t.Errorf("after_context output %q missing %q", ctxRes.Text, want)
		}
	}
	if strings.Contains(ctxRes.Text, "epsilon") {
		t.Errorf("after_context output %q included line beyond context", ctxRes.Text)
	}

	// Overlapping after_context marks the second match as a match line, not context.
	overlap := call(t, grep.New(), map[string]any{"pattern": "alpha", "path": "a.txt", "ignore_case": true, "after_context": 3}, dir)
	if overlap.IsError || !strings.Contains(overlap.Text, "a.txt:4:ALPHA") || !strings.Contains(overlap.Text, "a.txt:6:alpha") || !strings.Contains(overlap.Text, "3 matches in 1 files") {
		t.Errorf("overlapping after_context output = %q (err=%v)", overlap.Text, overlap.IsError)
	}

	// limit caps results below the tool's maximum and reports elided matches.
	limRes := call(t, grep.New(), map[string]any{"pattern": "alpha", "path": "a.txt", "ignore_case": true, "limit": 2}, dir)
	if limRes.IsError || !strings.Contains(limRes.Text, "1 more matches elided") {
		t.Errorf("limit output = %q (err=%v), want 1 more matches elided", limRes.Text, limRes.IsError)
	}

	// limit cannot exceed the tool's configured MaxMatches.
	cappedTool := &grep.Tool{MaxMatches: 1}
	cappedRes := call(t, cappedTool, map[string]any{"pattern": "alpha", "path": "a.txt", "ignore_case": true, "limit": 10}, dir)
	if cappedRes.IsError || !strings.Contains(cappedRes.Text, "2 more matches elided") {
		t.Errorf("capped limit output = %q (err=%v), want 2 more matches elided", cappedRes.Text, cappedRes.IsError)
	}

	// Negative values fail Prepare.
	for _, raw := range []string{`{"pattern":"a","after_context":-1}`, `{"pattern":"a","limit":-1}`} {
		if _, err := grep.New().Prepare(json.RawMessage(raw), core.PrepareEnv{WorkingDir: dir}); err == nil {
			t.Errorf("Prepare accepted %s", raw)
		}
	}
}

// TestAfterContextDoesNotConsumeLimit covers the interaction between
// after_context and limit: context lines do not starve match slots, and an
// elided match emits no trailing context.
func TestAfterContextDoesNotConsumeLimit(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "MATCH 1\nctx 1a\nctx 1b\nMATCH 2\nctx 2a\nMATCH 3\nafter 3\n")

	// limit: 1 with after_context: 2 keeps the first match and both trailing
	// context lines while eliding MATCH 2 and MATCH 3.
	res1 := call(t, grep.New(), map[string]any{"pattern": "MATCH", "path": "a.txt", "after_context": 2, "limit": 1}, dir)
	if res1.IsError {
		t.Fatalf("after_context+limit=1 failed: %s", res1.Text)
	}
	for _, want := range []string{"a.txt:1:MATCH 1", "a.txt-2-ctx 1a", "a.txt-3-ctx 1b", "3 matches in 1 files", "2 more matches elided"} {
		if !strings.Contains(res1.Text, want) {
			t.Errorf("limit=1 output %q missing %q", res1.Text, want)
		}
	}
	if strings.Contains(res1.Text, "MATCH 2") || strings.Contains(res1.Text, "MATCH 3") || strings.Contains(res1.Text, "after 3") {
		t.Errorf("limit=1 output %q leaked elided match or its context", res1.Text)
	}

	// limit: 2 with after_context: 2 shows both matches and their context, and
	// stops context cleanly before the elided MATCH 3 (no orphan "after 3").
	res2 := call(t, grep.New(), map[string]any{"pattern": "MATCH", "path": "a.txt", "after_context": 2, "limit": 2}, dir)
	if res2.IsError {
		t.Fatalf("after_context+limit=2 failed: %s", res2.Text)
	}
	for _, want := range []string{"a.txt:1:MATCH 1", "a.txt-2-ctx 1a", "a.txt-3-ctx 1b", "a.txt:4:MATCH 2", "a.txt-5-ctx 2a", "1 more matches elided"} {
		if !strings.Contains(res2.Text, want) {
			t.Errorf("limit=2 output %q missing %q", res2.Text, want)
		}
	}
	if strings.Contains(res2.Text, "MATCH 3") || strings.Contains(res2.Text, "after 3") {
		t.Errorf("limit=2 output %q leaked elided match or orphan context", res2.Text)
	}
}

// TestNoMatchesIsAnEmptyResult covers the search that finds nothing.
func TestNoMatchesIsAnEmptyResult(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "nothing here\n")

	res := call(t, grep.New(), map[string]any{"pattern": "needle"}, dir)
	if res.IsError {
		t.Fatalf("the search failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "0 matches in 0 files") {
		t.Errorf("the output is %q, want the empty result", res.Text)
	}
}

// TestAProtectedFileThroughALinkedRootIsSkipped covers a glob naming a
// file through a symlinked root: grep honours it like codegraph does.
func TestAProtectedFileThroughALinkedRootIsSkipped(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, target, "secret.go", "needle secret")
	writeFile(t, target, "open.go", "needle open")
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	tool := grep.New()
	res := callWith(t, tool, map[string]any{"pattern": "needle", "path": "link"}, parent, []string{filepath.Join(link, "secret.go")})
	if !strings.Contains(res.Text, "needle open") || strings.Contains(res.Text, "needle secret") {
		t.Errorf("the output is %q, want only the unprotected file", res.Text)
	}
	if !strings.Contains(res.Text, "1 protected files skipped") {
		t.Errorf("the output is %q, want the protected count", res.Text)
	}
}
