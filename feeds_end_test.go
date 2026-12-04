package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
)

// The end condition: a subscription that stops by itself, when a job it
// watches ends or after it delivered its first input.

// subscribeWithEndCall is a subscribe_feed call that names the end
// condition beside the feed and the scope.
func subscribeWithEndCall(callID, feed string, scope map[string]string, end map[string]any) poo.ToolCall {
	args := map[string]any{"feed": feed}
	if scope != nil {
		args["scope"] = scope
	}
	for name, value := range end {
		args[name] = value
	}
	raw, _ := json.Marshal(args)
	return poo.ToolCall{CallID: callID, Name: poo.SubscribeFeedToolName, Arguments: raw}
}

// gitFeedbackScope is the scope the test's optional feed takes.
func gitFeedbackScope() map[string]string {
	return map[string]string{"url": "https://example.test/repo"}
}

// oneShotFeed emits one input and waits to be stopped.
func oneShotFeed(ctx context.Context, io poo.FeedIO) error {
	if err := io.Emit("alice", "the message", nil, nil); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// gatedOnceFeed is a once feed that waits for the emit gate, emits its
// one input, and then holds on the hold gate before returning: the
// instance has reached its end condition, and its stop is still under
// way.
func gatedOnceFeed(emit, hold <-chan struct{}) poo.FeedRunner {
	return func(ctx context.Context, io poo.FeedIO) error {
		<-emit
		if err := io.Emit("alice", "the message", nil, nil); err != nil {
			return err
		}
		<-hold
		<-ctx.Done()
		return ctx.Err()
	}
}

// twoShotFeed emits two inputs back to back, then waits to be stopped.
func twoShotFeed(ctx context.Context, io poo.FeedIO) error {
	if err := io.Emit("alice", "first", nil, nil); err != nil {
		return err
	}
	if err := io.Emit("alice", "second", nil, nil); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// listedJob reports whether the session's job list carries an id.
func listedJob(s *poo.Session, id string) bool {
	for _, job := range s.Jobs() {
		if job.JobID == id {
			return true
		}
	}
	return false
}

// waitSubscribeResults waits for the subscribe_feed results the calls left
// on the log: the feed starts before the call's own result is recorded.
func waitSubscribeResults(t *testing.T, sink *recordingSink, n int) []*poo.ToolResultRecord {
	t.Helper()
	waitForSink(t, sink, "the subscribe call's result", func() bool {
		return len(toolResults(sink, poo.SubscribeFeedToolName)) >= n
	})
	return toolResults(sink, poo.SubscribeFeedToolName)
}

// endFeedOptions is a session that runs the job tool beside the echo tool,
// so a test can start the job a subscription watches.
func endFeedOptions(t *testing.T, tr poo.ChatTransport, job *pootest.JobTool, sink poo.RecordSink) poo.Options {
	t.Helper()
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["job"] = job
	opts.ToolOrder = append(opts.ToolOrder, "job")
	return opts
}

// TestASubscriptionStopsWhenItsJobEnds covers the end condition a check-in
// timer uses: the instance stops when the job it watches ends, and the stop
// is the cancel's own, so the log says the instance let go.
func TestASubscriptionStopsWhenItsJobEnds(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{calls: []poo.ToolCall{subscribeWithEndCall("c2", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "j1"})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	jobTool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	jobTool.SetResult("the job's output")
	s := newTestSession(t, endFeedOptions(t, tr, jobTool, sink), poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))

	// The first turn starts the job, and the second, in the same run,
	// subscribes the feed to its end while it runs.
	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-jobTool.Started()
	waitRecords(t, sink, "feed.started", 1)
	instance := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;until_job=j1]"
	if !listedJob(s, "feed:"+instance) {
		t.Fatalf("the session does not list %q, want the instance the call started", instance)
	}
	results := waitSubscribeResults(t, sink, 1)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("the call's results are %+v, want the one subscription", results)
	}
	if got := instanceOf(t, results[0].Text); got != instance {
		t.Errorf("the call names the instance %q, want %q", got, instance)
	}
	if !strings.Contains(results[0].Text, "stops when the job j1 ends") {
		t.Errorf("the result is %q, want it to say when the instance stops", results[0].Text)
	}

	// The turn ends while the job runs, so the run waits for its result.
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	// The job ends: the instance stops on its own, and the stop is
	// recorded before it stops.
	jobTool.Release()
	waitRecords(t, sink, "feed.unsubscribed", 1)
	unsubscribed := feedUnsubscribedRecords(sink)
	if len(unsubscribed) != 1 {
		t.Fatalf("the log holds %d unsubscribes, want the one instance's", len(unsubscribed))
	}
	if unsubscribed[0].Instance != instance || unsubscribed[0].Feed != "git-feedback" {
		t.Errorf("the unsubscribe names %q of %q, want %q of git-feedback",
			unsubscribed[0].Instance, unsubscribed[0].Feed, instance)
	}
	waitRecords(t, sink, "feed.ended", 1)
	if ended := feedEnd(sink.allRecords(), 1); ended.Outcome != poo.FeedCancelled {
		t.Errorf("the instance ended %q, want %q", ended.Outcome, poo.FeedCancelled)
	}
	if listedJob(s, "feed:"+instance) {
		t.Errorf("the session still lists %q after its job ended", instance)
	}
}

