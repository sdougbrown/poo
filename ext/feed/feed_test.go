package feed_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/cli-registry"
	"github.com/sdougbrown/poo/ext/feed"
	"github.com/sdougbrown/poo/safety/exec"
)

// writeManifest writes a manifest with the given feeds and returns its
// directory.
func writeManifest(t *testing.T, feeds map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"version": 1, "feeds": feeds})
	if err != nil {
		t.Fatalf("encoding the manifest: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "feeds.json"), body, 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	return dir
}

// theBrokerFeeds are two feeds a set holds: the names are chosen so the
// name order is not the file order.
func theBrokerFeeds() map[string]any {
	return map[string]any{
		"avenor-broker": map[string]any{
			"description": "Messages from other agents on the avenor broker.",
			"command":     []string{"avenor", "feed", "broker"},
			"env":         map[string]any{"AVENOR_BROKER_TOKEN": "env:AVENOR_BROKER_TOKEN", "AVENOR_BROKER_URL": "https://avenor.example"},
			"restart":     true,
			"on_idle":     "wake",
		},
		"ci-watch": map[string]any{
			"description": "Messages from the CI watcher.",
			"command":     []string{"ci-watch", "--poll"},
			"on_idle":     "hold",
		},
	}
}

// TestALoadedSetHoldsItsSpecsInNameOrder covers the load: every manifest
// the settings name is loaded, and the specs come back in name order.
func TestALoadedSetHoldsItsSpecsInNameOrder(t *testing.T) {
	set, err := feed.Load(writeManifest(t, theBrokerFeeds()))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	specs := set.Specs()
	if len(specs) != 2 {
		t.Fatalf("the set holds %d specs, want 2", len(specs))
	}
	if specs[0].Name != "avenor-broker" || specs[1].Name != "ci-watch" {
		t.Errorf("the specs are %q and %q, want name order", specs[0].Name, specs[1].Name)
	}
	if set.Len() != 2 {
		t.Errorf("Len is %d, want 2", set.Len())
	}
	broker := specs[0]
	if broker.Description != "Messages from other agents on the avenor broker." {
		t.Errorf("the description is %q", broker.Description)
	}
	if strings.Join(broker.Command, " ") != "avenor feed broker" {
		t.Errorf("the command is %v", broker.Command)
	}
	if !broker.Restart || broker.OnIdle != "wake" {
		t.Errorf("the manifest's restart and on_idle did not hold: %+v", broker)
	}
	if len(broker.Env) != 2 || broker.Env[0].Name != "AVENOR_BROKER_TOKEN" || broker.Env[1].Name != "AVENOR_BROKER_URL" {
		t.Errorf("the env bindings are %+v, want name order", broker.Env)
	}
	if !broker.Env[0].Reference || broker.Env[0].From != "AVENOR_BROKER_TOKEN" {
		t.Errorf("the token binding is %+v, want an env: reference", broker.Env[0])
	}
	if broker.Env[1].Reference || broker.Env[1].Value != "https://avenor.example" {
		t.Errorf("the url binding is %+v, want a literal", broker.Env[1])
	}
}

// TestAnEmptySetIsNilSafe covers the reads: a set the settings do not
// name is nil, and reading it holds nothing.
func TestAnEmptySetIsNilSafe(t *testing.T) {
	var set *feed.Set
	if set.Len() != 0 || set.Specs() != nil {
		t.Errorf("the nil set reads as %d specs %v", set.Len(), set.Specs())
	}
}

// TestSpecsAreACopy covers the read: a caller may reorder the list or
// change a spec's command or env without touching the set.
func TestSpecsAreACopy(t *testing.T) {
	set, err := feed.Load(writeManifest(t, theBrokerFeeds()))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	specs := set.Specs()
	specs[0], specs[1] = specs[1], specs[0]
	if set.Specs()[0].Name != "avenor-broker" {
		t.Error("reordering a Specs list reordered the set")
	}
	specs[0].Command[0] = "changed"
	specs[1].Env[0].Value = "changed"
	for _, spec := range set.Specs() {
		if spec.Command[0] == "changed" {
			t.Error("changing a spec's command changed the set")
		}
		for _, binding := range spec.Env {
			if binding.Value == "changed" {
				t.Error("changing a spec's env changed the set")
			}
		}
	}
}

// TestAScriptFilterLoadsWithItsCommand covers the manifest's second filter
// kind: the command an operator names is the spec's, and a copy of the spec
// does not share it.
func TestAScriptFilterLoadsWithItsCommand(t *testing.T) {
	set, err := feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{"command": []string{"sh", "-c", "cat"}}},
	}))
	if err != nil {
		t.Fatalf("loading the manifest: %v", err)
	}
	specs := set.Specs()
	filter := specs[0].Filter
	if filter == nil || !filter.Script() {
		t.Fatalf("the spec's filter is %+v, want a command filter", filter)
	}
	if got := strings.Join(filter.Command, " "); got != "sh -c cat" {
		t.Errorf("the filter's command is %q, want the manifest's", got)
	}
	if filter.Question != "" || filter.MinNoProbability != 0 || filter.Data != nil {
		t.Errorf("the command filter carries a question (%q, %v) or data (%v)", filter.Question, filter.MinNoProbability, filter.Data)
	}
	// A copy of the spec owns its argv, so a consumer that changes one
	// cannot change what the next run starts.
	specs[0].Filter.Command[0] = "changed"
	if set.Specs()[0].Filter.Command[0] != "sh" {
		t.Error("changing a copy's filter command changed the set")
	}
}

