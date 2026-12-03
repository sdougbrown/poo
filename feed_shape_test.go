package poo_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/feed"
)

// A feed's shape is judged twice, on either side of a boundary neither
// validator may cross: the manifest loader decides which kind and target
// combinations it loads and which model-only keys a view feed refuses, and
// the session's build decides the same from the spec the manifest becomes.
// A shape the loader accepts and the build refuses is a manifest that loads
// and then fails at the session's construction, so the two are pinned
// together here.

// TestTheFeedShapeValidatorsAgree covers the kind and target combinations:
// the loader and the build accept and refuse the same ones.
func TestTheFeedShapeValidatorsAgree(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		targets []string
		want    bool
	}{
		{name: "messages to the model", kind: "messages", targets: []string{"model"}, want: true},
		{name: "messages to the default target", kind: "messages", want: true},
		{name: "no kind to the model", want: true},
		{name: "state to the view", kind: "state", targets: []string{"view"}, want: true},
		{name: "state to the default target", kind: "state"},
		{name: "state to the model", kind: "state", targets: []string{"model"}},
		{name: "messages to the view", kind: "messages", targets: []string{"view"}},
		{name: "messages to both", kind: "messages", targets: []string{"model", "view"}},
		{name: "state to both", kind: "state", targets: []string{"model", "view"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loaded := loadFeedShape(t, tc.kind, tc.targets, nil)
			declared := declareFeedShape(t, poo.FeedSpec{Name: "inbox", Kind: tc.kind, Target: tc.targets, Run: waitingFeed})
			if loaded != tc.want {
				t.Fatalf("the manifest loader accepted the shape: %v, want %v", loaded, tc.want)
			}
			if declared != loaded {
				t.Fatalf("the session declared the shape: %v, the manifest loader: %v; the two validators must agree", declared, loaded)
			}
		})
	}
}

// TestTheFeedShapeValidatorsRefuseTheSameModelOnlyKeys covers the keys a
// state feed targeting view refuses: each key the loader refuses is one the
// build refuses too, written as the manifest's key and as the field it
// becomes.
func TestTheFeedShapeValidatorsRefuseTheSameModelOnlyKeys(t *testing.T) {
	view := []string{"view"}
	for _, tc := range []struct {
		name     string
		manifest map[string]any
		spec     func(*poo.FeedSpec)
	}{
		{
			name:     "optional",
			manifest: map[string]any{"optional": true},
			spec:     func(spec *poo.FeedSpec) { spec.Optional = true },
		},
		{
			name:     "scope",
			manifest: map[string]any{"optional": true, "scope": map[string]any{"repo": map[string]any{"type": "string"}}},
			spec: func(spec *poo.FeedSpec) {
				spec.Optional = true
				spec.Scope = []poo.FeedScopeField{{Name: "repo", Type: "string"}}
			},
		},
		{
			name:     "a command filter",
			manifest: map[string]any{"filter": map[string]any{"command": []string{"cat"}}},
			spec:     func(spec *poo.FeedSpec) { spec.ScriptFilter = true },
		},
		{
			name:     "a filter question",
			manifest: map[string]any{"filter": map[string]any{"question": "is it urgent?", "min_no_probability": 0.8}},
			spec:     func(spec *poo.FeedSpec) { spec.FilterQuestion = "is it urgent?" },
		},
		{
			name:     "on_idle",
			manifest: map[string]any{"on_idle": "wake"},
			spec:     func(spec *poo.FeedSpec) { spec.OnIdle = poo.OnIdleWake },
		},
		{
			name:     "max_pending",
			manifest: map[string]any{"max_pending": 5},
			spec:     func(spec *poo.FeedSpec) { spec.MaxPending = 5 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := poo.FeedSpec{Name: "status", Kind: poo.FeedKindState, Target: view, Run: waitingFeed}
			tc.spec(&spec)
			if loadFeedShape(t, "state", view, tc.manifest) {
				t.Fatalf("the manifest loader accepted a state feed targeting view with %s", tc.name)
			}
			if declareFeedShape(t, spec) {
				t.Fatalf("the session accepted a state feed targeting view with %s", tc.name)
			}
		})
	}
}

// loadFeedShape reports whether the manifest loader accepts a feed that
// declares kind and targets, with extra added to its entry.
func loadFeedShape(t *testing.T, kind string, targets []string, extra map[string]any) bool {
	t.Helper()
	entry := map[string]any{"command": []string{"true"}}
	if kind != "" {
		entry["kind"] = kind
	}
	if len(targets) > 0 {
		entry["target"] = targets
	}
	for key, value := range extra {
		entry[key] = value
	}
	encoded, err := json.Marshal(map[string]any{
		"version": 1,
		"feeds":   map[string]any{"inbox": entry},
	})
	if err != nil {
		t.Fatalf("encoding the manifest: %v", err)
	}
	path := filepath.Join(t.TempDir(), "feeds.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	_, err = feed.Load(path)
	return err == nil
}

// declareFeedShape reports whether the session accepts the spec.
func declareFeedShape(t *testing.T, spec poo.FeedSpec) bool {
	t.Helper()
	s, err := poo.New(testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}), poo.WithFeeds(spec))
	if s != nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return err == nil
}