// TestATimerThatChecksInStopsWhenItsJobEndsFirst covers the pair the
// check-in pattern uses: a timer subscribed with both once and until_job
// stops when the job ends, before its tick, and delivers nothing.
func TestATimerThatChecksInStopsWhenItsJobEndsFirst(t *testing.T) {
	clock := &timerClock{
		now:   time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration, 2),
		ticks: make(chan time.Time, 1),
	}
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{calls: []poo.ToolCall{subscribeWithEndCall("c2", poo.TimerFeedName, map[string]string{"schedule": "10m"}, map[string]any{"once": true, "until_job": "j1"})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	jobTool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	jobTool.SetResult("the job's output")
	s := newTestSession(t, endFeedOptions(t, tr, jobTool, sink),
		poo.WithFeeds(poo.TimerFeedForTest(clock.Now, clock.After)),
		// The job's result is held, so nothing is delivered after the
		// timer stops and the check below reads a quiet session.
		poo.WithJobs(poo.JobOptions{OnIdle: poo.OnIdleHold}))

	// The job starts, and the timer subscribes to check in on it.
	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-jobTool.Started()
	waitRecords(t, sink, "feed.started", 1)
	instance := "timer[schedule=10m;once;until_job=j1]"
	results := waitSubscribeResults(t, sink, 1)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("the call's results are %+v, want the one subscription", results)
	}
	if got := instanceOf(t, results[0].Text); got != instance {
		t.Errorf("the call names the instance %q, want %q", got, instance)
	}
	select {
	case wait := <-clock.waits:
		if wait != 10*time.Minute {
			t.Errorf("the timer waits %s, want 10m", wait)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the timer did not wait for its interval")
	}

	// The run ends its turn while the job runs, and is cancelled so the
	// job's end arrives while the session is idle.
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	// The job ends before the tick, and the timer stops by itself.
	jobTool.Release()
	waitRecords(t, sink, "feed.unsubscribed", 1)
	waitRecords(t, sink, "feed.ended", 1)
	if unsubscribed := feedUnsubscribedRecords(sink); len(unsubscribed) != 1 || unsubscribed[0].Instance != instance {
		t.Fatalf("the log holds the unsubscribes %+v, want the stopped timer's", unsubscribed)
	}
	if text, origin, ok := deliveredMessage(sink); ok {
		t.Errorf("a tick reached the model: %q from %q", text, origin)
	}
	if n := sink.count("input.delivered"); n != 0 {
		t.Errorf("the log holds %d deliveries, want none after the job ended first", n)
	}
	if listedJob(s, "feed:"+instance) {
		t.Errorf("the session still lists %q after its job ended", instance)
	}
}

// TestSubscribeFeedRefusesAnEndJobItCannotWatch covers the refusals: a
// subscription ends with a job that is running, so an id that names no
// running job is the model's to correct.
func TestSubscribeFeedRefusesAnEndJobItCannotWatch(t *testing.T) {
	t.Run("unknown job", func(t *testing.T) {
		tr := scripted([]fakeResponse{
			{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "j9"})}},
			{text: "the answer"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
		runSession(t, s, "watch the job")

		assertRefusedSubscribe(t, sink, "names no job")
	})

	t.Run("feed origin", func(t *testing.T) {
		tr := scripted([]fakeResponse{
			{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "feed:inbox"})}},
			{text: "the answer"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
		runSession(t, s, "watch the feed")

		assertRefusedSubscribe(t, sink, "names a feed")
	})

	t.Run("ended job", func(t *testing.T) {
		tr := scripted([]fakeResponse{
			{calls: []poo.ToolCall{jobCall("one", true)}},
			{text: "the answer"},
			{calls: []poo.ToolCall{subscribeWithEndCall("c3", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "j1"})}},
			{text: "the answer"},
		})
		sink := &recordingSink{}
		jobTool := pootest.NewJobTool("job", poo.BackgroundAllowed)
		jobTool.SetResult("the job's output")
		s := newTestSession(t, endFeedOptions(t, tr, jobTool, sink),
			poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")),
			// The job's result is held, so the run that subscribes below
			// is the test's own and not a woken run's.
			poo.WithJobs(poo.JobOptions{OnIdle: poo.OnIdleHold}))

		// The first run starts the job and ends its turn, and the run is
		// cancelled while the job runs.
		if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
			t.Fatalf("starting the run: %v", err)
		}
		<-jobTool.Started()
		waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
		s.Cancel("cancel:test")
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("waiting for the run: %v", err)
		}

		// The job ends while the session is idle, and a subscription to
		// its end is refused.
		jobTool.Release()
		waitRecords(t, sink, "job.ended", 1)
		runSession(t, s, "watch the job")
		assertRefusedSubscribe(t, sink, "has ended")
	})
}

