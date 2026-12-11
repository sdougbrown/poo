package feed_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/ext/feed"
)

func TestUnsupportedFeedCombinationsAreRefused(t *testing.T) {
	refused := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{
			name:  "messages_to_view",
			entry: map[string]any{"command": []string{"true"}, "kind": "messages", "target": "view"},
			want:  "not supported yet",
		},
		{
			name:  "default_kind_to_view",
			entry: map[string]any{"command": []string{"true"}, "target": "view"},
			want:  "not supported yet",
		},
		{
			name:  "messages_to_both",
			entry: map[string]any{"command": []string{"true"}, "kind": "messages", "target": []string{"model", "view"}},
			want:  "not supported yet",
		},
		{
			name:  "state_to_model",
			entry: map[string]any{"command": []string{"true"}, "kind": "state", "target": "model"},
			want:  "not supported yet",
		},
		{
			name:  "state_to_default_target",
			entry: map[string]any{"command": []string{"true"}, "kind": "state"},
			want:  "not supported yet",
		},
		{
			name:  "state_to_both",
			entry: map[string]any{"command": []string{"true"}, "kind": "state", "target": []string{"model", "view"}},
			want:  "not supported yet",
		},
		{
			name:  "unknown_kind",
			entry: map[string]any{"command": []string{"true"}, "kind": "events"},
			want:  "kind",
		},
		{
			name:  "unknown_target_string",
			entry: map[string]any{"command": []string{"true"}, "target": "stderr"},
			want:  "target",
		},
		{
			name:  "empty_target_list",
			entry: map[string]any{"command": []string{"true"}, "target": []string{}},
			want:  "target",
		},
		{
			name:  "duplicate_target",
			entry: map[string]any{"command": []string{"true"}, "kind": "state", "target": []string{"view", "view"}},
			want:  "target",
		},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			_, err := feed.Load(writeManifest(t, map[string]any{"probe": tc.entry}))
			if err == nil {
				t.Fatalf("feed.Load accepted %s, want refusal", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}

	// Supported v1 combinations load with normalized kind and target.
	set, err := feed.Load(writeManifest(t, map[string]any{
		"default-model":  map[string]any{"command": []string{"true"}},
		"explicit-model": map[string]any{"command": []string{"true"}, "kind": "messages", "target": "model"},
		"view-string":    map[string]any{"command": []string{"true"}, "kind": "state", "target": "view"},
		"view-list":      map[string]any{"command": []string{"true"}, "kind": "state", "target": []string{"view"}},
	}))
	if err != nil {
		t.Fatalf("feed.Load failed for supported combinations: %v", err)
	}
	byName := map[string]feed.Spec{}
	for _, spec := range set.Specs() {
		byName[spec.Name] = spec
	}
	for _, name := range []string{"default-model", "explicit-model"} {
		spec := byName[name]
		if spec.Kind != feed.KindMessages || !slices.Equal(spec.Target, []string{feed.TargetModel}) {
			t.Errorf("%s: got kind=%q target=%v, want messages/[model]", name, spec.Kind, spec.Target)
		}
	}
	for _, name := range []string{"view-string", "view-list"} {
		spec := byName[name]
		if spec.Kind != feed.KindState || !slices.Equal(spec.Target, []string{feed.TargetView}) {
			t.Errorf("%s: got kind=%q target=%v, want state/[view]", name, spec.Kind, spec.Target)
		}
	}
}

func TestStateFeedManifestKeysAreChecked(t *testing.T) {
	// Every allowed key on a state->view feed is accepted.
	allowed := map[string]any{
		"description": "Live git status for the view.",
		"command":     []string{"git-status-feed"},
		"env":         map[string]any{"FOO": "bar", "SESSION": "session:id"},
		"restart":     true,
		"kind":        "state",
		"target":      "view",
	}
	if _, err := feed.Load(writeManifest(t, map[string]any{"status": allowed})); err != nil {
		t.Fatalf("feed.Load refused valid state->view manifest: %v", err)
	}

	// Each model-only key is refused on state->view, even when set to a zero value.
	refused := []struct {
		name  string
		key   string
		value any
	}{
		{"optional_true", "optional", true},
		{"optional_false", "optional", false},
		{"scope", "scope", map[string]any{"repo": map[string]any{"type": "string"}}},
		{"filter_command", "filter", map[string]any{"command": []string{"cat"}}},
		{"filter_question", "filter", map[string]any{"question": "important?", "min_no_probability": 0.8}},
		{"on_idle_wake", "on_idle", "wake"},
		{"on_idle_empty", "on_idle", ""},
		{"max_pending_positive", "max_pending", 5},
		{"max_pending_zero", "max_pending", 0},
		{"mixed_case_Optional", "Optional", true},
		{"mixed_case_Filter", "Filter", map[string]any{"command": []string{"cat"}}},
		{"mixed_case_ON_IDLE", "ON_IDLE", "wake"},
		{"mixed_case_Max_Pending", "Max_Pending", 5},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			entry := map[string]any{
				"command": []string{"git-status-feed"},
				"kind":    "state",
				"target":  "view",
				tc.key:    tc.value,
			}
			_, err := feed.Load(writeManifest(t, map[string]any{"status": entry}))
			if err == nil {
				t.Fatalf("feed.Load accepted state->view feed with %q", tc.key)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error = %q, want it to name %q", err.Error(), tc.key)
			}
		})
	}
}

