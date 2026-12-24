package main

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config/schema"
	"github.com/sdougbrown/poo/docs"
)

// isolateNoSettings points the user config and project discovery at empty
// temp directories, so the command runs without a settings file.
func isolateNoSettings(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Chdir(t.TempDir())
}

// TestDocsCommandListsTopics covers `poo docs`: the grouped topic index and
// the footer that names the lookup and search forms.
func TestDocsCommandListsTopics(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, stdout := runCLIWithStdout(t, "docs")
	if code != 0 {
		t.Fatalf("poo docs exited %d: %s", code, stderr)
	}
	for _, want := range []string{
		"getting-started/quickstart",
		"configuration/profiles-and-prompts",
		"reference/settings",
		"poo docs <topic>",
		"poo docs --search <query>",
		"Quickstart",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not hold %q:\n%s", want, stdout)
		}
	}
}

// TestDocsCommandPrintsTopicBody covers `poo docs <topic>` for an exact topic
// and for a short alias, with the frontmatter stripped.
func TestDocsCommandPrintsTopicBody(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, stdout := runCLIWithStdout(t, "docs", "settings")
	if code != 0 {
		t.Fatalf("poo docs settings exited %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "# Settings Reference") {
		t.Errorf("stdout is not the settings page:\n%s", stdout)
	}
	if strings.HasPrefix(strings.TrimSpace(stdout), "---") {
		t.Errorf("stdout keeps the frontmatter:\n%s", stdout)
	}

	code, stderr, stdout = runCLIWithStdout(t, "docs", "profiles")
	if code != 0 {
		t.Fatalf("poo docs profiles exited %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "# Profiles & Prompts") {
		t.Errorf("stdout is not the profiles page:\n%s", stdout)
	}
}

// TestDocsCommandSearches covers `poo docs --search <query>`: the matching
// page and its snippet.
func TestDocsCommandSearches(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, stdout := runCLIWithStdout(t, "docs", "--search", "compaction")
	if code != 0 {
		t.Fatalf("poo docs --search compaction exited %d: %s", code, stderr)
	}
	for _, want := range []string{"capabilities/compaction", "Context Compaction"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout does not hold %q:\n%s", want, stdout)
		}
	}
}

// TestDocsSearchNoMatchExitsOne covers a search with no results.
func TestDocsSearchNoMatchExitsOne(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, stdout := runCLIWithStdout(t, "docs", "--search", "xyzzy-no-such-term")
	if code != 1 {
		t.Errorf("poo docs --search exited %d, want 1; stderr: %s", code, stderr)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Errorf("stdout is %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "no match") && !strings.Contains(stderr, "no matches") {
		t.Errorf("stderr is %q, want it to say there were no matches", stderr)
	}
}

// TestDocsCommandJSON covers the `--json` shapes: metadata for the index, a
// page object with its body, and matches for a search.
func TestDocsCommandJSON(t *testing.T) {
	isolateNoSettings(t)

	code, stderr, stdout := runCLIWithStdout(t, "docs", "--json")
	if code != 0 {
		t.Fatalf("poo docs --json exited %d: %s", code, stderr)
	}
	var index []map[string]any
	if err := json.Unmarshal([]byte(stdout), &index); err != nil {
		t.Fatalf("decoding the index JSON: %v\n%s", err, stdout)
	}
	found := false
	for _, page := range index {
		if page["path"] == "reference/settings" {
			found = true
			if page["title"] == "" || page["description"] == "" {
				t.Errorf("index page %v is missing metadata", page)
			}
			if _, hasBody := page["body"]; hasBody {
				t.Errorf("index page %v carries a body, want metadata only", page)
			}
		}
	}
	if !found {
		t.Error("the index JSON does not hold reference/settings")
	}

	code, stderr, stdout = runCLIWithStdout(t, "docs", "settings", "--json")
	if code != 0 {
		t.Fatalf("poo docs settings --json exited %d: %s", code, stderr)
	}
	var page docs.Page
	if err := json.Unmarshal([]byte(stdout), &page); err != nil {
		t.Fatalf("decoding the page JSON: %v\n%s", err, stdout)
	}
	if page.Path != "reference/settings" || page.Body == "" || page.Title == "" {
		t.Errorf("decoded page is %+v, want the settings page with a body", page)
	}

	code, stderr, stdout = runCLIWithStdout(t, "docs", "--search", "compaction", "--json")
	if code != 0 {
		t.Fatalf("poo docs --search compaction --json exited %d: %s", code, stderr)
	}
	var matches []docs.Match
	if err := json.Unmarshal([]byte(stdout), &matches); err != nil {
		t.Fatalf("decoding the search JSON: %v\n%s", err, stdout)
	}
	if len(matches) == 0 || matches[0].Path != "capabilities/compaction" {
		t.Errorf("search JSON is %+v, want the compaction page first", matches)
	}
}

// TestDocsUnknownTopicExitsTwo covers a bogus topic: a refusal that points at
// `poo docs`.
func TestDocsUnknownTopicExitsTwo(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, _ := runCLIWithStdout(t, "docs", "no-such-topic")
	if code != 2 {
		t.Errorf("poo docs no-such-topic exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "poo docs") {
		t.Errorf("stderr is %q, want it to suggest poo docs", stderr)
	}
}

// TestDocsAmbiguousTopicExitsTwo covers an ambiguous short alias: the refusal
// lists the matching paths.
func TestDocsAmbiguousTopicExitsTwo(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, _ := runCLIWithStdout(t, "docs", "custom")
	if code != 2 {
		t.Errorf("poo docs custom exited %d, want 2", code)
	}
	for _, path := range []string{"extending/custom-binary", "extending/custom-tools-and-prompts"} {
		if !strings.Contains(stderr, path) {
			t.Errorf("stderr %q does not list %s", stderr, path)
		}
	}
}

// TestDocsTopicAndSearchAreExclusive covers the usage refusal when a topic and
// --search are both given.
func TestDocsTopicAndSearchAreExclusive(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, _ := runCLIWithStdout(t, "docs", "settings", "--search", "compaction")
	if code != 2 {
		t.Errorf("poo docs settings --search compaction exited %d, want 2", code)
	}
	if !strings.Contains(stderr, "mutually exclusive") {
		t.Errorf("stderr is %q, want it to say the forms are mutually exclusive", stderr)
	}
}

// TestSchemaCommandPrintsSettings covers `poo schema`: valid JSON equal to the
// embedded settings schema.
func TestSchemaCommandPrintsSettings(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, stdout := runCLIWithStdout(t, "schema")
	if code != 0 {
		t.Fatalf("poo schema exited %d: %s", code, stderr)
	}
	var got, want any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("poo schema printed invalid JSON: %v\n%s", err, stdout)
	}
	if err := json.Unmarshal(schema.Settings, &want); err != nil {
		t.Fatalf("decoding the embedded schema: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("poo schema output does not match schema.Settings")
	}
}

// TestSchemaCommandKeys covers `poo schema --keys`: a sorted, one-per-line
// list of the settings' leaf keys.
func TestSchemaCommandKeys(t *testing.T) {
	isolateNoSettings(t)
	code, stderr, stdout := runCLIWithStdout(t, "schema", "--keys")
	if code != 0 {
		t.Fatalf("poo schema --keys exited %d: %s", code, stderr)
	}
	keys := strings.Fields(stdout)
	if len(keys) == 0 {
		t.Fatal("poo schema --keys printed no keys")
	}
	if !slices.IsSorted(keys) {
		t.Error("poo schema --keys is not sorted")
	}
	for _, want := range []string{"ui", "roles_file", "permission.unmatched", "context.strategy"} {
		if !slices.Contains(keys, want) {
			t.Errorf("the key list does not hold %q", want)
		}
	}
}

// TestDocsAndSchemaWorkWithoutSettings covers the offline promise: both
// commands succeed with no settings file in the isolated config home.
func TestDocsAndSchemaWorkWithoutSettings(t *testing.T) {
	isolateNoSettings(t)
	commands := [][]string{
		{"docs"},
		{"docs", "settings"},
		{"docs", "--search", "compaction"},
		{"schema"},
		{"schema", "--keys"},
	}
	for _, args := range commands {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, stderr, stdout := runCLIWithStdout(t, args...)
			if code != 0 {
				t.Fatalf("poo %s exited %d: %s", strings.Join(args, " "), code, stderr)
			}
			if strings.TrimSpace(stdout) == "" {
				t.Errorf("poo %s printed nothing on stdout", strings.Join(args, " "))
			}
		})
	}
}