// assertRefusedSubscribe fails unless the session refused the one
// subscription and started no instance.
func assertRefusedSubscribe(t *testing.T, sink *recordingSink, want string) {
	t.Helper()
	results := waitSubscribeResults(t, sink, 1)
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("the call's results are %+v, want one refusal", results)
	}
	if !strings.Contains(results[0].Text, want) {
		t.Errorf("the refusal is %q, want it to say %q", results[0].Text, want)
	}
	if starts := feedStarts(sink); len(starts) != 0 {
		t.Fatalf("the refused call started %d feeds, want none", len(starts))
	}
}

// TestAOnceSubscriptionStopsAfterItsFirstInput covers the other end
// condition: the instance stops once its first input is queued, and that
// input is still delivered.
func TestAOnceSubscriptionStopsAfterItsFirstInput(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", gitFeedbackScope(), map[string]any{"once": true})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		poo.WithFeeds(theOptionalFeedSpec(oneShotFeed, poo.OnIdleWake)))
	runSession(t, s, "tell me once")

	instance := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;once]"
	results := waitSubscribeResults(t, sink, 1)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("the call's results are %+v, want the one subscription", results)
	}
	if got := instanceOf(t, results[0].Text); got != instance {
		t.Errorf("the call names the instance %q, want %q", got, instance)
	}

	// The one input reached the model, and the instance stopped after it.
	waitRecords(t, sink, "input.delivered", 1)
	text, origin, ok := deliveredMessage(sink)
	if !ok {
		t.Fatal("the once instance's input did not reach the model")
	}
	if !strings.Contains(text, "the message") || origin != poo.FeedOrigin(instance) {
		t.Errorf("the delivered input is %q from %q, want the once instance's", text, origin)
	}
	waitRecords(t, sink, "feed.unsubscribed", 1)
	if unsubscribed := feedUnsubscribedRecords(sink); len(unsubscribed) != 1 || unsubscribed[0].Instance != instance {
		t.Fatalf("the log holds the unsubscribes %+v, want the once instance's", unsubscribed)
	}
	waitRecords(t, sink, "feed.ended", 1)
	if listedJob(s, "feed:"+instance) {
		t.Errorf("the session still lists %q after its first input", instance)
	}
}