// TestAQuestionFilterLoadsItsDataKeys covers the question filter's data
// list: the keys a manifest selects are the spec's, in the order it wrote
// them, and the list is the spec's own rather than the loader's.
func TestAQuestionFilterLoadsItsDataKeys(t *testing.T) {
	set, err := feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{
			"command": []string{"true"},
			"filter":  map[string]any{"question": "Deliver this?", "min_no_probability": 0.9, "data": []string{"author", "body"}},
		},
	}))
	if err != nil {
		t.Fatalf("loading the manifest: %v", err)
	}
	specs := set.Specs()
	filter := specs[0].Filter
	if filter == nil || filter.Script() {
		t.Fatalf("the spec's filter is %+v, want a question filter", filter)
	}
	if !slices.Equal(filter.Data, []string{"author", "body"}) {
		t.Errorf("the filter's data is %v, want the manifest's keys in order", filter.Data)
	}
	// A copy of the spec owns its list, so a consumer that changes one
	// cannot change what the next record is asked about.
	specs[0].Filter.Data[0] = "changed"
	if got := set.Specs()[0].Filter.Data; !slices.Equal(got, []string{"author", "body"}) {
		t.Errorf("changing a copy's data changed the set: %v", got)
	}
}

// TestACommandFilterRefusesADataList covers the refusal: a command filter
// is handed the whole record, so a data list of its own is a manifest that
// does not hold. The refusal holds for an empty list too: naming the key
// says the manifest expected a question filter's screening.
func TestACommandFilterRefusesADataList(t *testing.T) {
	for _, data := range [][]string{{"author"}, {}} {
		t.Run(strings.Join(append([]string{"data"}, data...), ","), func(t *testing.T) {
			_, err := feed.Load(writeManifest(t, map[string]any{
				"broker": map[string]any{
					"command": []string{"true"},
					"filter":  map[string]any{"command": []string{"jq"}, "data": data},
				},
			}))
			if err == nil {
				t.Fatal("the load accepted a data list on a command filter")
			}
			if !strings.Contains(err.Error(), "filter.data") {
				t.Errorf("the failure %q does not name filter.data", err)
			}
		})
	}
}

