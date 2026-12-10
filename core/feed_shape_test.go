package core_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/feed"
	"github.com/sdougbrown/poo/internal/scopeschema"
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
			loaded := loadFeedShape(t, tc.kind, tc.targets, nil) == nil
			declared := declareFeedShape(t, core.FeedSpec{Name: "inbox", Kind: tc.kind, Target: tc.targets, Run: waitingFeed}) == nil
			if loaded != tc.want {
				t.Fatalf("the manifest loader accepted the shape: %v, want %v", loaded, tc.want)
			}
			if declared != loaded {
				t.Fatalf("the session declared the shape: %v, the manifest loader: %v; the two validators must agree", declared, loaded)
			}
		})
	}
}

// TestTheFeedShapeValidatorsRefuseAnInvalidKindOrTarget covers the values a
// declaration may not name at all: a kind or target neither validator knows,
// and a target list that names one twice. A refusal is not enough here: the
// pairing rule refuses these shapes too, so the session would refuse a feed
// whose values it never checked. Each validator must name the fault the shared
// rule reported, in the words its side of the boundary uses.
//
// Each probe is first shown to be a fault of the shared rule, so the values
// here stay a check of both validators rather than of what this test believes
// the kinds and targets are.
func TestTheFeedShapeValidatorsRefuseAnInvalidKindOrTarget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		targets  []string
		fault    scopeschema.FeedTargetsFault
		manifest string
		declared string
	}{
		{
			name: "an unknown kind", kind: "events", targets: []string{"model"},
			fault: scopeschema.FeedTargetsUnknownKind, manifest: "has a kind", declared: "unknown kind",
		},
		{
			name: "an unknown target", kind: "messages", targets: []string{"stderr"},
			fault: scopeschema.FeedTargetsUnknownTarget, manifest: "has a target", declared: "unknown target",
		},
		{
			name: "a target named twice", kind: "state", targets: []string{"view", "view"},
			fault:    scopeschema.FeedTargetsDuplicateTarget,
			manifest: `lists target "view" more than once`, declared: `lists target "view" more than once`,
		},
		{
			name: "an unknown target named twice", kind: "messages", targets: []string{"stderr", "stderr"},
			fault: scopeschema.FeedTargetsUnknownTarget, manifest: "has a target", declared: "unknown target",
		},
		{
			name: "a target named twice before an unknown one", kind: "state", targets: []string{"view", "view", "stderr"},
			fault:    scopeschema.FeedTargetsDuplicateTarget,
			manifest: `lists target "view" more than once`, declared: `lists target "view" more than once`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if fault, _ := scopeschema.CheckFeedTargets(tc.kind, tc.targets); fault != tc.fault {
				t.Fatalf("the shared rule no longer faults %s, so the value no longer probes a validator", tc.name)
			}
			if err := loadFeedShape(t, tc.kind, tc.targets, nil); err == nil {
				t.Fatalf("the manifest loader accepted %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.manifest) {
				t.Fatalf("the manifest loader refused %s as %q, want it to name the fault %q", tc.name, err, tc.manifest)
			}
			spec := core.FeedSpec{Name: "inbox", Kind: tc.kind, Target: tc.targets, Run: waitingFeed}
			if err := declareFeedShape(t, spec); err == nil {
				t.Fatalf("the session accepted %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.declared) {
				t.Fatalf("the session refused %s as %q, want it to name the fault %q", tc.name, err, tc.declared)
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
		spec     func(*core.FeedSpec)
	}{
		{
			name:     "optional",
			manifest: map[string]any{"optional": true},
			spec:     func(spec *core.FeedSpec) { spec.Optional = true },
		},
		{
			name:     "scope",
			manifest: map[string]any{"optional": true, "scope": map[string]any{"repo": map[string]any{"type": "string"}}},
			spec: func(spec *core.FeedSpec) {
				spec.Optional = true
				spec.Scope = []core.FeedScopeField{{Name: "repo", Type: "string"}}
			},
		},
		{
			name:     "a command filter",
			manifest: map[string]any{"filter": map[string]any{"command": []string{"cat"}}},
			spec:     func(spec *core.FeedSpec) { spec.ScriptFilter = true },
		},
		{
			name:     "a filter question",
			manifest: map[string]any{"filter": map[string]any{"question": "is it urgent?", "min_no_probability": 0.8}},
			spec:     func(spec *core.FeedSpec) { spec.FilterQuestion = "is it urgent?" },
		},
		{
			name:     "on_idle",
			manifest: map[string]any{"on_idle": "wake"},
			spec:     func(spec *core.FeedSpec) { spec.OnIdle = core.OnIdleWake },
		},
		{
			name:     "max_pending",
			manifest: map[string]any{"max_pending": 5},
			spec:     func(spec *core.FeedSpec) { spec.MaxPending = 5 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := core.FeedSpec{Name: "status", Kind: core.FeedKindState, Target: view, Run: waitingFeed}
			tc.spec(&spec)
			if loadFeedShape(t, "state", view, tc.manifest) == nil {
				t.Fatalf("the manifest loader accepted a state feed targeting view with %s", tc.name)
			}
			if declareFeedShape(t, spec) == nil {
				t.Fatalf("the session accepted a state feed targeting view with %s", tc.name)
			}
		})
	}
}

// loadFeedShape loads a feed that declares kind and targets, with extra added
// to its entry, and returns what the manifest loader made of it.
func loadFeedShape(t *testing.T, kind string, targets []string, extra map[string]any) error {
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
	return err
}

// declareFeedShape returns what the session made of the spec.
func declareFeedShape(t *testing.T, spec core.FeedSpec) error {
	t.Helper()
	s, err := core.New(testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}), core.WithFeeds(spec))
	if s != nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return err
}