// TestAOnceSubscriptionCanBeArmedAgain covers the check-in the prompt
// teaches: a once instance that delivered its input is subscribed again with
// the same arguments, and the second instance stops on its own input too.
func TestAOnceSubscriptionCanBeArmedAgain(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", gitFeedbackScope(), map[string]any{"once": true})}},
		{text: "the answer"},
		{calls: []poo.ToolCall{subscribeWithEndCall("c2", "git-feedback", gitFeedbackScope(), map[string]any{"once": true})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		poo.WithFeeds(theOptionalFeedSpec(oneShotFeed, poo.OnIdleWake)))

	// The first subscription delivers its one input and stops for good.
	runSession(t, s, "tell me once")
	waitRecords(t, sink, "input.delivered", 1)
	waitRecords(t, sink, "feed.ended", 1)
	// The input may have woken a run of its own, so the session settles
	// again before the second call.
	waitFor(t, "the session to settle", func() bool { return s.State() == poo.StateSettled })

	// The second call repeats the subscription, and reaches a stopped
	// instance rather than one that is still stopping.
	runSession(t, s, "check in again")
	waitRecords(t, sink, "feed.started", 2)
	results := waitSubscribeResults(t, sink, 2)
	if len(results) != 2 || results[1].IsError {
		t.Fatalf("the calls' results are %+v, want the two subscriptions", results)
	}
	if strings.Contains(results[1].Text, "already running") || !strings.Contains(results[1].Text, "is running") {
		t.Errorf("the repeated call says %q, want it to report that it started the instance", results[1].Text)
	}

	// The second instance stops after its own first input, so the input
	// arrives and the stop is recorded again.
	waitRecords(t, sink, "input.delivered", 2)
	waitRecords(t, sink, "feed.ended", 2)
	instance := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;once]"
	unsubscribed := feedUnsubscribedRecords(sink)
	if len(unsubscribed) != 2 {
		t.Fatalf("the log holds %d unsubscribes, want one per instance's first input", len(unsubscribed))
	}
	for _, record := range unsubscribed {
		if record.Instance != instance {
			t.Errorf("the unsubscribe names %q, want %q", record.Instance, instance)
		}
	}
	if listedJob(s, "feed:"+instance) {
		t.Errorf("the session still lists %q after its second instance stopped", instance)
	}
}