func TestAViewFeedOutsideTheUserDirectoryIsSkippedWithAWarning(t *testing.T) {
	userDir := writeManifest(t, map[string]any{
		"user-view": map[string]any{
			"command": []string{"true"},
			"kind":    "state",
			"target":  "view",
		},
		"user-model": map[string]any{
			"command": []string{"true"},
		},
	})
	otherDir := writeManifest(t, map[string]any{
		"project-view": map[string]any{
			"command": []string{"true"},
			"kind":    "state",
			"target":  "view",
		},
		"project-model": map[string]any{
			"command": []string{"true"},
		},
	})
	otherFile := filepath.Join(otherDir, "feeds.json")

	set, warnings, err := feed.LoadFrom([]string{userDir}, userDir, otherDir)
	if err != nil {
		t.Fatalf("feed.LoadFrom failed: %v", err)
	}
	var names []string
	for _, spec := range set.Specs() {
		names = append(names, spec.Name)
	}
	wantNames := []string{"project-model", "user-model", "user-view"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("loaded feeds = %v, want %v", names, wantNames)
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want 1 warning", warnings)
	}
	if !strings.Contains(warnings[0], otherFile) || !strings.Contains(warnings[0], "project-view") {
		t.Errorf("warning %q does not name file %q and feed %q", warnings[0], otherFile, "project-view")
	}

	// A view feed outside the user directory with the same name as a user feed
	// is skipped before merging and does not collide.
	dupDir := t.TempDir()
	dupFile := filepath.Join(dupDir, "dup.json")
	if err := os.WriteFile(dupFile, []byte(`{"version":1,"feeds":{"user-view":{"command":["true"],"kind":"state","target":"view"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	set, warnings, err = feed.LoadFrom([]string{userDir}, userDir, dupFile)
	if err != nil {
		t.Fatalf("feed.LoadFrom failed on shadowed out-of-dir view feed: %v", err)
	}
	if !set.Has("user-view") || !set.Has("user-model") {
		t.Fatalf("expected user feeds to remain loaded, got %+v", set.Specs())
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], dupFile) {
		t.Errorf("warnings = %v, want warning naming %q", warnings, dupFile)
	}
}

// TestAViewFeedInATrustedPathLoads covers the trusted set: every directory the
// operator names is trusted for view-targeted feeds, not only the user feeds
// directory, and a path outside the set is still skipped with a warning.
func TestAViewFeedInATrustedPathLoads(t *testing.T) {
	userDir := writeManifest(t, map[string]any{
		"user-model": map[string]any{"command": []string{"true"}},
	})
	trustedDir := writeManifest(t, map[string]any{
		"trusted-view": map[string]any{"command": []string{"true"}, "kind": "state", "target": "view"},
	})
	untrustedDir := writeManifest(t, map[string]any{
		"other-view": map[string]any{"command": []string{"true"}, "kind": "state", "target": "view"},
	})

	set, warnings, err := feed.LoadFrom([]string{userDir, trustedDir}, userDir, trustedDir, untrustedDir)
	if err != nil {
		t.Fatalf("feed.LoadFrom failed: %v", err)
	}
	if !set.Has("user-model") || !set.Has("trusted-view") {
		t.Fatalf("loaded feeds = %+v, want the user model feed and the trusted view feed", set.Specs())
	}
	if set.Has("other-view") {
		t.Errorf("loaded the view feed outside the trusted set: %+v", set.Specs())
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "other-view") {
		t.Errorf("warnings = %v, want 1 warning naming other-view", warnings)
	}

	// An empty trusted set trusts nothing: the empty root is not the working
	// directory.
	set, warnings, err = feed.LoadFrom(nil, trustedDir)
	if err != nil {
		t.Fatalf("feed.LoadFrom with no trusted roots failed: %v", err)
	}
	if set.Has("trusted-view") {
		t.Errorf("loaded a view feed with no trusted root: %+v", set.Specs())
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "trusted-view") {
		t.Errorf("warnings = %v, want 1 warning naming trusted-view", warnings)
	}
}

func TestLoadFromDeduplicatesUserDirAndClassifiesByPath(t *testing.T) {
	collideDir := t.TempDir()
	userDir := writeManifest(t, map[string]any{
		"user-view": map[string]any{
			"command": []string{"true"},
			"kind":    "state",
			"target":  "view",
		},
		"user-model": map[string]any{
			"command": []string{"true"},
		},
	})
	otherDir := writeManifest(t, map[string]any{
		"project-model": map[string]any{
			"command": []string{"true"},
		},
		"project-view": map[string]any{
			"command": []string{"true"},
			"kind":    "state",
			"target":  "view",
		},
	})
	userFile := filepath.Join(userDir, "feeds.json")

	// Naming the user dir (or a file in it) alongside defaults must not
	// produce a duplicate-definition error.
	set, warnings, err := feed.LoadFrom([]string{userDir}, userDir, userDir, otherDir)
	if err != nil {
		t.Fatalf("feed.LoadFrom([]string{userDir}, userDir, userDir, otherDir): %v", err)
	}
	if !set.Has("user-view") || !set.Has("user-model") || !set.Has("project-model") || set.Has("project-view") {
		t.Fatalf("unexpected specs: %+v", set.Specs())
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "project-view") {
		t.Fatalf("warnings = %v, want 1 warning for project-view", warnings)
	}

	setFile, warnings, err := feed.LoadFrom([]string{userDir}, userDir, userFile)
	if err != nil {
		t.Fatalf("feed.LoadFrom([]string{userDir}, userDir, userFile): %v", err)
	}
	if !setFile.Has("user-view") || !setFile.Has("user-model") || len(warnings) != 0 {
		t.Fatalf("unexpected result for repeated user file: specs=%+v warnings=%v", setFile.Specs(), warnings)
	}

	// Defaults off (userDir not prepended to paths), but userDir explicitly
	// listed in paths: its view entries still load because they are in userDir.
	setExplicit, warnings, err := feed.LoadFrom([]string{userDir}, userFile)
	if err != nil {
		t.Fatalf("feed.LoadFrom([]string{userDir}, userFile): %v", err)
	}
	if !setExplicit.Has("user-view") || !setExplicit.Has("user-model") || len(warnings) != 0 {
		t.Fatalf("explicit user file with defaults off: specs=%+v warnings=%v", setExplicit.Specs(), warnings)
	}

	// Defaults off and only otherDir listed: userDir is not loaded at all,
	// and otherDir's view entry is skipped with a warning.
	setOtherOnly, warnings, err := feed.LoadFrom([]string{userDir}, otherDir)
	if err != nil {
		t.Fatalf("feed.LoadFrom([]string{userDir}, otherDir): %v", err)
	}
	if setOtherOnly.Has("user-view") || setOtherOnly.Has("user-model") {
		t.Fatalf("defaults off with only otherDir should not load userDir feeds: %+v", setOtherOnly.Specs())
	}
	if !setOtherOnly.Has("project-model") || setOtherOnly.Has("project-view") {
		t.Fatalf("defaults off with only otherDir: got %+v", setOtherOnly.Specs())
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "project-view") {
		t.Fatalf("warnings = %v, want 1 warning for project-view", warnings)
	}

	// File discovery orders files by absolute path, and t.TempDir numbers its
	// directories in call order. collideDir is created before userDir, so the
	// colliding file sorts ahead of the user file: a loader that read the user
	// directory in a pass of its own would name the two files the other way
	// round.
	collideFile := filepath.Join(collideDir, "feeds.json")
	if err := os.WriteFile(collideFile, []byte(`{"version":1,"feeds":{"user-model":{"command":["true"]}}}`), 0o600); err != nil {
		t.Fatalf("writing the colliding manifest: %v", err)
	}
	_, wantErr := feed.Load(collideDir, userDir)
	_, _, gotErr := feed.LoadFrom([]string{userDir}, collideDir, userDir)
	if wantErr == nil || gotErr == nil {
		t.Fatalf("expected duplicate errors: Load=%v LoadFrom=%v", wantErr, gotErr)
	}
	if at := strings.Index(wantErr.Error(), collideFile); at < 0 || at > strings.Index(wantErr.Error(), userFile) {
		t.Fatalf("feed.Load named the colliding file late, so the comparison proves nothing: %v", wantErr)
	}
	if gotErr.Error() != wantErr.Error() {
		t.Errorf("duplicate error order mismatch:\ngot:  %s\nwant: %s", gotErr.Error(), wantErr.Error())
	}
}

// TestAnUnreadableUserDirDoesNotFailALoadThatNeverNamesIt covers a load whose
// paths all stay outside the user feeds directory: it trusts no file there, so
// it does not read that directory, and the directory's permissions cannot fail
// it.
func TestAnUnreadableUserDirDoesNotFailALoadThatNeverNamesIt(t *testing.T) {
	otherDir := writeManifest(t, map[string]any{
		"project-model": map[string]any{"command": []string{"true"}},
	})
	userDir := t.TempDir()
	if err := os.Chmod(userDir, 0o000); err != nil {
		t.Fatalf("changing the user directory's mode: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(userDir, 0o700) })
	if _, err := os.ReadDir(userDir); err == nil {
		t.Skip("the user directory is still readable despite mode 000")
	}

	set, warnings, err := feed.LoadFrom([]string{userDir}, otherDir)
	if err != nil {
		t.Fatalf("feed.LoadFrom([]string{userDir}, otherDir) read an unreadable user directory: %v", err)
	}
	if !set.Has("project-model") || len(warnings) != 0 {
		t.Fatalf("specs = %+v, warnings = %v, want the model feed and no warning", set.Specs(), warnings)
	}
}
