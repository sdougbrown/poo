package core_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// timerClock is the fake clock the timer feed reads and the wait it
// blocks on. The test advances the clock and fires the tick, so no test
// sleeps.
type timerClock struct {
	mu    sync.Mutex
	now   time.Time
	waits chan time.Duration
	ticks chan time.Time
}

func (c *timerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *timerClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *timerClock) After(d time.Duration) (<-chan time.Time, func()) {
	c.waits <- d
	return c.ticks, func() {}
}

func (c *timerClock) Fire() {
	c.ticks <- c.Now()
}

func TestTheTimerFeedWakesOnItsSchedule(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{subscribeCall("c1", core.TimerFeedName, map[string]string{"schedule": "5m"})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	clock := &timerClock{
		now:   time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration, 2),
		ticks: make(chan time.Time, 1),
	}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))

	// The subscribe turn settles, and the timer is left waiting for its
	// first interval.
	runSession(t, s, "start the timer")
	waitRecords(t, sink, "feed.started", 1)
	select {
	case wait := <-clock.waits:
		if wait != 5*time.Minute {
			t.Fatalf("the timer waits %s, want 5m", wait)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the timer did not wait for its first interval")
	}

	// Fire the first tick while the session is idle: the input wakes a
	// run of its own, and the model reads it.
	clock.Advance(5 * time.Minute)
	clock.Fire()
	waitRecords(t, sink, "input.delivered", 1)

	text, origin, ok := deliveredMessage(sink)
	if !ok {
		t.Fatal("the timer's input did not reach the model")
	}
	if origin != core.FeedOrigin(core.TimerFeedName+"[schedule=5m]") {
		t.Errorf("the input came from %q, want the timer's scoped instance", origin)
	}
	if !strings.Contains(text, "timer fired at 2026-12-01T12:05:00Z") {
		t.Errorf("the timer's input is %q, want the fired time", text)
	}
	if !strings.Contains(text, "(schedule: 5m)") {
		t.Errorf("the timer's input is %q, want the schedule it fired on", text)
	}

	// The next wait is the same interval, so the feed kept running.
	select {
	case wait := <-clock.waits:
		if wait != 5*time.Minute {
			t.Errorf("the timer waits %s after its first tick, want 5m", wait)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the timer did not wait for its next interval")
	}
}

func TestTheTimerFeedRefusesAnUnreadableSchedule(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{subscribeCall("c1", core.TimerFeedName, map[string]string{"schedule": "0 0 30 2 *"})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	clock := &timerClock{
		now:   time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration, 1),
		ticks: make(chan time.Time, 1),
	}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
	runSession(t, s, "start the timer")

	if got := feedStarts(sink); len(got) != 0 {
		t.Fatalf("the session started %d feeds, want the refused call to start none", len(got))
	}
	results := toolResults(sink, core.SubscribeFeedToolName)
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("the call's results are %+v, want one refusal", results)
	}
	if !strings.Contains(results[0].Text, "does not fire within five years") {
		t.Errorf("the refusal is %q, want it to name the schedule that never arrives", results[0].Text)
	}
}

func TestTheTimerFeedStopsWhenCancelled(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{subscribeCall("c1", core.TimerFeedName, map[string]string{"schedule": "5m"})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	clock := &timerClock{
		now:   time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration, 2),
		ticks: make(chan time.Time, 1),
	}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
	runSession(t, s, "start the timer")
	waitRecords(t, sink, "feed.started", 1)

	// The timer is waiting for its first interval. Cancel it without
	// firing a tick: the Run path must take ctx.Done and return.
	select {
	case <-clock.waits:
	case <-time.After(2 * time.Second):
		t.Fatal("the timer did not wait for its interval")
	}
	if err := s.CancelJob(string(core.FeedOrigin(core.TimerFeedName + "[schedule=5m]"))); err != nil {
		t.Fatalf("cancelling the timer: %v", err)
	}
	waitRecords(t, sink, "feed.ended", 1)
	unsubscribed := feedUnsubscribedRecords(sink)
	if len(unsubscribed) != 1 || unsubscribed[0].Instance != core.TimerFeedName+"[schedule=5m]" {
		t.Fatalf("the cancel wrote %+v, want the timer's unsubscribe", unsubscribed)
	}

	ended := feedEnd(sink.allRecords(), 1)
	if ended.Outcome != core.FeedCancelled {
		t.Errorf("the timer ended %q, want %q", ended.Outcome, core.FeedCancelled)
	}
	if ended.RestartInMS != 0 {
		t.Errorf("the cancelled timer schedules a restart in %dms, want none", ended.RestartInMS)
	}
	select {
	case <-clock.ticks:
		t.Fatal("the timer fired after it was cancelled")
	default:
	}
	if jobs := s.Jobs(); len(jobs) != 0 {
		t.Errorf("the session still lists the cancelled timer: %v", jobs)
	}
}