// TestAReSubscriptionWaitsWhileAnInstanceIsStillStopping covers the window
// the re-arm waits through: a once instance whose stop is under way is not
// a running instance to reach, and not a stopped one to replace, so the
// second call waits for the stop to land before it starts the replacement.
func TestAReSubscriptionWaitsWhileAnInstanceIsStillStopping(t *testing.T) {
	emit, hold := make(chan struct{}), make(chan struct{})
	// The third request is the woken run's re-subscribe. The transport
	// holds it until the stop has landed, so the call always decides
	// against an instance that is still stopping: without the hold the
	// call can arrive before the end condition was decided, find the
	// instance merely running, and return without waiting.
	tr := &gateAtTransport{
		Transport: scripted([]fakeResponse{
			{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", gitFeedbackScope(), map[string]any{"once": true})}},
			{text: "the answer"},
			{calls: []poo.ToolCall{subscribeWithEndCall("c2", "git-feedback", gitFeedbackScope(), map[string]any{"once": true})}},
			{text: "the answer"},
			{text: "the answer"},
			{text: "the answer"},
		}),
		at:      3,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		poo.WithFeeds(theOptionalFeedSpec(gatedOnceFeed(emit, hold), poo.OnIdleWake)))

	// The subscription starts an instance whose runner waits on the emit
	// gate, so the run's turns carry no input and it settles.
	runSession(t, s, "tell me once")
	waitRecords(t, sink, "feed.started", 1)

	// The runner emits its one input: the end condition fires, the stop
	// is decided, and the input wakes the run that re-subscribes while
	// the stop is still under way.
	close(emit)
	waitRecords(t, sink, "feed.unsubscribed", 1)
	// The woken run's re-subscribe is at the transport, held there: the
	// wait is for the request, not for the run's state, which passes
	// through executing in microseconds.
	awaitSignal(t, tr.entered, "the woken run's re-subscribe")
	if n := sink.count("feed.started"); n != 1 {
		t.Fatalf("the session started %d instances while the first was still stopping, want 1", n)
	}

	// The stop lands once the runner returns, the waiting call starts
	// the replacement, and the run it belongs to settles.
	close(hold)
	close(tr.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the session: %v", err)
	}

	// The replacement stops on its own input too.
	waitRecords(t, sink, "feed.started", 2)
	waitRecords(t, sink, "input.delivered", 2)
	waitRecords(t, sink, "feed.ended", 2)
	results := waitSubscribeResults(t, sink, 2)
	if len(results) != 2 || results[1].IsError {
		t.Fatalf("the calls' results are %+v, want the two subscriptions", results)
	}
	if unsubscribed := feedUnsubscribedRecords(sink); len(unsubscribed) != 2 {
		t.Errorf("the log holds %d unsubscribes, want one per instance", len(unsubscribed))
	}
	// The replacement started only after the first instance ended: a
	// call that did not wait would start the second supervisor while
	// the first was still ending, and its start could land first.
	firstEnd, secondStart, started := -1, -1, 0
	for i, rec := range sink.allRecords() {
		switch r := rec.(type) {
		case *poo.FeedEndedRecord:
			if firstEnd < 0 && r.Attempt == 1 {
				firstEnd = i
			}
		case *poo.FeedStartedRecord:
			started++
			if started == 2 {
				secondStart = i
			}
		}
	}
	if firstEnd < 0 || secondStart < 0 || secondStart < firstEnd {
		t.Errorf("the second start is at %d and the first end at %d, want the stop recorded first", secondStart, firstEnd)
	}
}

// TestAOnceInstanceDecidesItsStopOnceForRacingInputs covers the once-only
// guard: inputs the runner emits back to back each reach the end condition,
// and the one stop is decided once, so the log holds one unsubscribe.
func TestAOnceInstanceDecidesItsStopOnceForRacingInputs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", gitFeedbackScope(), map[string]any{"once": true})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
		poo.WithFeeds(theOptionalFeedSpec(twoShotFeed, poo.OnIdleWake)))
	runSession(t, s, "tell me twice")

	waitRecords(t, sink, "input.delivered", 1)
	waitRecords(t, sink, "feed.unsubscribed", 1)
	waitRecords(t, sink, "feed.ended", 1)
	instance := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;once]"
	if unsubscribed := feedUnsubscribedRecords(sink); len(unsubscribed) != 1 || unsubscribed[0].Instance != instance {
		t.Fatalf("the log holds the unsubscribes %+v, want the one once instance's", unsubscribed)
	}
	if n := sink.count("feed.started"); n != 1 {
		t.Errorf("the session started %d instances, want the one", n)
	}
}

// TestAScopeValueCannotForgeAnEndConditionInTheLabel covers the label's
// injectivity: a scope value that names an end condition is escaped, so it
// cannot collapse into, or read as, an instance whose condition is real.
func TestAScopeValueCannotForgeAnEndConditionInTheLabel(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{calls: []poo.ToolCall{
			// The scope value claims the subscription ends with the job.
			subscribeWithEndCall("c2", "git-feedback", map[string]string{"url": "https://example.test/repo;until_job=j1"}, map[string]any{"once": true}),
			subscribeWithEndCall("c3", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "j1"}),
		}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	jobTool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	jobTool.SetResult("the job's output")
	s := newTestSession(t, endFeedOptions(t, tr, jobTool, sink), poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
	if _, err := s.Prompt(context.Background(), "watch the job twice"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-jobTool.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })

	results := waitSubscribeResults(t, sink, 2)
	if len(results) != 2 || results[0].IsError || results[1].IsError {
		t.Fatalf("the calls' results are %+v, want the two subscriptions", results)
	}
	forged, real := "", ""
	for _, result := range results {
		instance := instanceOf(t, result.Text)
		// The forged value's separators are escaped, so only the real
		// condition's label carries the raw suffix.
		if strings.Contains(instance, ";until_job=j1]") {
			real = instance
		} else {
			forged = instance
		}
	}
	if forged == "" || real == "" {
		t.Fatalf("the calls name the instances %q and %q, want one of each condition", forged, real)
	}
	if want := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo%3Buntil_job%3Dj1;once]"; forged != want {
		t.Errorf("the forged scope names the instance %q, want %q", forged, want)
	}
	if want := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;until_job=j1]"; real != want {
		t.Errorf("the real condition names the instance %q, want %q", real, want)
	}
	// Each supervisor writes its feed.started after the call returns, so
	// the wait is for the records, not for the count.
	waitRecords(t, sink, "feed.started", 2)
	if starts := feedStarts(sink); len(starts) != 2 {
		t.Errorf("the session started %d attempts, want both instances", len(starts))
	}

	// The job ends, the instance that watches it stops by itself, and
	// the run that started everything settles.
	jobTool.Release()
	waitRecords(t, sink, "feed.unsubscribed", 1)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
}

