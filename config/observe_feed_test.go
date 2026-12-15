package config_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// TestAFeedAskingForTheObserveSocketTurnsObservationOn covers the opt-in a
// feed manifest makes: a `session:observe_socket` reference makes the
// profile observable and resolves to the socket the server opens for it,
// unless the settings turned observation off.
func TestAFeedAskingForTheObserveSocketTurnsObservationOn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     string
		opens    int
	}{
		{name: "unset", want: "/observe/wire.sock", opens: 1},
		{name: "off", settings: "observe:\n  enabled: false\n", want: "", opens: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := feedRunManifest(t, "sock", "observesocket", "The observe socket.", map[string]string{"POO_OBSERVE_SOCKET": "session:observe_socket"})
			settings, err := config.Parse([]byte(theFeedsSettings(manifest)+tc.settings+"session:\n  mode: logged\n  dir: "+t.TempDir()+"\n"), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			opens := 0
			runtime := buildWith(t, config.BuildOptions{
				Settings:   settings,
				WorkingDir: t.TempDir(),
				Executors:  theExecutors(),
				ObserveSocket: func() (string, error) {
					opens++
					return "/observe/wire.sock", nil
				},
			})
			defer runtime.Store.Close()
			if got := runtime.Observable(runtime.Profile.Name); got != (tc.want != "") {
				t.Fatalf("Observable = %v, want %v", got, tc.want != "")
			}
			transport := pootest.NewTransport(pootest.Turn{Text: "the answer"})
			runtime.Options.Transport = transport
			sess, err := runtime.CreateSession(context.Background(), runtime.Store, &core.SessionCreatedRecord{
				RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
					SessionID: "s1", Mode: "logged", CreatedAt: "2026-12-15T12:00:00Z", WorkingDir: t.TempDir(),
					Profile: "code", Tools: runtime.Profile.Tools, Model: core.SessionModel{ModelID: "test-model"},
					ContextLimit: 32768},
			})
			if err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			defer sess.Close()
			waitUntil(t, "the feed's socket path", func() bool {
				return theModelRead(transport, `<feed name="sock">socket=[`+tc.want+`]</feed>`, core.FeedOrigin("sock"))
			})
			if opens != tc.opens {
				t.Fatalf("the socket opened %d times, want %d", opens, tc.opens)
			}
		})
	}
}

// TestGlobalObserveEnabledMakesEveryProfileObservable covers the settings-level
// switch: observe.enabled in the settings makes profiles without their own
// observe key visible, and a profile's explicit false still wins.
func TestGlobalObserveEnabledMakesEveryProfileObservable(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extra      string
		profile    string
		observable bool
	}{
		{name: "global on", extra: "observe:\n  enabled: true\n", profile: "", observable: true},
		{name: "profile off", extra: "observe:\n  enabled: true\nprofiles:\n  quiet:\n    base: code\n    observe: {enabled: false}\n", profile: "quiet", observable: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.extra), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			runtime := build(t, settings, config.Overrides{})
			defer runtime.Store.Close()
			name := runtime.Profile.Name
			if tc.profile != "" {
				name = tc.profile
			}
			if got := runtime.Observable(name); got != tc.observable {
				t.Fatalf("Observable(%q) = %v, want %v", name, got, tc.observable)
			}
		})
	}
}