// TestResolveEnvCoversLiteralsReferencesAndBenignNames covers the
// resolution: the benign names come from the lookup, the manifest's
// literals pass through, and its references resolve against it.
func TestResolveEnvCoversLiteralsReferencesAndBenignNames(t *testing.T) {
	set, err := feed.Load(writeManifest(t, theBrokerFeeds()))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	lookup := func(name string) (string, bool) {
		switch name {
		case "PATH", "AVENOR_BROKER_TOKEN":
			return "value-of-" + strings.ToLower(name), true
		}
		return "", false
	}
	env, err := set.Specs()[0].ResolveEnvScoped(lookup, nil)
	if err != nil {
		t.Fatalf("resolving the env: %v", err)
	}
	want := []string{
		"PATH=value-of-path",
		"AVENOR_BROKER_TOKEN=value-of-avenor_broker_token",
		"AVENOR_BROKER_URL=https://avenor.example",
	}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Errorf("the env is %v, want %v", env, want)
	}

	// A feed with no env entries still gets the benign names.
	env, err = set.Specs()[1].ResolveEnvScoped(lookup, nil)
	if err != nil {
		t.Fatalf("resolving the env of a feed with none: %v", err)
	}
	if strings.Join(env, "\n") != "PATH=value-of-path" {
		t.Errorf("the env of a feed with none is %v, want only PATH", env)
	}
}

// TestAMissingReferenceNamesTheVariable covers the gate: a manifest
// reference the lookup cannot resolve fails, and the failure names the
// variable.
func TestAMissingReferenceNamesTheVariable(t *testing.T) {
	set, err := feed.Load(writeManifest(t, theBrokerFeeds()))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	_, err = set.Specs()[0].ResolveEnvScoped(func(string) (string, bool) { return "", false }, nil)
	if err == nil {
		t.Fatal("a missing reference resolved")
	}
	if !strings.Contains(err.Error(), "AVENOR_BROKER_TOKEN") {
		t.Errorf("the failure %q does not name the variable", err)
	}
}

// TestABareEnvReferenceIsMissing covers `env:` with no name: it is a
// reference to no variable, not the empty literal.
func TestABareEnvReferenceIsMissing(t *testing.T) {
	set, err := feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}, "env": map[string]string{"TOKEN": "env:"}},
	}))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	if _, err := set.Specs()[0].ResolveEnvScoped(func(string) (string, bool) { return "set", true }, nil); err == nil {
		t.Fatal("a bare env: reference resolved")
	}
}

// TestAnOptionalEnvReferenceOmitsAbsentVariables covers `env?:NAME`: when the
// host lookup carries the variable it is forwarded, when absent it is omitted
// without failing the attempt, and bare `env?:` still fails closed.
func TestAnOptionalEnvReferenceOmitsAbsentVariables(t *testing.T) {
	set, err := feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{
			"command": []string{"true"},
			"env": map[string]string{
				"PRESENT": "env?:HOST_PRESENT",
				"ABSENT":  "env?:HOST_ABSENT",
				"LITERAL": "fixed",
			},
		},
	}))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	env, err := set.Specs()[0].ResolveEnvScoped(func(name string) (string, bool) {
		if name == "HOST_PRESENT" {
			return "val", true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatalf("resolving optional env: %v", err)
	}
	want := []string{"LITERAL=fixed", "PRESENT=val"}
	if !slices.Equal(env, want) {
		t.Errorf("the env is %v, want %v", env, want)
	}

	bare, err := feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}, "env": map[string]string{"TOKEN": "env?:"}},
	}))
	if err != nil {
		t.Fatalf("loading bare optional manifest: %v", err)
	}
	if _, err := bare.Specs()[0].ResolveEnvScoped(func(string) (string, bool) { return "set", true }, nil); err == nil {
		t.Fatal("a bare env?: reference resolved")
	}
}