// gatedSubscribedSink holds one feed.subscribed write on its gate: the
// instance is registered, and the record that makes it active is still
// in flight. The after count is the number of subscription writes that
// pass through before the gated one.
//
// The entered channel closes when the gated write begins, so the test
// knows the registration is in place before it lets the job end. The
// release channel lets the write land.
type gatedSubscribedSink struct {
	recordingSink
	after   int
	mu      sync.Mutex
	writes  int
	gated   bool
	entered chan struct{}
	release chan struct{}
}

// Append gates the after-th feed.subscribed write; every other record
// passes through.
func (s *gatedSubscribedSink) Append(ctx context.Context, rec poo.Record) error {
	s.mu.Lock()
	if rec.Meta().Record == "feed.subscribed" {
		s.writes++
		if s.writes > s.after && !s.gated {
			s.gated = true
			close(s.entered)
			release := s.release
			s.mu.Unlock()
			<-release
			return s.recordingSink.Append(ctx, rec)
		}
	}
	s.mu.Unlock()
	return s.recordingSink.Append(ctx, rec)
}

// TestAJobEndingWhileARecordIsInFlightStillStopsItsWatcher covers the
// registration the job's end scans: an instance whose subscription record
// is still in flight counts, so a job that ends in that window stops the
// instance instead of leaving it waiting for an end that already came.
func TestAJobEndingWhileARecordIsInFlightStillStopsItsWatcher(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{calls: []poo.ToolCall{subscribeWithEndCall("c2", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "j1"})}},
		{text: "the answer"},
	})
	sink := &gatedSubscribedSink{
		recordingSink: recordingSink{},
		after:         0,
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	jobTool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	jobTool.SetResult("the job's output")
	s := newTestSession(t, endFeedOptions(t, tr, jobTool, sink), poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))

	// The turn starts the job, and the next one subscribes to its end.
	// The subscription's record blocks on the sink's gate, so the
	// instance is registered but not yet active.
	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-jobTool.Started()
	<-sink.entered

	// The job ends while the record is in flight, and its end is on the
	// log before the write lands.
	jobTool.Release()
	waitRecords(t, &sink.recordingSink, "job.ended", 1)
	close(sink.release)

	// The stop lands before the supervisor starts, so no attempt runs:
	// the log holds the unsubscribe, and the job list drops the
	// instance.
	waitRecords(t, &sink.recordingSink, "feed.unsubscribed", 1)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	instance := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;until_job=j1]"
	unsubscribed := feedUnsubscribedRecords(&sink.recordingSink)
	if len(unsubscribed) != 1 || unsubscribed[0].Instance != instance {
		t.Fatalf("the log holds the unsubscribes %+v, want the in-flight instance's one", unsubscribed)
	}
	waitFor(t, "the job list to drop the instance", func() bool {
		return !listedJob(s, "feed:"+instance)
	})
}

