package core_test

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/yield"
)

type yieldDeliverySink struct {
	recordingSink
	release chan struct{}
}

func (s *yieldDeliverySink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == "input.delivered" {
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.recordingSink.Append(ctx, rec)
}

func TestYieldWaitsForDeliveryAcrossDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{Name: "yield", CallID: "pause", Arguments: []byte(`{"timeout":"1s"}`)}}},
			{text: "awake"},
		})
		sink := &yieldDeliverySink{release: make(chan struct{})}
		s := newTestSession(t, withYield(testOptions(t, tr, &echoTool{}, sink), yield.WithTimeout()), core.WithFeeds(core.TimerFeed()))
		if _, err := s.Prompt(context.Background(), "wait"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		go func() {
			if _, err := s.Send("continue", core.Steer); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if s.State() != core.StateWaiting || len(tr.Requests()) != 1 {
			t.Error("timeout bypassed the input still being delivered")
		}
		close(sink.release)
		synctest.Wait()
		if len(tr.Requests()) != 2 || sink.count("input.delivered") != 1 {
			t.Error("expected one delivery and one new request")
		}
	})
}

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
				s := newTestSession(t, withYield(testOptions(t, tr, &echoTool{}, sink), yield.WithTimeout()), core.WithFeeds(core.TimerFeed()))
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