// TestASessionReferenceStaysUnresolvedUntilTheAttempt covers a
// manifest's `session:id`: the load keeps it as a session reference,
// resolving it needs the session's ID, and a reference to a name the
// session scope does not carry fails with the reference named.
func TestASessionReferenceStaysUnresolvedUntilTheAttempt(t *testing.T) {
	set, err := feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}, "env": map[string]string{"WHINNY_SESSION_ID": "session:id", "TOKEN": "env:TOKEN"}},
	}))
	if err != nil {
		t.Fatalf("loading the manifests: %v", err)
	}
	spec := set.Specs()[0]
	if len(spec.Env) != 2 || !spec.Env[1].Reference || spec.Env[1].Scope != cliregistry.SessionScope || spec.Env[1].From != "id" {
		t.Fatalf("the session binding is %+v, want a session:id reference", spec.Env)
	}

	// Without a session resolver, the session reference does not resolve.
	if _, err := spec.ResolveEnvScoped(func(string) (string, bool) { return "set", true }, nil); err == nil {
		t.Fatal("a session reference resolved without the session")
	}

	// With one, it resolves beside the environment reference. The
	// benign names stay out: the lookup holds only what it declares.
	env, err := spec.ResolveEnvScoped(
		func(name string) (string, bool) {
			return map[string]string{"TOKEN": "the-token"}[name], name == "TOKEN"
		},
		exec.SessionScope("sess-01"),
	)
	if err != nil {
		t.Fatalf("resolving the env: %v", err)
	}
	want := []string{"TOKEN=the-token", "WHINNY_SESSION_ID=sess-01"}
	if !slices.Equal(env, want) {
		t.Errorf("the env is %v, want %v", env, want)
	}

	// A manifest's max_pending rides the spec, so the config layer can
	// hand the core the feed's own cap.
	set, err = feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}, "max_pending": 3},
	}))
	if err != nil {
		t.Fatalf("loading the manifest: %v", err)
	}
	if got := set.Specs()[0].MaxPending; got != 3 {
		t.Errorf("the spec's MaxPending is %d, want 3", got)
	}

	// A name the session scope does not carry fails the load: the feed
	// would never resolve it, and a feed that starts and then fails
	// every attempt is worse than a manifest that does not load.
	_, err = feed.Load(writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}, "env": map[string]string{"SESSION": "session:run_id"}},
	}))
	if err == nil || !strings.Contains(err.Error(), "session:run_id") {
		t.Errorf("the load accepted an unknown session reference: %v", err)
	}
}

// TestALoadRefusesBrokenManifests covers the validation: a manifest that
// does not hold fails the load, and the failure names the file and the
// feed.
func TestALoadRefusesBrokenManifests(t *testing.T) {
	tests := []struct {
		name  string
		feeds map[string]any
		want  []string
	}{
		{
			name: "unknown field on the feed",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "restart_at": 5},
			},
			want: []string{"broker", "unknown field", "restart_at"},
		},
		{
			name: "negative max_pending",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "max_pending": -1},
			},
			want: []string{"broker", "max_pending"},
		},
		{
			name: "invalid on_idle",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "on_idle": "sleep"},
			},
			want: []string{"broker", "on_idle", `"sleep"`},
		},
		{
			name: "blank filter question",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{"question": "  ", "min_no_probability": 0.9}},
			},
			want: []string{"broker", "filter.question"},
		},
		{
			name: "filter threshold allows a tie",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{"question": "Deliver this?", "min_no_probability": 0.5}},
			},
			want: []string{"broker", "filter.min_no_probability"},
		},
		{
			name: "both filter kinds",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{"command": []string{"jq"}, "question": "Deliver this?", "min_no_probability": 0.9}},
			},
			want: []string{"broker", "filter.command", "filter.question"},
		},
		{
			name: "filter threshold on a command filter",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{"command": []string{"jq"}, "min_no_probability": 0.9}},
			},
			want: []string{"broker", "filter.min_no_probability"},
		},
		{
			name: "empty filter command",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{"command": []string{""}}},
			},
			want: []string{"broker", "filter", "command"},
		},
		{
			name: "empty filter",
			feeds: map[string]any{
				"broker": map[string]any{"command": []string{"true"}, "filter": map[string]any{}},
			},
			want: []string{"broker", "filter.command"},
		},
		{
			name:  "invalid name",
			feeds: map[string]any{"Broker": map[string]any{"command": []string{"true"}}},
			want:  []string{"Broker", "name"},
		},
		{
			name:  "empty command",
			feeds: map[string]any{"broker": map[string]any{"command": []string{}}},
			want:  []string{"broker", "command"},
		},
		{
			name:  "no command",
			feeds: map[string]any{"broker": map[string]any{"description": "no command"}},
			want:  []string{"broker", "command"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeManifest(t, tt.feeds)
			path := filepath.Join(dir, "feeds.json")
			_, err := feed.Load(path)
			if err == nil {
				t.Fatal("the load accepted a broken manifest")
			}
			if !strings.Contains(err.Error(), "feeds.json") {
				t.Errorf("the failure %q does not name the file", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the failure %q does not carry %q", err, want)
				}
			}
		})
	}
}