// TestAReArmStopsWhenItsJobEndsMidRecord covers the re-arm's window: an
// instance was cancelled, and the job it watches ends while the re-arm's
// subscription record is in flight. The re-armed instance must not run on
// past an end that already came, and the call that re-armed it must not
// report a running instance.
func TestAReArmStopsWhenItsJobEndsMidRecord(t *testing.T) {
	instance := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;until_job=j1]"
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
		{calls: []poo.ToolCall{subscribeWithEndCall("c3", "git-feedback", gitFeedbackScope(), map[string]any{"until_job": "j1"})}},
		{text: "the answer"},
		{text: "the answer"},
	})
	sink := &gatedSubscribedSink{
		recordingSink: recordingSink{},
		after:         1,
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	jobTool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	jobTool.SetResult("the job's output")
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["job"] = jobTool
	opts.ToolOrder = append(opts.ToolOrder, "job")
	s := newTestSession(t, opts, poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))

	// The run starts the job and ends its turn, and the test cancels the
	// run: the job outlives it, the way a background job does.
	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-jobTool.Started()
	waitRecords(t, &sink.recordingSink, "job.started", 1)
	if _, _, err := poo.SubscribeFeedWithEnd(s, "git-feedback", gitFeedbackScope(), false, "j1"); err != nil {
		t.Fatalf("subscribing to the job: %v", err)
	}
	waitRecords(t, &sink.recordingSink, "feed.started", 1)
	// The run's second turn is served before the cancel: every run reads
	// the one scripted list, and a cancel that lands before the turn
	// leaves it to the re-arm's run, which then reads the answer
	// instead of the subscribe call and never reaches the gate.
	ctx, cancel := context.WithTimeout(context.Background(), sinkWaitCap)
	defer cancel()
	if err := tr.WaitRequests(ctx, 2); err != nil {
		t.Fatalf("waiting for the run's second request: %v", err)
	}
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	// The instance is cancelled while the job still runs, and the next
	// call re-arms it.
	if err := s.CancelJob("feed:" + instance); err != nil {
		t.Fatalf("cancelling the instance: %v", err)
	}
	waitRecords(t, &sink.recordingSink, "feed.ended", 1)
	if _, err := s.Prompt(context.Background(), "watch the job again"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	// The re-arm's record holds on the gate: the instance is registered,
	// and the record that makes it active is still in flight. The job
	// ends in that window, and its end is on the log before the write
	// lands.
	<-sink.entered
	jobTool.Release()
	waitRecords(t, &sink.recordingSink, "job.ended", 1)
	close(sink.release)

	// The stop reaches the re-armed instance before its attempt begins,
	// and the call that re-armed it says so instead of claiming it
	// started.
	waitRecords(t, &sink.recordingSink, "feed.unsubscribed", 2)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	results := waitSubscribeResults(t, &sink.recordingSink, 1)
	if len(results) != 1 || !results[0].IsError {
		t.Fatalf("the calls' results are %+v, want the re-arm refused", results)
	}
	if !strings.Contains(results[0].Text, "ended while the subscription was being recorded") {
		t.Errorf("the re-arm's result is %q, want it to say the job ended mid-record", results[0].Text)
	}
	waitFor(t, "the job list to drop the instance", func() bool {
		return !listedJob(s, "feed:"+instance)
	})
}

// TestEndConditionsArePartOfTheInstanceState covers the identity: the same
// feed and scope under a different end condition is another instance, and a
// repeated call with the same condition reaches the instance already there.
func TestEndConditionsArePartOfTheInstanceState(t *testing.T) {
	scope := gitFeedbackScope()
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{subscribeWithEndCall("c1", "git-feedback", scope, nil)}},
		{calls: []poo.ToolCall{subscribeWithEndCall("c2", "git-feedback", scope, map[string]any{"once": true})}},
		{calls: []poo.ToolCall{subscribeWithEndCall("c3", "git-feedback", scope, map[string]any{"once": true})}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), poo.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
	runSession(t, s, "subscribe it twice")

	results := waitSubscribeResults(t, sink, 3)
	if len(results) != 3 {
		t.Fatalf("the calls' results are %d, want 3", len(results))
	}
	for _, result := range results {
		if result.IsError {
			t.Fatalf("a subscription failed: %s", result.Text)
		}
	}
	plain, onceOne, onceTwo := instanceOf(t, results[0].Text), instanceOf(t, results[1].Text), instanceOf(t, results[2].Text)
	if want := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo]"; plain != want {
		t.Errorf("the plain subscription names %q, want %q", plain, want)
	}
	if want := "git-feedback[url=https%3A%2F%2Fexample.test%2Frepo;once]"; onceOne != want {
		t.Errorf("the once subscription names %q, want %q", onceOne, want)
	}
	if onceOne != onceTwo {
		t.Errorf("the repeated once subscription names %q and %q, want one instance", onceOne, onceTwo)
	}
	if !strings.Contains(results[2].Text, "already running") {
		t.Errorf("the repeated call says %q, want it to report the running instance", results[2].Text)
	}
	waitRecords(t, sink, "feed.started", 2)
	if starts := feedStarts(sink); len(starts) != 2 {
		t.Errorf("the session started %d attempts, want one per end condition", len(starts))
	}
}

