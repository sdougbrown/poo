package core_test

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
)

func TestYieldWakesOnce(t *testing.T) {
	for _, wake := range []string{"timeout", "steer", "timer"} {
		t.Run(wake, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				turns := []fakeResponse{
					{calls: []core.ToolCall{{Name: "yield", CallID: "pause", Arguments: []byte(`{"timeout":"10m"}`)}}},
					{text: "awake"},
				}
				if wake == "timer" {
					call := subscribeCall("watch", core.TimerFeedName, map[string]string{"schedule": "6m"})
					turns = append([]fakeResponse{{calls: []core.ToolCall{call}}}, turns...)
					turns = append(turns, fakeResponse{text: "second tick"})
				}
				tr := scripted(turns)
				sink := &recordingSink{}
				s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.TimerFeed()))
				if _, err := s.Prompt(context.Background(), "wait"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if s.State() != core.StateWaiting {
					t.Fatalf("expected waiting, got %s", s.State())
				}
				if wake == "steer" {
					if _, err := s.Send("continue", core.Steer); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				time.Sleep(11 * time.Minute)
				synctest.Wait()
				if s.State() != core.StateSettled {
					t.Fatalf("expected settled, got %s", s.State())
				}
				if wake == "timeout" {
					text, _, ok := deliveredMessage(sink)
					if !ok || !strings.Contains(text, "timer fired") {
						t.Fatalf("missing timer input: %q", text)
					}
				}
				if wake == "timer" {
					if got := len(tr.Requests()); got != 3 {
						t.Fatalf("before second tick: %d requests, want 3", got)
					}
					time.Sleep(2 * time.Minute)
					synctest.Wait()
				}
				if got := len(tr.Requests()); got != len(turns) {
					t.Fatalf("%d requests, want %d", got, len(turns))
				}
			})
		})
	}
}
