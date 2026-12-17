package config_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

const lateFeedManifest = `{"version":1,"feeds":{"late":{"command":["sh","-c","printf '%s\\n' '{\"text\":\"first\"}' '{\"text\":\"second\"}'; exec tail -f /dev/null"],"restart":true,"optional":true}}}`

func writeReloadManifest(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func reloadSession(t *testing.T, settings *config.Settings) (*core.Session, *pootest.Sink) {
	t.Helper()
	runtime := build(t, settings, config.Overrides{})
	sink := pootest.NewSink()
	runtime.Options.Sink = sink
	runtime.Options.Transport = pootest.NewTransport(subscribePromptTurn("late", nil), ackTurn)
	sess, err := core.New(runtime.Options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess, sink
}

func subscribeLateFeed(t *testing.T, sess *core.Session, sink *pootest.Sink) *core.ToolResultRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := sess.Prompt(ctx, "subscribe to late"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	results := subscribeResults(sink)
	if len(results) != 1 {
		t.Fatalf("subscribe results: %v", results)
	}
	return results[0]
}

func TestSubscribeReloadsAFeedAddedAfterSessionStart(t *testing.T) {
	dir := t.TempDir()
	writeReloadManifest(t, dir, "startup", `{"version":1,"feeds":{"existing":{"command":["false"],"optional":true}}}`)
	settings := commandSettings(t, map[string]any{"feeds": map[string]any{
		"defaults": false, "paths": []string{dir}, "reload": true,
		"ad_hoc": map[string]any{"enabled": true, "lifetime_s": 1},
	}})
	sess, sink := reloadSession(t, settings)
	writeReloadManifest(t, dir, "new", lateFeedManifest)
	result := subscribeLateFeed(t, sess, sink)
	if result.IsError || !strings.Contains(result.Text, "The feed late is running") || strings.Contains(result.Text, "stops after") {
		t.Fatalf("want a regular manifest subscription, got %+v", result)
	}
	if texts := waitForQueued(t, sink, 2); texts[0] != `<feed name="late">first</feed>` || texts[1] != `<feed name="late">second</feed>` {
		t.Fatalf("feed texts = %v, want first and second", texts)
	}
}

func TestSubscribeDoesNotReloadFeedsByDefault(t *testing.T) {
	dir := t.TempDir()
	settings := commandSettings(t, map[string]any{"feeds": map[string]any{"defaults": false, "paths": []string{dir}}})
	sess, sink := reloadSession(t, settings)
	writeReloadManifest(t, dir, "new", lateFeedManifest)
	result := subscribeLateFeed(t, sess, sink)
	if !result.IsError || !strings.Contains(result.Text, `the feed "late" is not one this session starts on demand`) || !strings.Contains(result.Text, "feeds.reload") {
		t.Fatalf("want an unknown feed error with opt-in hint, got %+v", result)
	}
}

func TestSubscribeRejectsBadFeedReloadWithoutStoppingRunningFeed(t *testing.T) {
	const startup = `{"version":1,"feeds":{"existing":{"command":["sh","-c","exec tail -f /dev/null"]}}}`
	for _, tc := range []struct{ name, file, manifest, want string }{
		{"collision", "bad", `{"version":1,"feeds":{"existing":{"command":["false"]}}}`, `feed "existing" is defined in both`},
		{"changed", "startup", `{"version":1,"feeds":{"existing":{"command":["false"]}}}`, `feed "existing" collides with a loaded feed`},
		{"invalid", "bad", `{"version":99,"feeds":{}}`, "unsupported version 99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeReloadManifest(t, dir, "startup", startup)
			settings := commandSettings(t, map[string]any{"feeds": map[string]any{
				"defaults": false, "paths": []string{dir}, "reload": true,
			}})
			sess, sink := reloadSession(t, settings)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := sink.WaitRecords(ctx, "feed.started", 1); err != nil {
				t.Fatal(err)
			}
			writeReloadManifest(t, dir, "new", lateFeedManifest)
			writeReloadManifest(t, dir, tc.file, tc.manifest)
			result := subscribeLateFeed(t, sess, sink)
			if !result.IsError || !strings.Contains(result.Text, tc.want) {
				t.Fatalf("want reload error %q, got %+v", tc.want, result)
			}
			if starts, ends := feedStartsOf(sink), feedEndsOf(sink); starts != 1 || len(ends) != 0 {
				t.Fatalf("running feed changed: %d starts, %v ends", starts, ends)
			}
		})
	}
}