// TestALoadRefusesAnUnknownTopLevelField covers the envelope: a field
// the loader does not know at the top of the manifest fails the load.
func TestALoadRefusesAnUnknownTopLevelField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "feeds.json")
	body := `{"version": 1, "feeds": {}, "hooks": {}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	_, err := feed.Load(path)
	if err == nil {
		t.Fatal("the load accepted an unknown top-level field")
	}
	if !strings.Contains(err.Error(), "hooks") || !strings.Contains(err.Error(), "feeds.json") {
		t.Errorf("the failure %q does not name the field and the file", err)
	}
}

// TestALoadRefusesAnotherVersion covers the version: a manifest written
// for another loader fails, and the failure names the file.
func TestALoadRefusesAnotherVersion(t *testing.T) {
	dir := t.TempDir()
	body, err := json.Marshal(map[string]any{"version": 2, "feeds": map[string]any{}})
	if err != nil {
		t.Fatalf("encoding the manifest: %v", err)
	}
	path := filepath.Join(dir, "feeds.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	_, err = feed.Load(path)
	if err == nil {
		t.Fatal("the load accepted another version")
	}
	if !strings.Contains(err.Error(), "version 2") || !strings.Contains(err.Error(), "feeds.json") {
		t.Errorf("the failure %q does not name the file and the version", err)
	}
}

// TestANameDefinedTwiceNamesBothFiles covers the duplicate: a feed name
// two manifests define fails the load, and the failure names both files.
func TestANameDefinedTwiceNamesBothFiles(t *testing.T) {
	feeds := map[string]any{
		"broker": map[string]any{"command": []string{"true"}},
	}
	one, two := writeManifest(t, feeds), writeManifest(t, feeds)
	_, err := feed.Load(one, two)
	if err == nil {
		t.Fatal("the load accepted a name two manifests define")
	}
	if !strings.Contains(err.Error(), filepath.Base(one)) || !strings.Contains(err.Error(), filepath.Base(two)) {
		t.Errorf("the failure %q does not name both files", err)
	}
}

// TestAMissingPathNamesTheFile covers the discovery: a path that is not
// there fails the load, and the failure names it.
func TestAMissingPathNamesTheFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "feeds.json")
	_, err := feed.Load(missing)
	if err == nil {
		t.Fatal("the load accepted a path that is not there")
	}
	if !strings.Contains(err.Error(), "feeds.json") {
		t.Errorf("the failure %q does not name the file", err)
	}
}

// TestADirectoryHoldsItsManifestFiles covers the directory form: a
// directory's *.json, *.yaml and *.toml files are the manifests, and the
// other files are not.
func TestADirectoryHoldsItsManifestFiles(t *testing.T) {
	dir := writeManifest(t, map[string]any{
		"broker": map[string]any{"command": []string{"true"}},
	})
	yaml := "version: 1\nfeeds:\n  ci-watch:\n    command: [ci-watch, --poll]\n"
	if err := os.WriteFile(filepath.Join(dir, "more.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("writing the yaml manifest: %v", err)
	}
	toml := "version = 1\n[feeds.git-feedback]\ncommand = [\"git-feedback\", \"wait\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "review.toml"), []byte(toml), 0o600); err != nil {
		t.Fatalf("writing the toml manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a manifest"), 0o600); err != nil {
		t.Fatalf("writing the notes: %v", err)
	}
	set, err := feed.Load(dir)
	if err != nil {
		t.Fatalf("loading the directory: %v", err)
	}
	if set.Len() != 3 || set.Specs()[0].Name != "broker" || set.Specs()[1].Name != "ci-watch" || set.Specs()[2].Name != "git-feedback" {
		t.Errorf("the directory loaded %+v, want the three feeds", set.Specs())
	}
}