// TestTheRestoreTakesOnAOnceSubscriptionOnly covers durability: a once
// instance starts over with its first input still to come, and an instance
// that waits for a job is left out, because the job did not survive the
// reload.
func TestTheRestoreTakesOnAOnceSubscriptionOnly(t *testing.T) {
	tool := &resumeTool{name: "echo"}
	dir := writeResumeLog(t,
		resumeHeader(t, tool),
		startedRun("r1"),
		userMessage("r1", 0, "watch them"),
		assistantCall("r1", 1, poo.ContentBlock{Kind: poo.ContentText, Text: "here"}),
		&poo.FeedSubscribedRecord{
			RecordMeta: poo.NewRecordMetaFrom("feed.subscribed", poo.FeedOrigin("inbox[once]")),
			Feed:       "inbox",
			Instance:   "inbox[once]",
			Once:       true,
		},
		&poo.FeedSubscribedRecord{
			RecordMeta: poo.NewRecordMetaFrom("feed.subscribed", poo.FeedOrigin("watch[until_job=j1]")),
			Feed:       "watch",
			Instance:   "watch[until_job=j1]",
			UntilJob:   "j1",
		},
	)
	store := resumeStore(t, dir)
	once, watch, emit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var onceRan, watchRan sync.Once
	fixed := poo.FeedSpec{Name: "inbox", Optional: true, OnIdle: poo.OnIdleWake, Run: func(ctx context.Context, io poo.FeedIO) error {
		onceRan.Do(func() { close(once) })
		<-emit
		if err := io.Emit("alice", "the message", nil, nil); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}}
	waiting := poo.FeedSpec{Name: "watch", Optional: true, Run: func(ctx context.Context, io poo.FeedIO) error {
		watchRan.Do(func() { close(watch) })
		return nil
	}}
	tr := scripted([]fakeResponse{{text: "done"}, {text: "done"}})
	resumed := resumeDurable(t, store, resumeOptions(t, tr, tool), poo.WithFeeds(fixed, waiting))
	if _, err := resumed.Session.ResumeRun(context.Background()); err != nil {
		t.Fatalf("resuming the run: %v", err)
	}
	<-once
	// The resumed run settles with the instance still to fire; the emit
	// gate keeps the input out of the run's turns.
	waitResumed(t, resumed.Session)

	// The restored instance stops on its own first input: the round-trip
	// kept the end condition, not just the subscription. A resumed
	// session's records go to its store, so the wait reads the log.
	close(emit)
	var unsubscribed []poo.Record
	waitFor(t, "the restored instance to stop on its input", func() bool {
		recs := readResumeLog(t, dir, "s1")
		unsubscribed = namedRecords(recs, "feed.unsubscribed")
		return len(namedRecords(recs, "input.delivered")) >= 1 &&
			len(unsubscribed) >= 1 &&
			len(namedRecords(recs, "feed.ended")) >= 1
	})
	if len(unsubscribed) != 1 {
		t.Fatalf("the log holds %d unsubscribes, want the restored once instance's one", len(unsubscribed))
	}
	if got := unsubscribed[0].(*poo.FeedUnsubscribedRecord).Instance; got != "inbox[once]" {
		t.Errorf("the unsubscribe names %q, want the restored once instance", got)
	}
	select {
	case <-watch:
		t.Error("the restored session started an instance that waits for a job")
	default:
	}

	recs := readResumeLog(t, dir, "s1")
	starts := namedRecords(recs, "feed.started")
	if len(starts) != 1 {
		t.Fatalf("the log holds %d feed attempts, want the once instance's", len(starts))
	}
	if got := starts[0].(*poo.FeedStartedRecord).Feed; got != "inbox" {
		t.Errorf("the restored attempt belongs to %q, want the once instance", got)
	}
}
