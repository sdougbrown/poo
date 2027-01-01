package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
)

// lifecycleSink is a recording sink that implements the session's lifecycle
// persistence capability, with injectable faults and a record barrier.
type lifecycleSink struct {
	*recordingSink
	mu         sync.Mutex
	before     func(core.Record) error
	afterWrite func(core.Record) error
	flushFault error
	flushPanic string
	lifecycle  []core.Record
	flushes    int
}

func newLifecycleSink() *lifecycleSink {
	return &lifecycleSink{recordingSink: &recordingSink{}}
}

func (s *lifecycleSink) setBefore(fn func(core.Record) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before = fn
}

func (s *lifecycleSink) setAfterWrite(fn func(core.Record) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterWrite = fn
}

func (s *lifecycleSink) check(rec core.Record) error {
	s.mu.Lock()
	fn := s.before
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(rec)
}

func (s *lifecycleSink) checkAfterWrite(rec core.Record) error {
	s.mu.Lock()
	fn := s.afterWrite
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(rec)
}

func (s *lifecycleSink) Append(ctx context.Context, rec core.Record) error {
	if err := s.check(rec); err != nil {
		return err
	}
	return s.recordingSink.Append(ctx, rec)
}

func (s *lifecycleSink) AppendLifecycle(ctx context.Context, rec core.Record) error {
	if err := s.check(rec); err != nil {
		return err
	}
	if err := s.recordingSink.Append(ctx, rec); err != nil {
		return err
	}
	s.mu.Lock()
	s.lifecycle = append(s.lifecycle, rec)
	s.mu.Unlock()
	return s.checkAfterWrite(rec)
}

func (s *lifecycleSink) Flush(ctx context.Context) error {
	s.mu.Lock()
	fault := s.flushFault
	panicMsg := s.flushPanic
	s.flushes++
	s.mu.Unlock()
	if panicMsg != "" {
		panic(panicMsg)
	}
	if fault != nil {
		return fault
	}
	return s.recordingSink.Flush(ctx)
}

func (s *lifecycleSink) setFlushFault(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushFault = err
}

func (s *lifecycleSink) setFlushPanic(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushPanic = msg
}

func (s *lifecycleSink) flushCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushes
}

func (s *lifecycleSink) lifecycleRecords() []core.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]core.Record(nil), s.lifecycle...)
}

// hibernateTimerClock drives the timer feed's armed next-fire and waits
// without sleeping. Every After call gets its own tick channel.
type hibernateTimerClock struct {
	mu    sync.Mutex
	now   time.Time
	waits chan time.Duration
	ticks []chan time.Time
}

func newHibernateTimerClock(now time.Time) *hibernateTimerClock {
	return &hibernateTimerClock{now: now, waits: make(chan time.Duration, 8)}
}

func (c *hibernateTimerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *hibernateTimerClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *hibernateTimerClock) After(d time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.ticks = append(c.ticks, ch)
	c.waits <- d
	return ch, func() {}
}

func (c *hibernateTimerClock) awaitWait(t *testing.T) time.Duration {
	t.Helper()
	return awaitSignal(t, c.waits, "the timer to arm")
}

// waitingOptions builds a session whose model calls a timed yield tool, so
// the run enters StateWaiting with an exact wall-clock deadline.
func waitingOptions(t *testing.T, tr core.ChatTransport, sink core.RecordSink, timeout time.Duration) core.Options {
	t.Helper()
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["pause"] = renamedYieldTool{timeout: timeout}
	opts.ToolOrder = append(opts.ToolOrder, "pause")
	return opts
}

func pauseCall() core.ToolCall {
	return core.ToolCall{CallID: "pause", Name: "pause", Arguments: []byte(`{}`)}
}

// startWaitingRun prompts a session whose first turn pauses, and waits for
// the run to enter the waiting state.
func startWaitingRun(t *testing.T, s *core.Session) string {
	t.Helper()
	runID, err := s.Prompt(context.Background(), "wait")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	synctest.Wait()
	if s.State() != core.StateWaiting {
		t.Fatalf("state = %s, want waiting", s.State())
	}
	return runID
}

func hasBlocker(state core.HibernationState, blocker string) bool {
	return slices.Contains(state.Blockers, blocker)
}

// awaitEligible waits on the session's blocker notification until the
// session becomes eligible.
func awaitEligible(t *testing.T, s *core.Session) core.HibernationState {
	t.Helper()
	changed := s.HibernateStateChanged()
	for {
		state := s.HibernateState()
		if state.Eligible {
			return state
		}
		awaitSignal(t, changed, "the session to become eligible")
	}
}

func hasBlockerPrefix(state core.HibernationState, prefix string) bool {
	for _, b := range state.Blockers {
		if b == prefix || strings.HasPrefix(b, prefix+":") {
			return true
		}
	}
	return false
}

func TestHibernateEligibilityAllowsIdleAndPersistedDeadlines(t *testing.T) {
	t.Run("idle logged session", func(t *testing.T) {
		for _, mode := range []string{"logged", "durable"} {
			sink := newLifecycleSink()
			s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening(mode))
			state := s.HibernateState()
			if !state.Eligible || len(state.Blockers) != 0 || len(state.Wakes) != 0 {
				t.Fatalf("%s idle session state = %+v, want eligible with no blockers or wakes", mode, state)
			}
		}
	})

	t.Run("waiting deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			core.SetNowForTest(s, func() time.Time { return now })
			startWaitingRun(t, s)
			state := s.HibernateState()
			wantAt := now.Add(10 * time.Minute).Format(time.RFC3339Nano)
			if !state.Eligible {
				t.Fatalf("waiting session blockers = %v, want eligible", state.Blockers)
			}
			if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindWait || state.Wakes[0].At != wantAt {
				t.Fatalf("wakes = %+v, want one wait at %s", state.Wakes, wantAt)
			}
		})
	})

	t.Run("timer wake", func(t *testing.T) {
		clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
		if _, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"}); err != nil || !started {
			t.Fatalf("SubscribeFeed = %v, %v", started, err)
		}
		if wait := clock.awaitWait(t); wait != 5*time.Minute {
			t.Fatalf("timer waits %s, want 5m", wait)
		}
		wantAt := clock.Now().Add(5 * time.Minute).Format(time.RFC3339Nano)
		state := awaitEligible(t, s)
		if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindTimer ||
			state.Wakes[0].Instance != "timer[schedule=5m]" || state.Wakes[0].At != wantAt || state.Wakes[0].Schedule != "5m" {
			t.Fatalf("wakes = %+v, want one timer at %s", state.Wakes, wantAt)
		}
	})

	t.Run("clean waiting continuation", func(t *testing.T) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sink := newLifecycleSink()
		opts := restoreOptions(t, scripted(nil), sink)
		opts.SessionID = "s1"
		plan := &core.ContinuationPlan{
			SessionID:    "s1",
			RunID:        "r1",
			Turn:         1,
			Phase:        core.StateWaiting,
			WaitDeadline: now.Add(10 * time.Minute),
			WaitDuration: "10m0s",
		}
		s, _, err := core.Restore(opts, []core.Record{header("s1")}, core.WithContinuation(plan))
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		state := s.HibernateState()
		if !state.Eligible || len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindWait ||
			state.Wakes[0].At != plan.WaitDeadline.Format(time.RFC3339Nano) {
			t.Fatalf("clean continuation state = %+v, want eligible with the plan's wait", state)
		}
	})

	t.Run("nonwaiting continuation", func(t *testing.T) {
		sink := newLifecycleSink()
		opts := restoreOptions(t, scripted(nil), sink)
		opts.SessionID = "s1"
		plan := &core.ContinuationPlan{SessionID: "s1", RunID: "r1", Turn: 1, Phase: core.StateRequesting}
		s, _, err := core.Restore(opts, []core.Record{header("s1")}, core.WithContinuation(plan))
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		state := s.HibernateState()
		if !hasBlocker(state, core.BlockerNonwaitingContinuation) || !hasBlocker(state, core.BlockerPendingRun) {
			t.Fatalf("blockers = %v, want nonwaiting_continuation and pending_run", state.Blockers)
		}
	})
}

func TestHibernateEligibilityBlocksBusyWork(t *testing.T) {
	t.Run("active run", func(t *testing.T) {
		gated := newGatedTransport(t, fakeResponse{text: "done"}.turn())
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, gated, &echoTool{}, sink), core.WithOpening("logged"))
		if _, err := s.Prompt(context.Background(), "go"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		awaitSignal(t, gated.entered, "the run to reach the provider")
		state := s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerRunActive) {
			t.Fatalf("state = %+v, want run_active blocker", state)
		}
		close(gated.release)
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
	})

	t.Run("awaiting permission", func(t *testing.T) {
		asker := &gatedAsker{entered: make(chan struct{}), release: make(chan struct{})}
		policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}, ChainTimeout: time.Minute})
		if err != nil {
			t.Fatalf("policy: %v", err)
		}
		sink := newLifecycleSink()
		tool := &echoTool{result: "ran", class: core.ClassSideEffecting}
		opts := testOptions(t, scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"touch"}`)}}},
			{text: "done"},
		}), tool, sink)
		s := newTestSession(t, opts, core.WithOpening("logged"), core.WithPolicy(policy))
		out := startRun(t, s)
		awaitSignal(t, asker.entered, "the permission ask")
		state := s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerAwaitingPermission) {
			t.Fatalf("state = %+v, want awaiting_permission blocker", state)
		}
		close(asker.release)
		awaitRun(t, out)
	})

	t.Run("queued input", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			if _, err := s.Send("later", core.FollowUp); err != nil {
				t.Fatalf("Send: %v", err)
			}
			state := s.HibernateState()
			if state.Eligible || !hasBlocker(state, core.BlockerInputQueued) {
				t.Fatalf("state = %+v, want input_queued blocker", state)
			}
		})
	})
}

func TestHibernateRefusesBusySessionWithoutRecord(t *testing.T) {
	t.Run("running job refuses and clears", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tool := pootest.NewJobTool("job", core.BackgroundAllowed)
			tool.SetResult("job done")
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{jobCall("work", true)}},
				{text: "waiting"},
				{text: "handled result"},
			})
			sink := newLifecycleSink()
			opts := jobOptions(t, tr, tool, sink)
			s := newTestSession(t, opts, core.WithOpening("logged"))
			if _, err := s.Prompt(context.Background(), "start"); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			awaitSignal(t, tool.Started(), "the job to start")
			synctest.Wait()
			if s.State() != core.StateWaiting {
				t.Fatalf("state = %s, want waiting while the job holds the run", s.State())
			}
			state := s.HibernateState()
			if !hasBlocker(state, core.BlockerJobRunning) {
				t.Fatalf("blockers = %v, want job_running", state.Blockers)
			}
			_, err := s.Hibernate(context.Background())
			var notHibernatable *core.NotHibernatableError
			if !errors.Is(err, core.ErrNotHibernatable) || !errors.As(err, &notHibernatable) || !slices.Contains(notHibernatable.Blockers, core.BlockerJobRunning) {
				t.Fatalf("Hibernate error = %v, want ErrNotHibernatable naming job_running", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0 after refusal", got)
			}
			// The refused session stays usable: releasing the job lets its
			// result wake the waiting run, which settles, and the session
			// becomes eligible again.
			tool.Release()
			if state := awaitEligible(t, s); !state.Eligible {
				t.Fatalf("after the job teardown blockers = %v, want eligible", state.Blockers)
			}
		})
	})
}

func TestServiceJobBlocksHibernation(t *testing.T) {
	tool := newServiceTool()
	tool.exit = make(chan struct{})
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("service", true)}},
		{text: "started"},
		{text: "handled result"},
	})
	sink := newLifecycleSink()
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{MaxRunning: 2}
	s := newTestSession(t, opts, core.WithOpening("logged"))
	runSession(t, s, "start")
	awaitSignal(t, tool.started, "the service job to start")
	state := s.HibernateState()
	if state.Eligible || !hasBlocker(state, core.BlockerJobRunning) {
		t.Fatalf("service job state = %+v, want job_running (a run-scoped check would miss the service)", state)
	}
	if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
		t.Fatalf("Hibernate error = %v, want ErrNotHibernatable", err)
	}
	if got := sink.count("session.hibernated"); got != 0 {
		t.Fatalf("session.hibernated records = %d, want 0", got)
	}
	close(tool.exit)
	if state := awaitEligible(t, s); !state.Eligible {
		t.Fatalf("after the service job teardown blockers = %v, want eligible", state.Blockers)
	}
}

func TestJobFromEndedTurnBlocksHibernation(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("job done")
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("work", true)}},
		{text: "answer"},
		{text: "handled result"},
	})
	sink := newLifecycleSink()
	opts := jobOptions(t, tr, tool, sink)
	opts.MaxTurns = 1
	s := newTestSession(t, opts, core.WithOpening("logged"))
	res := runSession(t, s, "start")
	if res.Reason != core.ReasonMaxTurns {
		t.Fatalf("run settled %s, want max_turns with the job still running", res.Reason)
	}
	awaitSignal(t, tool.Started(), "the job to start")
	// The run that started the job has settled; the job still belongs to
	// that ended turn, so a run-scoped check finds no running job.
	if s.Running() {
		t.Fatal("the run is still active, want the finished turn")
	}
	state := s.HibernateState()
	if state.Eligible || !hasBlocker(state, core.BlockerJobRunning) {
		t.Fatalf("ended-turn job state = %+v, want job_running", state)
	}
	tool.Release()
	if state := awaitEligible(t, s); !state.Eligible {
		t.Fatalf("after the ended-turn job teardown blockers = %v, want eligible", state.Blockers)
	}
}

func TestHibernateRefusesEphemeralOrNilSinkOpening(t *testing.T) {
	t.Run("nil sink", func(t *testing.T) {
		opts := testOptions(t, scripted(nil), &echoTool{}, nil)
		s := newTestSession(t, opts)
		state := s.HibernateState()
		if !hasBlocker(state, core.BlockerEphemeralStore) || !hasBlocker(state, core.BlockerNoLifecyclePersistence) {
			t.Fatalf("blockers = %v, want ephemeral_store and no_lifecycle_persistence", state.Blockers)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate error = %v, want ErrNotHibernatable", err)
		}
	})

	t.Run("ephemeral opening", func(t *testing.T) {
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening("ephemeral"))
		state := s.HibernateState()
		if !hasBlocker(state, core.BlockerEphemeralStore) || hasBlocker(state, core.BlockerNoLifecyclePersistence) {
			t.Fatalf("blockers = %v, want only ephemeral_store", state.Blockers)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate error = %v, want ErrNotHibernatable", err)
		}
	})

	t.Run("no lifecycle persistence", func(t *testing.T) {
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}), core.WithOpening("logged"))
		state := s.HibernateState()
		if !hasBlocker(state, core.BlockerNoLifecyclePersistence) || hasBlocker(state, core.BlockerEphemeralStore) {
			t.Fatalf("blockers = %v, want only no_lifecycle_persistence", state.Blockers)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate error = %v, want ErrNotHibernatable", err)
		}
	})
}

func TestHibernateBlocksMutableSubscriptionAndPendingLimitReset(t *testing.T) {
	t.Run("mutable subscription", func(t *testing.T) {
		clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		sink := newLifecycleSink()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		sink.setBefore(func(rec core.Record) error {
			if rec.Meta().Record == "feed.subscribed" {
				once.Do(func() { close(entered) })
				<-release
			}
			return nil
		})
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
		subscribed := make(chan error, 1)
		go func() {
			_, _, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
			subscribed <- err
		}()
		<-entered
		state := s.HibernateState()
		if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) || !hasBlocker(state, core.BlockerOutstandingWrite) {
			t.Fatalf("state = %+v, want mutable_subscription and outstanding_write", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate error = %v, want ErrNotHibernatable", err)
		}
		close(release)
		if err := awaitSignal(t, subscribed, "the subscription to land"); err != nil {
			t.Fatalf("SubscribeFeed: %v", err)
		}
		clock.awaitWait(t)
		awaitEligible(t, s)
	})

	t.Run("pending limit reset", func(t *testing.T) {
		sink := newLifecycleSink()
		tr := pootest.NewTransport(limited(core.ProviderKindUsageLimit, time.Hour), pootest.Turn{Text: "unused"})
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.LimitResume = true
		s := newTestSession(t, opts, core.WithOpening("logged"))
		core.ResumeAtTheReset(s)
		runID := promptRun(t, s)
		if _, err := s.WaitRun(context.Background(), runID); err != nil {
			t.Fatalf("WaitRun: %v", err)
		}
		state := s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerPendingLimitReset) {
			t.Fatalf("state = %+v, want pending_limit_reset", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate error = %v, want ErrNotHibernatable", err)
		}
	})
}

func TestHibernateSnapshotsArmedTimerExactly(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := newHibernateTimerClock(t0)
	sink := newLifecycleSink()
	s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
		core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
	core.SetNowForTest(s, clock.Now)
	if _, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"}); err != nil || !started {
		t.Fatalf("first SubscribeFeed = %v, %v", started, err)
	}
	if wait := clock.awaitWait(t); wait != 5*time.Minute {
		t.Fatalf("first timer waits %s, want 5m", wait)
	}
	clock.Advance(2 * time.Minute)
	if _, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "10m"}); err != nil || !started {
		t.Fatalf("second SubscribeFeed = %v, %v", started, err)
	}
	if wait := clock.awaitWait(t); wait != 10*time.Minute {
		t.Fatalf("second timer waits %s, want 10m", wait)
	}
	// Partially elapsed: the 5m timer is 2m into its wait and the 10m timer
	// is 0m into its wait when it arms at T+2m. Advancing the clock must
	// not recompute either armed instant.
	clock.Advance(3 * time.Minute)
	want := []core.WakeDeadline{
		{Kind: core.WakeKindTimer, Instance: "timer[schedule=5m]", At: t0.Add(5 * time.Minute).Format(time.RFC3339Nano), Schedule: "5m"},
		{Kind: core.WakeKindTimer, Instance: "timer[schedule=10m]", At: t0.Add(12 * time.Minute).Format(time.RFC3339Nano), Schedule: "10m"},
	}
	state := awaitEligible(t, s)
	if !slices.Equal(state.Wakes, want) {
		t.Fatalf("wakes = %+v, want %+v", state.Wakes, want)
	}
	if _, err := s.Hibernate(context.Background()); err != nil {
		t.Fatalf("Hibernate: %v", err)
	}
	recs := sink.lifecycleRecords()
	if len(recs) != 1 {
		t.Fatalf("lifecycle records = %d, want 1", len(recs))
	}
	hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
	if !ok {
		t.Fatalf("lifecycle record = %T, want *SessionHibernatedRecord", recs[0])
	}
	if !slices.Equal(hibernated.Wakes, want) {
		t.Fatalf("committed wakes = %+v, want exact %+v", hibernated.Wakes, want)
	}
	if hibernated.At != clock.Now().Format(time.RFC3339Nano) {
		t.Fatalf("hibernated at = %q, want %q", hibernated.At, clock.Now().Format(time.RFC3339Nano))
	}
}

func TestHibernateWritesRecordAndUnloads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		core.SetNowForTest(s, func() time.Time { return now })
		runID := startWaitingRun(t, s)
		state := s.HibernateState()
		got, err := s.Hibernate(context.Background())
		if err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		if !slices.Equal(got.Wakes, state.Wakes) || !got.Eligible {
			t.Fatalf("returned state = %+v, want committed %+v", got, state)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
		if !ok || hibernated.At != now.Format(time.RFC3339Nano) || !slices.Equal(hibernated.Wakes, state.Wakes) {
			t.Fatalf("hibernated record = %+v, want At %s and wakes %+v", recs[0], now.Format(time.RFC3339Nano), state.Wakes)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0 (clean unload owns the run)", got)
		}
		if s.Running() || s.ActiveRunID() != "" || s.State() != core.StateWaiting {
			t.Fatalf("after unload running=%v active=%q state=%s transitions=%v requests=%d, want no active run", s.Running(), s.ActiveRunID(), s.State(), s.Transitions(), len(tr.Requests()))
		}
		if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("Wait after unload = %v, want ErrSessionUnloaded", err)
		}
		if _, err := s.WaitRun(context.Background(), runID); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("WaitRun after unload = %v, want ErrSessionUnloaded", err)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after unload = %v, want ErrSessionClosed", err)
		}
		if state := s.HibernateState(); state.Eligible || !hasBlocker(state, core.BlockerClosed) {
			t.Fatalf("after unload state = %+v, want closed blocker", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("second Hibernate = %v, want ErrSessionClosed", err)
		}
		if err := s.WaitClosed(context.Background()); err != nil {
			t.Fatalf("WaitClosed: %v", err)
		}
	})
}

func TestUnloadDoesNotWeakenCloseFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		startWaitingRun(t, s)
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		settled := sink.Settled()
		if settled == nil {
			t.Fatal("ordinary close wrote no run.settled")
		}
		if settled.Reason != core.ReasonCancelled || settled.Detail.Source != "cancel:close" {
			t.Fatalf("run.settled = %s/%s, want cancelled/cancel:close", settled.Reason, settled.Detail.Source)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}
	})
}

func TestUnloadRacingClose(t *testing.T) {
	t.Run("unload wins the claim", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				once.Do(func() { close(hookEntered) })
				<-hookRelease
			}})()
			hibernated := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hibernated <- err
			}()
			<-hookEntered
			closed := make(chan error, 1)
			go func() { closed <- s.Close() }()
			synctest.Wait()
			select {
			case err := <-closed:
				t.Fatalf("Close returned %v while the unload claim stood", err)
			default:
			}
			close(hookRelease)
			if err := awaitSignal(t, hibernated, "Hibernate"); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}
			closeErr := awaitSignal(t, closed, "Close")
			if closeErr != nil && !errors.Is(closeErr, core.ErrCloseInProgress) {
				t.Fatalf("Close = %v, want nil or ErrCloseInProgress", closeErr)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
		})
	})

	t.Run("close wins before hibernate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrSessionClosed) {
				t.Fatalf("Hibernate = %v, want ErrSessionClosed", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			if got := sink.count("run.settled"); got != 1 {
				t.Fatalf("run.settled records = %d, want 1", got)
			}
		})
	})
}

func TestUnloadRacingTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 2*time.Minute), core.WithOpening("logged"))
		startWaitingRun(t, s)
		hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
		var once sync.Once
		defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
			once.Do(func() { close(hookEntered) })
			<-hookRelease
		}})()
		hibernated := make(chan error, 1)
		go func() {
			_, err := s.Hibernate(context.Background())
			hibernated <- err
		}()
		<-hookEntered
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		select {
		case err := <-hibernated:
			t.Fatalf("Hibernate returned %v before the timeout race resolved", err)
		default:
		}
		close(hookRelease)
		if err := awaitSignal(t, hibernated, "Hibernate"); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
		}
	})
}

func TestPanicBeforeAndAfterUnloadCommitment(t *testing.T) {
	t.Run("before commitment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				panic("before commitment")
			}})()
			_, err := s.Hibernate(context.Background())
			if err == nil || !strings.Contains(err.Error(), "before commitment") {
				t.Fatalf("Hibernate = %v, want the recovered panic", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if state := s.HibernateState(); !state.Eligible {
				t.Fatalf("after rollback blockers = %v, want eligible", state.Blockers)
			}
			// The claim rolled back, so ordinary close still settles the run.
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if sink.Settled() == nil {
				t.Fatal("ordinary close did not write run.settled after the rollback")
			}
		})
	})

	t.Run("after commitment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			defer s.SetHibernateHooks(&core.HibernateHooks{AfterHibernateWrite: func() {
				panic("after commitment")
			}})()
			_, err := s.Hibernate(context.Background())
			if err == nil || !strings.Contains(err.Error(), "after commitment") {
				t.Fatalf("Hibernate = %v, want the recovered panic", err)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
				t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
			}
			if err := s.WaitClosed(context.Background()); err == nil {
				t.Fatal("WaitClosed = nil, want the joined panic error")
			}
		})
	})
}

func TestUnloadResolvesWaitingCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		runID := startWaitingRun(t, s)
		waitResults := make(chan error, 1)
		go func() {
			_, err := s.Wait(context.Background())
			waitResults <- err
		}()
		runResults := make(chan error, 1)
		go func() {
			_, err := s.WaitRun(context.Background(), runID)
			runResults <- err
		}()
		synctest.Wait()
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		if err := awaitSignal(t, waitResults, "Wait"); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
		}
		if err := awaitSignal(t, runResults, "WaitRun"); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("WaitRun = %v, want ErrSessionUnloaded", err)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
	})
}

func TestStalledDriverNeverReleasesEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		var closes atomic.Int32
		attach := func(context.Context, *core.Attach) (func() error, error) {
			return func() error { closes.Add(1); return nil }, nil
		}
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute),
			core.WithOpening("logged"), core.WithSessionAttach(attach))
		startWaitingRun(t, s)
		driverEntered, driverRelease := make(chan struct{}), make(chan struct{})
		var once sync.Once
		defer s.SetHibernateHooks(&core.HibernateHooks{BeforeDriverDone: func() {
			once.Do(func() { close(driverEntered) })
			<-driverRelease
		}})()
		done := make(chan error, 1)
		go func() {
			_, err := s.Hibernate(context.Background())
			done <- err
		}()
		<-driverEntered
		synctest.Wait()
		closed := make(chan error, 1)
		go func() { closed <- s.WaitClosed(context.Background()) }()
		// Let the hang budget expire in virtual time: the diagnostic is not
		// permission to release before the driver actually stops.
		time.Sleep(6 * time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Hibernate returned %v while the driver was stalled", err)
		default:
		}
		select {
		case err := <-closed:
			t.Fatalf("WaitClosed returned %v while the driver was stalled", err)
		default:
		}
		if got := closes.Load(); got != 0 {
			t.Fatalf("the attach closer ran %d times before the driver stopped, want 0", got)
		}
		close(driverRelease)
		err := awaitSignal(t, done, "Hibernate on a stalled driver")
		if !errors.Is(err, core.ErrUnloadStalled) {
			t.Fatalf("Hibernate = %v, want ErrUnloadStalled", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if got := closes.Load(); got != 1 {
			t.Fatalf("the attach closer ran %d times, want exactly once", got)
		}
		if err := awaitSignal(t, closed, "WaitClosed after the stalled driver stopped"); !errors.Is(err, core.ErrUnloadStalled) {
			t.Fatalf("WaitClosed = %v, want ErrUnloadStalled", err)
		}
	})
}

// closerTool is a tool that counts its session close, so a teardown that
// panics before it still proves the remaining cleanup ran.
type closerTool struct {
	*echoTool
	closes   *atomic.Int32
	closeErr error
}

func (t *closerTool) CloseSession(string) error {
	t.closes.Add(1)
	return t.closeErr
}

// closerTransport is a transport that counts its session close.
type closerTransport struct {
	*pootest.Transport
	closes   *atomic.Int32
	closeErr error
}

func (t *closerTransport) CloseSession(string) error {
	t.closes.Add(1)
	return t.closeErr
}

func TestCommittedTeardownPanicStillCompletesCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		var transportCloses, toolCloses atomic.Int32
		tr := &closerTransport{Transport: scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}}), closes: &transportCloses}
		opts := waitingOptions(t, tr, sink, 10*time.Minute)
		opts.Tools["echo"] = &closerTool{echoTool: &echoTool{}, closes: &toolCloses}
		attach := func(context.Context, *core.Attach) (func() error, error) {
			return func() error { panic("attach closer boom") }, nil
		}
		s := newTestSession(t, opts, core.WithOpening("logged"), core.WithSessionAttach(attach))
		startWaitingRun(t, s)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		closed := make(chan error, 1)
		go func() { closed <- s.WaitClosed(ctx) }()
		_, err := s.Hibernate(context.Background())
		if err == nil || !strings.Contains(err.Error(), "attach closer boom") {
			t.Fatalf("Hibernate = %v, want the recovered attach closer panic", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if got := transportCloses.Load(); got != 1 {
			t.Fatalf("the transport closer ran %d times after the panicking attach closer, want 1", got)
		}
		if got := toolCloses.Load(); got != 1 {
			t.Fatalf("the tool closer ran %d times after the panicking attach closer, want 1", got)
		}
		closedErr := awaitSignal(t, closed, "WaitClosed after the panicking teardown")
		if closedErr == nil || !strings.Contains(closedErr.Error(), "attach closer boom") {
			t.Fatalf("WaitClosed = %v, want the recovered attach closer panic", closedErr)
		}
		if again := s.WaitClosed(context.Background()); again == nil || !strings.Contains(again.Error(), "attach closer boom") {
			t.Fatalf("second WaitClosed = %v, want the published panic error", again)
		}
		if got := transportCloses.Load(); got != 1 {
			t.Fatalf("the transport closer ran %d times on the second WaitClosed, want 1", got)
		}
	})
}

func TestUnloadFailureAppendFlushRelease(t *testing.T) {
	t.Run("append failure rolls back", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			appendErr := errors.New("hibernate append refused")
			sink := newLifecycleSink()
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "session.hibernated" {
					return &session.LifecycleWriteError{Err: appendErr}
				}
				return nil
			})
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, appendErr) {
				t.Fatalf("Hibernate = %v, want %v", err, appendErr)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if state := s.HibernateState(); !state.Eligible {
				t.Fatalf("after rollback blockers = %v, want eligible", state.Blockers)
			}
			// The noncommitted unload failure did not suppress ordinary
			// settlement.
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if got := sink.count("run.settled"); got != 1 {
				t.Fatalf("run.settled records = %d, want 1 after ordinary close", got)
			}
		})
	})

	t.Run("flush failure is reported after commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			flushErr := errors.New("hibernate flush refused")
			sink := newLifecycleSink()
			sink.setFlushFault(flushErr)
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, flushErr) {
				t.Fatalf("Hibernate = %v, want %v", err, flushErr)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
				t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
			}
			if err := s.WaitClosed(context.Background()); !errors.Is(err, flushErr) {
				t.Fatalf("WaitClosed = %v, want %v", err, flushErr)
			}
		})
	})

	t.Run("teardown failure joins but keeps the unload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			teardownErr := errors.New("attach close refused")
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			attach := func(context.Context, *core.Attach) (func() error, error) {
				return func() error { return teardownErr }, nil
			}
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute),
				core.WithOpening("logged"), core.WithSessionAttach(attach))
			startWaitingRun(t, s)
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, teardownErr) {
				t.Fatalf("Hibernate = %v, want %v", err, teardownErr)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
				t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
			}
			if err := s.WaitClosed(context.Background()); !errors.Is(err, teardownErr) {
				t.Fatalf("WaitClosed = %v, want %v", err, teardownErr)
			}
		})
	})
}

func TestUnloadRefusalLeavesLiveSessionUsable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{pauseCall()}},
			{text: "woke"},
			{text: "followed up"},
		})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		startWaitingRun(t, s)
		if _, err := s.Send("later", core.FollowUp); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate = %v, want ErrNotHibernatable", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}
		if _, err := s.Send("wake", core.Steer); err != nil {
			t.Fatalf("Send steer: %v", err)
		}
		if state := awaitEligible(t, s); !state.Eligible {
			t.Fatalf("after the run settled blockers = %v, want eligible", state.Blockers)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate after refusal: %v", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
	})
}

func TestUnloadRefusesSendDuringWriteBarrier(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode core.InputMode
	}{
		{"steer", core.Steer},
		{"interrupt", core.Interrupt},
		{"follow-up", core.FollowUp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sink := newLifecycleSink()
				tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
				s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
				startWaitingRun(t, s)
				hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
				var once sync.Once
				defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
					once.Do(func() { close(hookEntered) })
					<-hookRelease
				}})()
				hib := make(chan error, 1)
				go func() {
					_, err := s.Hibernate(context.Background())
					hib <- err
				}()
				<-hookEntered
				if _, err := s.Send("during unload", tc.mode); !errors.Is(err, core.ErrSessionClosed) {
					t.Fatalf("Send(%s) during the unload write barrier = %v, want ErrSessionClosed", tc.mode, err)
				}
				if got := sink.count("input.queued"); got != 0 {
					t.Fatalf("input.queued records = %d, want 0", got)
				}
				close(hookRelease)
				if err := awaitSignal(t, hib, "Hibernate"); err != nil {
					t.Fatalf("Hibernate: %v", err)
				}
				if got := sink.count("session.hibernated"); got != 1 {
					t.Fatalf("session.hibernated records = %d, want 1", got)
				}
				if got := sink.count("run.settled"); got != 0 {
					t.Fatalf("run.settled records = %d, want 0", got)
				}
				if got := sink.count("input.queued"); got != 0 {
					t.Fatalf("input.queued records after the unload = %d, want 0", got)
				}
				if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
					t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
				}
			})
		})
	}
}

func TestSendWinningBeforeUnloadPreventsHibernation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "woke"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		runID := startWaitingRun(t, s)
		if _, err := s.Send("wake", core.Steer); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate after Send won = %v, want ErrNotHibernatable", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}
		res, err := s.WaitRun(context.Background(), runID)
		if err != nil {
			t.Fatalf("WaitRun: %v", err)
		}
		if res.Reason != core.ReasonEndTurn {
			t.Fatalf("run settled %s, want end_turn", res.Reason)
		}
		if got := sink.count("input.queued"); got != 1 {
			t.Fatalf("input.queued records = %d, want 1", got)
		}
		if got := sink.count("input.delivered"); got != 1 {
			t.Fatalf("input.delivered records = %d, want 1", got)
		}
		delivered := false
		for _, rec := range sink.allRecords() {
			msg, ok := rec.(*core.MessageRecord)
			if !ok {
				continue
			}
			for _, block := range msg.Content {
				if strings.Contains(block.Text, "wake") {
					delivered = true
				}
			}
		}
		if !delivered {
			t.Fatal("the accepted input never reached the model's view")
		}
	})
}

func TestTimerCancelSerializesWithUnload(t *testing.T) {
	t.Run("cancel before the reservation leaves no wake", func(t *testing.T) {
		clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
		origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
		if err != nil || !started {
			t.Fatalf("SubscribeFeed = %v, %v", started, err)
		}
		clock.awaitWait(t)
		if state := awaitEligible(t, s); len(state.Wakes) != 1 {
			t.Fatalf("wakes before cancel = %+v, want one timer wake", state.Wakes)
		}
		if err := s.CancelJob(origin); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		state := awaitEligible(t, s)
		if len(state.Wakes) != 0 {
			t.Fatalf("wakes after cancel = %+v, want none", state.Wakes)
		}
		if got := sink.count("feed.unsubscribed"); got != 1 {
			t.Fatalf("feed.unsubscribed records = %d, want 1", got)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
		if !ok || len(hibernated.Wakes) != 0 {
			t.Fatalf("hibernated wakes = %+v, want none after the cancel", recs[0])
		}
	})

	t.Run("cancel after the reservation is refused without unsubscribe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sink := newLifecycleSink()
			s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
				core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
			origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
			if err != nil || !started {
				t.Fatalf("SubscribeFeed = %v, %v", started, err)
			}
			clock.awaitWait(t)
			state := awaitEligible(t, s)
			if len(state.Wakes) != 1 {
				t.Fatalf("wakes before unload = %+v, want one timer wake", state.Wakes)
			}
			hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				once.Do(func() { close(hookEntered) })
				<-hookRelease
			}})()
			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			<-hookEntered
			cancelled := make(chan error, 1)
			go func() { cancelled <- s.CancelJob(origin) }()
			synctest.Wait()
			select {
			case err := <-cancelled:
				t.Fatalf("CancelJob returned %v while the unload reservation stood", err)
			default:
			}
			close(hookRelease)
			if err := awaitSignal(t, hib, "Hibernate"); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}
			if err := awaitSignal(t, cancelled, "CancelJob"); !errors.Is(err, core.ErrSessionClosed) {
				t.Fatalf("CancelJob = %v, want ErrSessionClosed", err)
			}
			if got := sink.count("feed.unsubscribed"); got != 0 {
				t.Fatalf("feed.unsubscribed records = %d, want 0", got)
			}
			if got := sink.count("feed.subscribed"); got != 1 {
				t.Fatalf("feed.subscribed records = %d, want 1", got)
			}
			recs := sink.lifecycleRecords()
			if len(recs) != 1 {
				t.Fatalf("lifecycle records = %d, want 1", len(recs))
			}
			hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
			if !ok || !slices.Equal(hibernated.Wakes, state.Wakes) {
				t.Fatalf("hibernated wakes = %+v, want the timer wake %+v", recs[0], state.Wakes)
			}
		})
	})
}

func TestCancelRunArbitratesWithUnload(t *testing.T) {
	t.Run("successful unload reports no cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			runID := startWaitingRun(t, s)
			hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				once.Do(func() { close(hookEntered) })
				<-hookRelease
			}})()
			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			<-hookEntered
			cancelled := make(chan bool, 1)
			go func() { cancelled <- s.CancelRun(runID, "probe") }()
			synctest.Wait()
			select {
			case got := <-cancelled:
				t.Fatalf("CancelRun returned %v while the unload claim stood", got)
			default:
			}
			close(hookRelease)
			if err := awaitSignal(t, hib, "Hibernate"); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}
			if got := awaitSignal(t, cancelled, "CancelRun"); got {
				t.Fatal("CancelRun reported cancellation after losing to the unload")
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if _, err := s.WaitRun(context.Background(), runID); !errors.Is(err, core.ErrSessionUnloaded) {
				t.Fatalf("WaitRun = %v, want ErrSessionUnloaded", err)
			}
		})
	})

	t.Run("failed unload preserves cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			appendErr := errors.New("hibernate append refused")
			sink := newLifecycleSink()
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "session.hibernated" {
					return &session.LifecycleWriteError{Err: appendErr}
				}
				return nil
			})
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			runID := startWaitingRun(t, s)
			hookEntered, hookRelease := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				once.Do(func() { close(hookEntered) })
				<-hookRelease
			}})()
			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			<-hookEntered
			cancelled := make(chan bool, 1)
			go func() { cancelled <- s.CancelRun(runID, "probe") }()
			synctest.Wait()
			select {
			case got := <-cancelled:
				t.Fatalf("CancelRun returned %v while the unload claim stood", got)
			default:
			}
			close(hookRelease)
			if err := awaitSignal(t, hib, "Hibernate"); !errors.Is(err, appendErr) {
				t.Fatalf("Hibernate = %v, want %v", err, appendErr)
			}
			if got := awaitSignal(t, cancelled, "CancelRun"); !got {
				t.Fatal("CancelRun did not report cancellation after the unload rolled back")
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			if got := sink.count("run.settled"); got != 1 {
				t.Fatalf("run.settled records = %d, want 1", got)
			}
			res, err := s.WaitRun(context.Background(), runID)
			if err != nil {
				t.Fatalf("WaitRun: %v", err)
			}
			if res.Reason != core.ReasonCancelled {
				t.Fatalf("result reason = %s, want cancelled", res.Reason)
			}
		})
	})
}

func TestHibernateStateChangeNotifiesStandaloneWriteBlockerClear(t *testing.T) {
	sink := newLifecycleSink()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	sink.setBefore(func(rec core.Record) error {
		if rec.Meta().Record == "session.closed" {
			once.Do(func() { close(entered) })
			<-release
		}
		return nil
	})
	s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening("logged"))
	changed := s.HibernateStateChanged()
	select {
	case <-changed:
	default:
	}
	written := make(chan error, 1)
	go func() { written <- s.RecordClosed(context.Background(), "probe") }()
	<-entered
	// The host reacts to the write's blocker notification and samples it.
	select {
	case <-changed:
	default:
	}
	if state := s.HibernateState(); !hasBlocker(state, core.BlockerOutstandingWrite) {
		t.Fatalf("held standalone write blockers = %v, want outstanding_write", state.Blockers)
	}
	close(release)
	if err := awaitSignal(t, written, "RecordClosed"); err != nil {
		t.Fatalf("RecordClosed: %v", err)
	}
	awaitSignal(t, changed, "the standalone write blocker clear notification")
	if state := s.HibernateState(); !state.Eligible {
		t.Fatalf("after the standalone write release blockers = %v, want eligible", state.Blockers)
	}
}

func TestDeliveredWakeBlocksHibernationUntilDriverLeavesWaiting(t *testing.T) {
	t.Run("ordinary input", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "woke"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			runID := startWaitingRun(t, s)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(s.SetJobRaceHooks(&core.JobRaceHooks{BeforeWaitLeaves: func() {
				once.Do(func() { close(entered) })
				<-release
			}}))
			if _, err := s.Send("wake", core.Steer); err != nil {
				t.Fatalf("Send: %v", err)
			}
			<-entered
			synctest.Wait()
			if state := s.HibernateState(); !hasBlocker(state, core.BlockerUnsettledDelivery) {
				t.Fatalf("state between delivery and transition = %+v, want unsettled_delivery", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate between delivery and transition = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			close(release)
			if _, err := s.WaitRun(context.Background(), runID); err != nil {
				t.Fatalf("WaitRun: %v", err)
			}
		})
	})

	t.Run("job delivery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sink := newLifecycleSink()
			tool := pootest.NewJobTool("job", core.BackgroundAllowed)
			tool.SetResult("job done")
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{jobCall("work", true)}},
				{text: "handled"},
			})
			opts := jobOptions(t, tr, tool, sink)
			s := newTestSession(t, opts, core.WithOpening("logged"),
				core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
			if _, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"}); err != nil || !started {
				t.Fatalf("SubscribeFeed = %v, %v", started, err)
			}
			clock.awaitWait(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(s.SetJobRaceHooks(&core.JobRaceHooks{BeforeWaitLeaves: func() {
				once.Do(func() { close(entered) })
				<-release
			}}))
			runID, err := s.Prompt(context.Background(), "start")
			if err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			awaitSignal(t, tool.Started(), "the job to start")
			synctest.Wait()
			tool.Release()
			<-entered
			synctest.Wait()
			if state := s.HibernateState(); !hasBlocker(state, core.BlockerUnsettledDelivery) {
				t.Fatalf("state after the job result delivery = %+v, want unsettled_delivery", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate after the job result delivery = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			close(release)
			if _, err := s.WaitRun(context.Background(), runID); err != nil {
				t.Fatalf("WaitRun: %v", err)
			}
		})
	})

	t.Run("timeout notice", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			runID := startWaitingRun(t, s)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(s.SetJobRaceHooks(&core.JobRaceHooks{BeforeWaitLeaves: func() {
				once.Do(func() { close(entered) })
				<-release
			}}))
			time.Sleep(10 * time.Minute)
			<-entered
			synctest.Wait()
			if state := s.HibernateState(); !hasBlocker(state, core.BlockerUnsettledDelivery) {
				t.Fatalf("state after the timeout notice = %+v, want unsettled_delivery", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate after the timeout notice = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			close(release)
			if _, err := s.WaitRun(context.Background(), runID); err != nil {
				t.Fatalf("WaitRun: %v", err)
			}
		})
	})
}

// startWaitingRunForStore prompts a session and waits for the run to enter
// the waiting state without requiring a synctest bubble.
func startWaitingRunForStore(t *testing.T, s *core.Session) string {
	t.Helper()
	changed := s.HibernateStateChanged()
	runID, err := s.Prompt(context.Background(), "wait")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	for s.State() != core.StateWaiting {
		awaitSignal(t, changed, "the run to enter the waiting state")
	}
	return runID
}

// realStoreWaitingSession builds a waiting session over a real file store
// with the session id the helper header uses.
func realStoreWaitingSession(t *testing.T, tr core.ChatTransport, hooks *session.LifecycleHooks, fns ...core.Option) (*session.FileStore, *core.Session) {
	t.Helper()
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), header("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if hooks != nil {
		t.Cleanup(store.SetLifecycleHooks(hooks))
	}
	opts := waitingOptions(t, tr, store, 10*time.Minute)
	s := newTestSession(t, opts, append([]core.Option{core.WithOpening("logged")}, fns...)...)
	return store, s
}

func TestHibernateRefusesWrappedNonLifecycleStore(t *testing.T) {
	t.Run("recording over a memory store", func(t *testing.T) {
		rec := &session.Recording{Store: session.NewMemory()}
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, rec), core.WithOpening("logged"))
		state := s.HibernateState()
		if !hasBlocker(state, core.BlockerNoLifecyclePersistence) || hasBlocker(state, core.BlockerEphemeralStore) {
			t.Fatalf("blockers = %v, want no_lifecycle_persistence", state.Blockers)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate = %v, want ErrNotHibernatable", err)
		}
		for _, rec := range rec.Records() {
			if rec.Meta().Record == "session.hibernated" {
				t.Fatal("the refused unload wrote a session.hibernated record")
			}
		}
	})

	t.Run("recording over a supported store", func(t *testing.T) {
		store, err := session.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if _, err := store.Create(context.Background(), header("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		rec := &session.Recording{Store: store}
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, rec, 10*time.Minute), core.WithOpening("logged"))
		startWaitingRunForStore(t, s)
		if state := s.HibernateState(); !state.Eligible {
			t.Fatalf("blockers = %v, want eligible through the recording", state.Blockers)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate through the recording: %v", err)
		}
		records, err := store.ReadRecords(context.Background())
		if err != nil {
			t.Fatalf("reading the stored records: %v", err)
		}
		if got := session.LifecycleOf(records); got != session.LifecycleHibernated {
			t.Fatalf("stored lifecycle = %s, want hibernated", got)
		}
	})
}

func TestHibernateAmbiguousLifecycleWriteFailsClosed(t *testing.T) {
	t.Run("sink reports ambiguity after the record lands", func(t *testing.T) {
		writeErr := errors.New("hibernate sync refused")
		sink := newLifecycleSink()
		sink.setAfterWrite(func(rec core.Record) error {
			if rec.Meta().Record == "session.hibernated" {
				return &session.LifecycleWriteError{Err: writeErr, Ambiguous: true}
			}
			return nil
		})
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		startWaitingRunForStore(t, s)
		_, err := s.Hibernate(context.Background())
		if !errors.Is(err, writeErr) || !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("Hibernate = %v, want the write failure and ErrUnloadOutcomeUncertain", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after the ambiguous append = %v, want ErrSessionClosed", err)
		}
		if _, err := s.Send("again", core.Steer); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Send after the ambiguous append = %v, want ErrSessionClosed", err)
		}
		if state := s.HibernateState(); !hasBlocker(state, core.BlockerClosed) {
			t.Fatalf("state after the ambiguous append = %+v, want the closed blocker", state)
		}
		if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
		}
		closedErr := s.WaitClosed(context.Background())
		if !errors.Is(closedErr, writeErr) || !errors.Is(closedErr, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("WaitClosed = %v, want the joined write failure and uncertain outcome", closedErr)
		}
	})

	t.Run("real file store post-append sync failure", func(t *testing.T) {
		syncErr := errors.New("file lifecycle sync refused")
		var fail atomic.Bool
		fail.Store(true)
		hooks := &session.LifecycleHooks{LifecycleSyncFault: func() error {
			if fail.Load() {
				return syncErr
			}
			return nil
		}}
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		store, s := realStoreWaitingSession(t, tr, hooks)
		startWaitingRunForStore(t, s)
		_, err := s.Hibernate(context.Background())
		if !errors.Is(err, syncErr) || !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("Hibernate = %v, want the sync failure and ErrUnloadOutcomeUncertain", err)
		}
		if got := sinkCount(store, "run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after the ambiguous file sync failure = %v, want ErrSessionClosed", err)
		}
		if err := s.WaitClosed(context.Background()); !errors.Is(err, syncErr) || !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("WaitClosed = %v, want the sync failure and uncertain outcome", err)
		}
		fail.Store(false)
		records, err := store.ReadRecords(context.Background())
		if err != nil {
			t.Fatalf("reading the stored records: %v", err)
		}
		if got := session.LifecycleOf(records); got != session.LifecycleHibernated {
			t.Fatalf("stored lifecycle after the failed sync = %s, want the record that landed", got)
		}
	})

	t.Run("real file store zero-byte failure rolls back", func(t *testing.T) {
		writeErr := errors.New("file lifecycle write refused")
		var fail atomic.Bool
		fail.Store(true)
		hooks := &session.LifecycleHooks{BeforeLifecycleWrite: func() error {
			if fail.Load() {
				return writeErr
			}
			return nil
		}}
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		store, s := realStoreWaitingSession(t, tr, hooks)
		startWaitingRunForStore(t, s)
		_, err := s.Hibernate(context.Background())
		if !errors.Is(err, writeErr) {
			t.Fatalf("Hibernate = %v, want the zero-byte write failure", err)
		}
		if errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("Hibernate = %v, a zero-byte failure must not report an uncertain outcome", err)
		}
		if state := s.HibernateState(); !state.Eligible {
			t.Fatalf("after the zero-byte rollback blockers = %v, want eligible", state.Blockers)
		}
		fail.Store(false)
		records, readErr := store.ReadRecords(context.Background())
		if readErr != nil {
			t.Fatalf("reading the stored records: %v", readErr)
		}
		if got := session.LifecycleOf(records); got != session.LifecycleOpen {
			t.Fatalf("stored lifecycle after the zero-byte failure = %s, want open", got)
		}
		fail.Store(true)
		if err := s.Close(); err != nil {
			t.Fatalf("Close after the rollback: %v", err)
		}
		fail.Store(false)
		records, readErr = store.ReadRecords(context.Background())
		if readErr != nil {
			t.Fatalf("reading the settled records: %v", readErr)
		}
		settled := 0
		for _, rec := range records {
			if rec.Meta().Record == "run.settled" {
				settled++
			}
		}
		if settled != 1 {
			t.Fatalf("run.settled records = %d, want 1 after ordinary close", settled)
		}
	})
}

func TestHibernateUnclassifiedLifecycleErrorFailsClosed(t *testing.T) {
	t.Run("sink retains the record and returns an ordinary error", func(t *testing.T) {
		ordinaryErr := errors.New("hibernate bookkeeping failed")
		sink := newLifecycleSink()
		sink.setAfterWrite(func(rec core.Record) error {
			if rec.Meta().Record == "session.hibernated" {
				return ordinaryErr
			}
			return nil
		})
		var closes atomic.Int32
		attach := func(context.Context, *core.Attach) (func() error, error) {
			return func() error { closes.Add(1); return nil }, nil
		}
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute),
			core.WithOpening("logged"), core.WithSessionAttach(attach))
		startWaitingRunForStore(t, s)
		_, err := s.Hibernate(context.Background())
		if !errors.Is(err, ordinaryErr) || !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("Hibernate = %v, want the ordinary error and ErrUnloadOutcomeUncertain", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after the unclassified error = %v, want ErrSessionClosed", err)
		}
		if state := s.HibernateState(); !hasBlocker(state, core.BlockerClosed) {
			t.Fatalf("state after the unclassified error = %+v, want the closed blocker", state)
		}
		if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
		}
		closedErr := s.WaitClosed(context.Background())
		if !errors.Is(closedErr, ordinaryErr) || !errors.Is(closedErr, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("WaitClosed = %v, want the joined ordinary error and uncertain outcome", closedErr)
		}
		if got := closes.Load(); got != 1 {
			t.Fatalf("the attach closer ran %d times, want exactly once", got)
		}
	})

	t.Run("sink returns an ordinary error before writing", func(t *testing.T) {
		ordinaryErr := errors.New("hibernate bookkeeping failed")
		sink := newLifecycleSink()
		sink.setBefore(func(rec core.Record) error {
			if rec.Meta().Record == "session.hibernated" {
				return ordinaryErr
			}
			return nil
		})
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
		startWaitingRunForStore(t, s)
		_, err := s.Hibernate(context.Background())
		if !errors.Is(err, ordinaryErr) || !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("Hibernate = %v, want the ordinary error and ErrUnloadOutcomeUncertain", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after the unclassified error = %v, want ErrSessionClosed", err)
		}
		if err := s.WaitClosed(context.Background()); !errors.Is(err, ordinaryErr) || !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("WaitClosed = %v, want the joined ordinary error and uncertain outcome", err)
		}
	})
}

// panickingLifecycleNoncommitmentError is a failed lifecycle append whose
// noncommitment classification panics after the sink retained the record.
type panickingLifecycleNoncommitmentError struct {
	err error
}

func (e *panickingLifecycleNoncommitmentError) Error() string { return e.err.Error() }
func (e *panickingLifecycleNoncommitmentError) Unwrap() error { return e.err }

func (e *panickingLifecycleNoncommitmentError) LifecycleWriteNoncommitted() bool {
	panic("lifecycle classification boom")
}

func TestHibernateLifecycleClassificationPanicFailsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writeErr := errors.New("hibernate sync refused")
		sink := newLifecycleSink()
		sink.setAfterWrite(func(rec core.Record) error {
			if rec.Meta().Record == "session.hibernated" {
				return &panickingLifecycleNoncommitmentError{err: writeErr}
			}
			return nil
		})
		var closes atomic.Int32
		attach := func(context.Context, *core.Attach) (func() error, error) {
			return func() error { closes.Add(1); return nil }, nil
		}
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute),
			core.WithOpening("logged"), core.WithSessionAttach(attach))
		runID := startWaitingRun(t, s)

		waitErr := make(chan error, 1)
		waitRunErr := make(chan error, 1)
		go func() {
			_, err := s.Wait(context.Background())
			waitErr <- err
		}()
		go func() {
			_, err := s.WaitRun(context.Background(), runID)
			waitRunErr <- err
		}()
		synctest.Wait()

		_, err := s.Hibernate(context.Background())
		if !errors.Is(err, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("Hibernate = %v, want ErrUnloadOutcomeUncertain", err)
		}
		if !errors.Is(err, writeErr) {
			t.Fatalf("Hibernate = %v, want the write failure %v", err, writeErr)
		}
		if !strings.Contains(err.Error(), "lifecycle classification boom") {
			t.Fatalf("Hibernate = %v, want the recovered classification panic", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after the classification panic = %v, want ErrSessionClosed", err)
		}
		if _, err := s.Send("again", core.Steer); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Send after the classification panic = %v, want ErrSessionClosed", err)
		}
		if state := s.HibernateState(); !hasBlocker(state, core.BlockerClosed) {
			t.Fatalf("state after the classification panic = %+v, want the closed blocker", state)
		}
		if got := awaitSignal(t, waitErr, "Wait"); !errors.Is(got, core.ErrSessionUnloaded) {
			t.Fatalf("Wait = %v, want ErrSessionUnloaded", got)
		}
		if got := awaitSignal(t, waitRunErr, "WaitRun"); !errors.Is(got, core.ErrSessionUnloaded) {
			t.Fatalf("WaitRun = %v, want ErrSessionUnloaded", got)
		}
		closedErr := s.WaitClosed(context.Background())
		if !errors.Is(closedErr, writeErr) || !errors.Is(closedErr, core.ErrUnloadOutcomeUncertain) {
			t.Fatalf("WaitClosed = %v, want the joined write failure and uncertain outcome", closedErr)
		}
		if !strings.Contains(closedErr.Error(), "lifecycle classification boom") {
			t.Fatalf("WaitClosed = %v, want the recovered classification panic", closedErr)
		}
		if got := closes.Load(); got != 1 {
			t.Fatalf("the attach closer ran %d times, want exactly once", got)
		}
	})
}

func TestHibernateLifecycleAppendPanicFailsClosed(t *testing.T) {
	var panicked atomic.Bool
	hooks := &session.LifecycleHooks{BeforeLifecycleSync: func() {
		if panicked.CompareAndSwap(false, true) {
			panic("post-write pre-sync boom")
		}
	}}
	var closes atomic.Int32
	attach := func(context.Context, *core.Attach) (func() error, error) {
		return func() error { closes.Add(1); return nil }, nil
	}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
	store, s := realStoreWaitingSession(t, tr, hooks, core.WithSessionAttach(attach))
	startWaitingRunForStore(t, s)
	_, err := s.Hibernate(context.Background())
	if err == nil || !errors.Is(err, core.ErrUnloadOutcomeUncertain) || !strings.Contains(err.Error(), "post-write pre-sync boom") {
		t.Fatalf("Hibernate = %v, want the recovered panic and ErrUnloadOutcomeUncertain", err)
	}
	if !panicked.Load() {
		t.Fatal("the post-write pre-sync hook did not run")
	}
	if got := sinkCount(store, "session.hibernated"); got != 1 {
		t.Fatalf("session.hibernated records = %d, want 1", got)
	}
	if got := sinkCount(store, "run.settled"); got != 0 {
		t.Fatalf("run.settled records = %d, want 0", got)
	}
	if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
		t.Fatalf("Prompt after the in-append panic = %v, want ErrSessionClosed", err)
	}
	if state := s.HibernateState(); !hasBlocker(state, core.BlockerClosed) {
		t.Fatalf("state after the in-append panic = %+v, want the closed blocker", state)
	}
	if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
		t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
	}
	closedErr := s.WaitClosed(context.Background())
	if !errors.Is(closedErr, core.ErrUnloadOutcomeUncertain) || !strings.Contains(closedErr.Error(), "post-write pre-sync boom") {
		t.Fatalf("WaitClosed = %v, want the recovered panic and uncertain outcome", closedErr)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("the attach closer ran %d times, want exactly once", got)
	}
	records, readErr := store.ReadRecords(context.Background())
	if readErr != nil {
		t.Fatalf("reading the stored records: %v", readErr)
	}
	if got := session.LifecycleOf(records); got != session.LifecycleHibernated {
		t.Fatalf("stored lifecycle = %s, want the hibernation record that landed", got)
	}
}

func TestPanickingFlushPreservesSuspension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		sink.setFlushPanic("flush boom")
		var attachCloses, transportCloses, toolCloses atomic.Int32
		tr := &closerTransport{Transport: scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}}), closes: &transportCloses}
		opts := waitingOptions(t, tr, sink, 10*time.Minute)
		opts.Tools["echo"] = &closerTool{echoTool: &echoTool{}, closes: &toolCloses}
		attach := func(context.Context, *core.Attach) (func() error, error) {
			return func() error { attachCloses.Add(1); return nil }, nil
		}
		s := newTestSession(t, opts, core.WithOpening("logged"), core.WithSessionAttach(attach))
		startWaitingRun(t, s)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		closed := make(chan error, 1)
		go func() { closed <- s.WaitClosed(ctx) }()
		_, err := s.Hibernate(context.Background())
		if err == nil || !strings.Contains(err.Error(), "flush boom") {
			t.Fatalf("Hibernate = %v, want the recovered flush panic", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
		if _, err := s.Wait(context.Background()); !errors.Is(err, core.ErrSessionUnloaded) {
			t.Fatalf("Wait = %v, want ErrSessionUnloaded", err)
		}
		if _, err := s.Prompt(context.Background(), "again"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("Prompt after the panicking flush = %v, want ErrSessionClosed", err)
		}
		if got := sink.flushCount(); got != 2 {
			t.Fatalf("flush calls = %d, want the append flush and the teardown flush", got)
		}
		if got := attachCloses.Load(); got != 1 {
			t.Fatalf("the attach closer ran %d times, want 1", got)
		}
		if got := transportCloses.Load(); got != 1 {
			t.Fatalf("the transport closer ran %d times, want 1", got)
		}
		if got := toolCloses.Load(); got != 1 {
			t.Fatalf("the tool closer ran %d times, want 1", got)
		}
		closedErr := awaitSignal(t, closed, "WaitClosed after the panicking flush")
		if closedErr == nil || !strings.Contains(closedErr.Error(), "flush boom") {
			t.Fatalf("WaitClosed = %v, want the recovered flush panic", closedErr)
		}
		if got := attachCloses.Load(); got != 1 {
			t.Fatalf("the attach closer ran %d times after WaitClosed, want 1", got)
		}
	})
}

func TestRecordClosedSerializesWithUnload(t *testing.T) {
	t.Run("tombstone registered before unload refuses hibernate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "session.closed" {
					once.Do(func() { close(entered) })
					<-release
				}
				return nil
			})
			s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening("logged"))
			closedDone := make(chan error, 1)
			go func() { closedDone <- s.RecordClosed(context.Background(), "kill") }()
			<-entered
			state, err := s.Hibernate(context.Background())
			if !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate = %v, want ErrNotHibernatable while the tombstone write is in flight", err)
			}
			if !hasBlocker(state, core.BlockerOutstandingWrite) {
				t.Fatalf("Hibernate blockers = %v, want outstanding_write", state.Blockers)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			close(release)
			if err := awaitSignal(t, closedDone, "RecordClosed"); err != nil {
				t.Fatalf("RecordClosed = %v, want nil", err)
			}
			if got := sink.count("session.closed"); got != 1 {
				t.Fatalf("session.closed records = %d, want 1", got)
			}
			recs := sink.lifecycleRecords()
			if len(recs) != 1 || recs[0].Meta().Record != "session.closed" {
				t.Fatalf("lifecycle records = %d, want only session.closed", len(recs))
			}
		})
	})

	t.Run("unload claim blocks the tombstone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			runID := startWaitingRun(t, s)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer s.SetHibernateHooks(&core.HibernateHooks{AfterHibernateWrite: func() {
				once.Do(func() { close(entered) })
				<-release
			}})()
			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			<-entered
			closedDone := make(chan error, 1)
			go func() { closedDone <- s.RecordClosed(context.Background(), "kill") }()
			synctest.Wait()
			select {
			case err := <-closedDone:
				t.Fatalf("RecordClosed returned %v while the unload claim stood", err)
			default:
			}
			if got := sink.count("session.closed"); got != 0 {
				t.Fatalf("session.closed records = %d while the unload claim stood, want 0", got)
			}
			close(release)
			if err := awaitSignal(t, hib, "Hibernate"); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}
			if err := awaitSignal(t, closedDone, "RecordClosed"); !errors.Is(err, core.ErrSessionClosed) {
				t.Fatalf("RecordClosed = %v, want ErrSessionClosed after the committed unload", err)
			}
			if got := sink.count("session.hibernated"); got != 1 {
				t.Fatalf("session.hibernated records = %d, want 1", got)
			}
			if got := sink.count("session.closed"); got != 0 {
				t.Fatalf("session.closed records = %d, want 0", got)
			}
			recs := sink.lifecycleRecords()
			if len(recs) != 1 || recs[0].Meta().Record != "session.hibernated" {
				t.Fatalf("lifecycle records = %d, want only session.hibernated", len(recs))
			}
			if _, err := s.WaitRun(context.Background(), runID); !errors.Is(err, core.ErrSessionUnloaded) {
				t.Fatalf("WaitRun = %v, want ErrSessionUnloaded", err)
			}
		})
	})

	t.Run("failed unload admits the waiting tombstone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			appendErr := errors.New("hibernate append refused")
			sink := newLifecycleSink()
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "session.hibernated" {
					return &session.LifecycleWriteError{Err: appendErr}
				}
				return nil
			})
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				once.Do(func() { close(entered) })
				<-release
			}})()
			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			<-entered
			closedDone := make(chan error, 1)
			go func() { closedDone <- s.RecordClosed(context.Background(), "kill") }()
			synctest.Wait()
			select {
			case err := <-closedDone:
				t.Fatalf("RecordClosed returned %v while the unload claim stood", err)
			default:
			}
			if got := sink.count("session.closed"); got != 0 {
				t.Fatalf("session.closed records = %d during the claim, want 0", got)
			}
			close(release)
			hibErr := awaitSignal(t, hib, "Hibernate")
			if !errors.Is(hibErr, appendErr) || errors.Is(hibErr, core.ErrUnloadOutcomeUncertain) {
				t.Fatalf("Hibernate = %v, want the classified pre-write failure", hibErr)
			}
			if err := awaitSignal(t, closedDone, "RecordClosed"); err != nil {
				t.Fatalf("RecordClosed = %v, want nil after the unload rolled back", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			if got := sink.count("session.closed"); got != 1 {
				t.Fatalf("session.closed records = %d, want 1", got)
			}
			recs := sink.lifecycleRecords()
			if len(recs) != 1 || recs[0].Meta().Record != "session.closed" {
				t.Fatalf("lifecycle records = %d, want only session.closed", len(recs))
			}
			if state := s.HibernateState(); !state.Eligible {
				t.Fatalf("after the rollback and tombstone blockers = %v, want eligible", state.Blockers)
			}
		})
	})
}

func TestRecordClosedPaths(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening("logged"))
		core.SetNowForTest(s, func() time.Time { return now })
		if err := s.RecordClosed(context.Background(), "kill"); err != nil {
			t.Fatalf("RecordClosed: %v", err)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		closed, ok := recs[0].(*core.SessionClosedRecord)
		if !ok || closed.Source != "kill" || closed.At != now.Format(time.RFC3339Nano) {
			t.Fatalf("record = %+v, want session.closed with source kill and at %s", recs[0], now.Format(time.RFC3339Nano))
		}
		if state := s.HibernateState(); !state.Eligible {
			t.Fatalf("RecordClosed changed the session state: blockers = %v", state.Blockers)
		}
	})

	t.Run("error", func(t *testing.T) {
		writeErr := errors.New("record closed refused")
		sink := newLifecycleSink()
		sink.setBefore(func(rec core.Record) error {
			if rec.Meta().Record == "session.closed" {
				return writeErr
			}
			return nil
		})
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening("logged"))
		if err := s.RecordClosed(context.Background(), "kill"); !errors.Is(err, writeErr) {
			t.Fatalf("RecordClosed = %v, want %v", err, writeErr)
		}
		if got := sink.count("session.closed"); got != 0 {
			t.Fatalf("session.closed records = %d, want 0", got)
		}
	})

	t.Run("fenced", func(t *testing.T) {
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink), core.WithOpening("logged"))
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := s.RecordClosed(context.Background(), "kill"); !errors.Is(err, core.ErrSessionClosed) {
			t.Fatalf("RecordClosed after Close = %v, want ErrSessionClosed", err)
		}
		if got := sink.count("session.closed"); got != 0 {
			t.Fatalf("session.closed records = %d, want 0", got)
		}
	})
}

// sinkCount counts the records of one name in a real store's open log.
func sinkCount(store *session.FileStore, name string) int {
	records, err := store.ReadRecords(context.Background())
	if err != nil {
		return -1
	}
	n := 0
	for _, rec := range records {
		if rec.Meta().Record == name {
			n++
		}
	}
	return n
}

func TestHibernateStateChangeNotifiesBlockerClear(t *testing.T) {
	t.Run("job clear", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tool := pootest.NewJobTool("job", core.BackgroundAllowed)
			tool.SetResult("job done")
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{jobCall("work", true)}},
				{text: "waiting"},
				{text: "handled result"},
			})
			sink := newLifecycleSink()
			s := newTestSession(t, jobOptions(t, tr, tool, sink), core.WithOpening("logged"))
			changed := s.HibernateStateChanged()
			if _, err := s.Prompt(context.Background(), "start"); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			awaitSignal(t, tool.Started(), "the job to start")
			synctest.Wait()
			if !hasBlocker(s.HibernateState(), core.BlockerJobRunning) {
				t.Fatal("the running job does not block hibernation")
			}
			tool.Release()
			for {
				awaitSignal(t, changed, "the blockers to clear")
				if s.HibernateState().Eligible {
					break
				}
			}
		})
	})
}

// TestHibernateKeepsFinalizationTailVisible covers the ordinary
// finalization tail: after the run's end is committed, unload stays blocked
// until both preregistered waiters are delivered and the actual driver has
// exited, even when a new prompt installs the next run. Waiting callers get
// the genuine settled result, not the unloaded error.
func TestHibernateKeepsFinalizationTailVisible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		tr := newStallingTransport()
		var attachCloses atomic.Int32
		attach := func(context.Context, *core.Attach) (func() error, error) {
			return func() error { attachCloses.Add(1); return nil }, nil
		}
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink),
			core.WithOpening("logged"), core.WithSessionAttach(attach))

		seamEntered, seamRelease := make(chan struct{}), make(chan struct{})
		var seamReleaseOnce sync.Once
		releaseSeam := func() { seamReleaseOnce.Do(func() { close(seamRelease) }) }
		defer releaseSeam()
		var seamCalls atomic.Int32
		defer core.SetSettleSeam(s, func() {
			if seamCalls.Add(1) == 1 {
				close(seamEntered)
				<-seamRelease
			}
		})()

		driverEntered, driverRelease := make(chan struct{}), make(chan struct{})
		var driverCalls atomic.Int32
		var driverReleaseOnce sync.Once
		releaseDriver := func() { driverReleaseOnce.Do(func() { close(driverRelease) }) }
		defer releaseDriver()
		defer s.SetHibernateHooks(&core.HibernateHooks{BeforeDriverDone: func() {
			if driverCalls.Add(1) == 1 {
				close(driverEntered)
				<-driverRelease
			}
		}})()

		runID, err := s.Prompt(context.Background(), "do the thing")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		awaitSignal(t, tr.streaming, "the first stream")

		type waitResult struct {
			result core.Result
			err    error
		}
		waitOut := make(chan waitResult, 1)
		go func() {
			result, err := s.Wait(context.Background())
			waitOut <- waitResult{result: result, err: err}
		}()
		runOut := make(chan waitResult, 1)
		go func() {
			result, err := s.WaitRun(context.Background(), runID)
			runOut <- waitResult{result: result, err: err}
		}()
		synctest.Wait()

		cancelled := make(chan struct{})
		go func() {
			defer close(cancelled)
			s.Cancel("probe")
		}()
		awaitSignal(t, seamEntered, "the committed finalization seam")
		awaitSignal(t, driverEntered, "the first driver's exit barrier")

		state := s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerRunSettling) {
			t.Fatalf("HibernateState at the seam = %+v, want run_settling", state)
		}
		if got, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			releaseSeam()
			releaseDriver()
			t.Fatalf("Hibernate at the seam = %v, want ErrNotHibernatable", err)
		} else if !hasBlocker(got, core.BlockerRunSettling) {
			releaseSeam()
			releaseDriver()
			t.Fatalf("Hibernate blockers at the seam = %v, want run_settling", got.Blockers)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			releaseSeam()
			releaseDriver()
			t.Fatalf("session.hibernated records at the seam = %d, want 0", got)
		}
		if got := attachCloses.Load(); got != 0 {
			releaseSeam()
			releaseDriver()
			t.Fatalf("the attach closer ran %d times at the seam, want 0", got)
		}
		select {
		case out := <-waitOut:
			releaseSeam()
			releaseDriver()
			t.Fatalf("Wait returned %+v at the seam, want the genuine settled result later", out)
		case <-runOut:
			releaseSeam()
			releaseDriver()
			t.Fatal("WaitRun returned at the seam, want the genuine settled result later")
		default:
		}

		// A prompt on run.settled is accepted while the old tail is still
		// in flight.
		nextID, err := s.Prompt(context.Background(), "the next one")
		if err != nil {
			releaseSeam()
			releaseDriver()
			t.Fatalf("Prompt while the old tail was in flight = %v, want accepted", err)
		}
		if nextID == "" || nextID == runID {
			releaseSeam()
			releaseDriver()
			t.Fatalf("next run id = %q, want a new run id distinct from %q", nextID, runID)
		}
		if _, err := s.WaitRun(context.Background(), nextID); err != nil {
			releaseSeam()
			releaseDriver()
			t.Fatalf("WaitRun for the next run: %v", err)
		}
		if got := s.HibernateState(); got.Eligible || !hasBlocker(got, core.BlockerRunSettling) {
			releaseSeam()
			releaseDriver()
			t.Fatalf("HibernateState with the old driver held = %+v, want run_settling", got)
		}

		releaseSeam()
		first := awaitSignal(t, waitOut, "Wait for the cancelled run")
		if first.err != nil {
			t.Fatalf("Wait after the seam = %v, want the genuine settled result", first.err)
		}
		if first.result.Reason != core.ReasonCancelled {
			t.Fatalf("Wait reason = %q, want cancelled", first.result.Reason)
		}
		runFirst := awaitSignal(t, runOut, "WaitRun for the cancelled run")
		if runFirst.err != nil {
			t.Fatalf("WaitRun after the seam = %v, want the genuine settled result", runFirst.err)
		}
		if runFirst.result.Reason != core.ReasonCancelled {
			t.Fatalf("WaitRun reason = %q, want cancelled", runFirst.result.Reason)
		}
		awaitSignal(t, cancelled, "the cancel call")

		// Waiters are delivered and the next run has settled, but the actual
		// driver has not exited yet: unload must still refuse.
		state = s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerRunSettling) {
			t.Fatalf("HibernateState with only the old driver tail left = %+v, want run_settling", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			releaseDriver()
			t.Fatalf("Hibernate with only the old driver tail left = %v, want ErrNotHibernatable", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			releaseDriver()
			t.Fatalf("session.hibernated records before the driver exited = %d, want 0", got)
		}

		releaseDriver()
		state = awaitEligible(t, s)
		if !state.Eligible || state.Blockers != nil {
			t.Fatalf("HibernateState after the driver exited = %+v, want eligible", state)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate after the tail finished: %v", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
		if got := attachCloses.Load(); got != 1 {
			t.Fatalf("the attach closer ran %d times, want exactly once", got)
		}
		if err := s.WaitClosed(context.Background()); err != nil {
			t.Fatalf("WaitClosed: %v", err)
		}
	})
}

// leaseLifecycleSink is a lifecycle sink whose ownership is a lease: the
// watcher channel reports loss, and a lifecycle write after the loss is
// refused as the lease-fenced store refuses it.
type leaseLifecycleSink struct {
	*lifecycleSink
	lost chan struct{}
}

// LeaseLost returns the lease's loss channel.
func (s *leaseLifecycleSink) LeaseLost() <-chan struct{} { return s.lost }

// AppendLifecycle appends a lifecycle record unless the lease was lost.
func (s *leaseLifecycleSink) AppendLifecycle(ctx context.Context, rec core.Record) error {
	select {
	case <-s.lost:
		return &session.LifecycleWriteError{Err: session.ErrLeaseLost}
	default:
	}
	return s.lifecycleSink.AppendLifecycle(ctx, rec)
}

// TestUnloadArbitratesWithLeaseLoss covers the unload-versus-lease-loss
// barrier: lease loss before the unload claim refuses hibernation, and lease
// loss while an unload claim stands fences the lifecycle write and forces
// teardown without committing session.hibernated or settling the run.
func TestUnloadArbitratesWithLeaseLoss(t *testing.T) {
	t.Run("lease loss before the unload refuses hibernation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := &leaseLifecycleSink{lifecycleSink: newLifecycleSink(), lost: make(chan struct{})}
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			startWaitingRun(t, s)
			close(sink.lost)
			synctest.Wait()
			if !s.Broken() {
				t.Fatal("the lease loss did not break the session")
			}
			state := s.HibernateState()
			if state.Eligible || !hasBlocker(state, core.BlockerBroken) {
				t.Fatalf("HibernateState after the lease loss = %+v, want the broken blocker", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrSessionBroken) {
				t.Fatalf("Hibernate after the lease loss = %v, want ErrSessionBroken", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
		})
	})

	t.Run("lease loss while the unload claim stands forces teardown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := &leaseLifecycleSink{lifecycleSink: newLifecycleSink(), lost: make(chan struct{})}
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
			s := newTestSession(t, waitingOptions(t, tr, sink, 10*time.Minute), core.WithOpening("logged"))
			runID := startWaitingRun(t, s)

			type waitResult struct {
				result core.Result
				err    error
			}
			waitOut := make(chan waitResult, 1)
			go func() {
				result, err := s.Wait(context.Background())
				waitOut <- waitResult{result: result, err: err}
			}()
			runOut := make(chan waitResult, 1)
			go func() {
				result, err := s.WaitRun(context.Background(), runID)
				runOut <- waitResult{result: result, err: err}
			}()
			synctest.Wait()

			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseHook()
			defer s.SetHibernateHooks(&core.HibernateHooks{BeforeHibernateWrite: func() {
				close(entered)
				<-release
			}})()

			hib := make(chan error, 1)
			go func() {
				_, err := s.Hibernate(context.Background())
				hib <- err
			}()
			awaitSignal(t, entered, "the unload claim before its write")

			close(sink.lost)
			synctest.Wait()
			if !s.Broken() {
				releaseHook()
				t.Fatal("the lease loss did not break the session during the unload claim")
			}
			if got := sink.count("run.settled"); got != 0 {
				releaseHook()
				t.Fatalf("run.settled records while the claim stands = %d, want 0", got)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				releaseHook()
				t.Fatalf("session.hibernated records while the claim stands = %d, want 0", got)
			}
			select {
			case err := <-hib:
				releaseHook()
				t.Fatalf("Hibernate returned %v before the claim's write ran", err)
			default:
			}

			releaseHook()
			err := awaitSignal(t, hib, "Hibernate after the lease loss")
			if !errors.Is(err, session.ErrLeaseLost) {
				t.Fatalf("Hibernate after the lease loss = %v, want the lease-lost store error", err)
			}
			if errors.Is(err, core.ErrUnloadOutcomeUncertain) {
				t.Fatalf("Hibernate after the lease loss = %v, want a proven noncommitment", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			if got := sink.count("run.settled"); got != 0 {
				t.Fatalf("run.settled records = %d, want 0", got)
			}
			if out := awaitSignal(t, waitOut, "Wait after the lease loss"); !errors.Is(out.err, core.ErrSessionUnloaded) {
				t.Fatalf("Wait after the lease loss = %v, want ErrSessionUnloaded", out.err)
			}
			if out := awaitSignal(t, runOut, "WaitRun after the lease loss"); !errors.Is(out.err, core.ErrSessionUnloaded) {
				t.Fatalf("WaitRun after the lease loss = %v, want ErrSessionUnloaded", out.err)
			}
			if closedErr := s.WaitClosed(context.Background()); !errors.Is(closedErr, session.ErrLeaseLost) {
				t.Fatalf("WaitClosed after the lease loss = %v, want the lease-lost store error", closedErr)
			}
		})
	})
}

// hibernateAdHocRunner is an ad-hoc feed runner the test drives with its
// own line channel, so a feed input arrives on the test's schedule.
type hibernateAdHocRunner struct {
	started chan struct{}
	lines   chan string
}

func (r *hibernateAdHocRunner) runner(string, []string, *string) core.FeedRunner {
	return func(ctx context.Context, io core.FeedIO) error {
		if r.started != nil {
			select {
			case r.started <- struct{}{}:
			default:
			}
		}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case line, ok := <-r.lines:
				if !ok {
					return nil
				}
				if err := io.Emit("", line, nil, nil); err != nil {
					return err
				}
			}
		}
	}
}

// adHocHibernateOptions builds a logged session with an agent-supplied feed
// runner whose lines the test feeds.
func adHocHibernateOptions(t *testing.T, tr core.ChatTransport, sink core.RecordSink, runner *hibernateAdHocRunner, adHoc core.AdHocFeedOptions) core.Options {
	t.Helper()
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools[core.ScriptEngineBash] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, core.ScriptEngineBash)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	adHoc.Enabled = true
	adHoc.Runner = runner.runner
	opts.AdHoc = adHoc
	return opts
}

// subscribeAdHocForTest subscribes an agent-supplied feed through the feeds
// tool, the way the model does.
func subscribeAdHocForTest(t *testing.T, s *core.Session, args string) core.ToolResult {
	t.Helper()
	tool := s.FeedsToolForTest()
	prepared, err := tool.Prepare(json.RawMessage(args), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare %s: %v", args, err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{SessionID: "s1", RunID: "r1"})
	if err != nil {
		t.Fatalf("subscribe ad-hoc feed: %v", err)
	}
	if res.IsError {
		t.Fatalf("subscribe ad-hoc feed = %+v, want success", res)
	}
	return res
}

// awaitHibernateState waits on the session's blocker notification until the
// sampled state satisfies ok.
func awaitHibernateState(t *testing.T, s *core.Session, ok func(core.HibernationState) bool) core.HibernationState {
	t.Helper()
	changed := s.HibernateStateChanged()
	for {
		state := s.HibernateState()
		if ok(state) {
			return state
		}
		awaitSignal(t, changed, "the hibernation state to settle")
	}
}

// onlyBlockerPrefix reports that every blocker in the state names the
// prefix (or that there are none).
func onlyBlockerPrefix(state core.HibernationState, prefix string) bool {
	for _, b := range state.Blockers {
		if b != prefix && !strings.HasPrefix(b, prefix+":") {
			return false
		}
	}
	return true
}

// sinkHasMessage reports that the model read one message containing substr.
func sinkHasMessage(sink *recordingSink, substr string) bool {
	for _, m := range sink.messages() {
		for _, block := range m.Content {
			if strings.Contains(block.Text, substr) {
				return true
			}
		}
	}
	return false
}

// TestHibernateBlocksUnsubscribeInFlight covers the subscription-mutation
// eligibility rule: while an unsubscribe record is in flight, hibernation is
// refused. It includes two concurrent cancellers. Only the first writes the
// record; the second marks the instance cancelled while the first write is
// still in flight.
func TestHibernateBlocksUnsubscribeInFlight(t *testing.T) {
	t.Run("unsubscribe write in flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sink := newLifecycleSink()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "feed.unsubscribed" {
					once.Do(func() { close(entered) })
					<-release
				}
				return nil
			})
			s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
				core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
			origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
			if err != nil || !started {
				t.Fatalf("SubscribeFeed = %v, %v", started, err)
			}
			clock.awaitWait(t)
			awaitEligible(t, s)
			cancelled := make(chan error, 1)
			go func() { cancelled <- s.CancelJob(origin) }()
			awaitSignal(t, entered, "the unsubscribe write")
			state := s.HibernateState()
			if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) {
				close(release)
				t.Fatalf("state while the unsubscribe is in flight = %+v, want mutable_subscription", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				close(release)
				t.Fatalf("Hibernate while the unsubscribe is in flight = %v, want ErrNotHibernatable", err)
			}
			close(release)
			if err := awaitSignal(t, cancelled, "the cancellation"); err != nil {
				t.Fatalf("CancelJob: %v", err)
			}
			awaitEligible(t, s)
		})
	})

	t.Run("duplicate cancellation keeps the unsubscribe blocker", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sink := newLifecycleSink()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "feed.unsubscribed" {
					once.Do(func() { close(entered) })
					<-release
				}
				return nil
			})
			s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
				core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
			origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
			if err != nil || !started {
				t.Fatalf("SubscribeFeed = %v, %v", started, err)
			}
			clock.awaitWait(t)
			awaitEligible(t, s)
			first := make(chan error, 1)
			go func() { first <- s.CancelJob(origin) }()
			awaitSignal(t, entered, "the unsubscribe write")
			second := make(chan error, 1)
			go func() { second <- s.CancelJob(origin) }()
			if err := awaitSignal(t, second, "the duplicate cancellation"); err != nil {
				close(release)
				t.Fatalf("duplicate CancelJob: %v", err)
			}
			state := s.HibernateState()
			if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) {
				close(release)
				t.Fatalf("state after the duplicate cancellation with the unsubscribe in flight = %+v, want mutable_subscription", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				close(release)
				t.Fatalf("Hibernate after the duplicate cancellation = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				close(release)
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			close(release)
			if err := awaitSignal(t, first, "the first cancellation"); err != nil && !errors.Is(err, core.ErrUnknownJob) {
				t.Fatalf("first CancelJob: %v", err)
			}
			if got := sink.count("feed.unsubscribed"); got != 1 {
				t.Fatalf("feed.unsubscribed records = %d, want 1", got)
			}
			awaitEligible(t, s)
		})
	})
}

// TestHibernateBlocksAdHocFeedStates covers the ad-hoc eligibility rule:
// any ad-hoc feed instance blocks hibernation. That includes a running
// instance, one that has ended with its terminal work not yet noticed, and
// one stopped by the session's delivery budget.
func TestHibernateBlocksAdHocFeedStates(t *testing.T) {
	t.Run("running ad-hoc feed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := &hibernateAdHocRunner{started: make(chan struct{}, 1)}
			sink := newLifecycleSink()
			opts := adHocHibernateOptions(t, scripted([]fakeResponse{{text: "handled"}}), sink, runner, core.AdHocFeedOptions{})
			s := newTestSession(t, opts, core.WithOpening("logged"))
			subscribeAdHocForTest(t, s, `{"action":"subscribe","command":"watch"}`)
			awaitSignal(t, runner.started, "the ad-hoc command to start")
			state := s.HibernateState()
			if state.Eligible || !hasBlockerPrefix(state, core.BlockerAdHocFeed) {
				t.Fatalf("state with a running ad-hoc feed = %+v, want ad_hoc_feed", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate with a running ad-hoc feed = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			s.Close()
		})
	})

	t.Run("ended ad-hoc feed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := &hibernateAdHocRunner{started: make(chan struct{}, 1), lines: make(chan string, 1)}
			sink := newLifecycleSink()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			sink.setBefore(func(rec core.Record) error {
				if rec.Meta().Record == "feed.ended" {
					once.Do(func() { close(entered) })
					<-release
				}
				return nil
			})
			opts := adHocHibernateOptions(t, scripted([]fakeResponse{{text: "handled"}}), sink, runner, core.AdHocFeedOptions{})
			s := newTestSession(t, opts, core.WithOpening("logged"))
			subscribeAdHocForTest(t, s, `{"action":"subscribe","command":"watch","once":true}`)
			awaitSignal(t, runner.started, "the ad-hoc command to start")
			runner.lines <- `event`
			awaitSignal(t, entered, "the ad-hoc feed's end record")
			// The instance has ended and its end record is in flight. The
			// ad-hoc instance blocks hibernation before the record lands
			// and its input is noticed.
			state := s.HibernateState()
			if state.Eligible || !hasBlockerPrefix(state, core.BlockerAdHocFeed) {
				close(release)
				t.Fatalf("state at the ad-hoc end record = %+v, want ad_hoc_feed", state)
			}
			close(release)
			waitForSink(t, sink.recordingSink, "the ad-hoc input and its run to settle", func() bool {
				return sink.count("feed.ended") >= 1 && sink.count("run.settled") >= 1
			})
			state = awaitHibernateState(t, s, func(st core.HibernationState) bool {
				return onlyBlockerPrefix(st, core.BlockerAdHocFeed)
			})
			if state.Eligible || !hasBlockerPrefix(state, core.BlockerAdHocFeed) {
				t.Fatalf("state after the ad-hoc feed ended = %+v, want ad_hoc_feed", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate after the ad-hoc feed ended = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			s.Close()
		})
	})

	t.Run("budget-stopped ad-hoc feed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := &hibernateAdHocRunner{started: make(chan struct{}, 1), lines: make(chan string, 2)}
			sink := newLifecycleSink()
			opts := adHocHibernateOptions(t, scripted([]fakeResponse{{text: "handled"}}), sink, runner,
				core.AdHocFeedOptions{MaxDeliveries: 1, MaxWakes: 100})
			s := newTestSession(t, opts, core.WithOpening("logged"))
			subscribeAdHocForTest(t, s, `{"action":"subscribe","command":"watch"}`)
			awaitSignal(t, runner.started, "the ad-hoc command to start")
			runner.lines <- `one`
			runner.lines <- `two`
			waitForSink(t, sink.recordingSink, "the budget cutoff and its notice to settle", func() bool {
				return sink.count("feed.ended") >= 1 && sinkHasMessage(sink.recordingSink, "delivery budget")
			})
			state := awaitHibernateState(t, s, func(st core.HibernationState) bool {
				return onlyBlockerPrefix(st, core.BlockerAdHocFeed)
			})
			if state.Eligible || !hasBlockerPrefix(state, core.BlockerAdHocFeed) {
				t.Fatalf("state after the ad-hoc budget stop = %+v, want ad_hoc_feed", state)
			}
			if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
				t.Fatalf("Hibernate after the ad-hoc budget stop = %v, want ErrNotHibernatable", err)
			}
			if got := sink.count("session.hibernated"); got != 0 {
				t.Fatalf("session.hibernated records = %d, want 0", got)
			}
			s.Close()
		})
	})
}

// TestHibernateBlocksReSubscribeWhileUnsubscribeOutstanding covers the
// duplicate-cancellation and re-subscription race. A second cancellation
// stops the supervisor while the first cancellation's unsubscribe is still
// unregistered. A re-subscription in that interval must wait for the
// unsubscribe instead of clearing its marker and taking over the instance.
// The re-arm follows the unsubscribe on the log and keeps the replacement
// alive through the older cancellation's tail. The eligible session's timer
// wake agrees with what hibernation commits.
func TestHibernateBlocksReSubscribeWhileUnsubscribeOutstanding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
		origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
		if err != nil || !started {
			t.Fatalf("SubscribeFeed = %v, %v", started, err)
		}
		if wait := clock.awaitWait(t); wait != 5*time.Minute {
			t.Fatalf("timer waits %s, want 5m", wait)
		}
		awaitEligible(t, s)

		entered, release := make(chan struct{}), make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseHook()
		defer core.SetFeedUnsubscribeSeam(s, func() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		})()

		first := make(chan error, 1)
		go func() { first <- s.CancelJob(origin) }()
		awaitSignal(t, entered, "the cancellation before its write is registered")
		state := s.HibernateState()
		if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) || hasBlocker(state, core.BlockerOutstandingWrite) {
			t.Fatalf("state before the unsubscribe write is registered = %+v, want mutable_subscription without outstanding_write", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate before the unsubscribe write is registered = %v, want ErrNotHibernatable", err)
		}

		second := make(chan error, 1)
		go func() { second <- s.CancelJob(origin) }()
		if err := awaitSignal(t, second, "the duplicate cancellation"); err != nil {
			t.Fatalf("duplicate CancelJob: %v", err)
		}
		synctest.Wait()
		state = s.HibernateState()
		if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) {
			t.Fatalf("state after the duplicate cancellation = %+v, want mutable_subscription", state)
		}

		type subscribeResult struct {
			started bool
			err     error
		}
		resub := make(chan subscribeResult, 1)
		go func() {
			_, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
			resub <- subscribeResult{started: started, err: err}
		}()
		synctest.Wait()
		select {
		case res := <-resub:
			t.Fatalf("SubscribeFeed returned (%v, %v) while the unsubscribe was outstanding", res.started, res.err)
		default:
		}
		if got := sink.count("feed.subscribed"); got != 1 {
			t.Fatalf("feed.subscribed records = %d while the unsubscribe is outstanding, want 1", got)
		}
		state = s.HibernateState()
		if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) {
			t.Fatalf("state while the re-subscription waits = %+v, want mutable_subscription", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate while the re-subscription waits = %v, want ErrNotHibernatable", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}

		releaseHook()
		if err := awaitSignal(t, first, "the first cancellation"); err != nil && !errors.Is(err, core.ErrUnknownJob) {
			t.Fatalf("first CancelJob: %v", err)
		}
		res := awaitSignal(t, resub, "the re-subscription")
		if res.err != nil || !res.started {
			t.Fatalf("SubscribeFeed = %v, %v, want started", res.started, res.err)
		}
		if wait := clock.awaitWait(t); wait != 5*time.Minute {
			t.Fatalf("re-armed timer waits %s, want 5m", wait)
		}
		state = awaitEligible(t, s)
		wantAt := clock.Now().Add(5 * time.Minute).Format(time.RFC3339Nano)
		if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindTimer || state.Wakes[0].At != wantAt {
			t.Fatalf("wakes after the re-arm = %+v, want one timer at %s", state.Wakes, wantAt)
		}

		names := sink.Names()
		subscribed, unsubscribed, secondSubscribed := 0, -1, -1
		for i, name := range names {
			switch name {
			case "feed.subscribed":
				subscribed++
				if subscribed == 2 {
					secondSubscribed = i
				}
			case "feed.unsubscribed":
				if unsubscribed < 0 {
					unsubscribed = i
				}
			}
		}
		if subscribed != 2 || unsubscribed < 0 || secondSubscribed < 0 || unsubscribed > secondSubscribed {
			t.Fatalf("records = %v, want feed.unsubscribed before the re-arm's feed.subscribed", names)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate after the re-arm: %v", err)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
		if !ok || !slices.Equal(hibernated.Wakes, state.Wakes) {
			t.Fatalf("hibernated record = %+v, want the committed timer wake %+v", recs[0], state.Wakes)
		}
	})
}

// TestHibernateEligibleAfterNaturalFeedExitDuringUnsubscribe covers a
// configured feed that exits normally while its unsubscribe is being
// written. The completed unsubscribe retires its marker on the stopped
// instance, so the idle session becomes eligible once the write lands.
func TestHibernateEligibleAfterNaturalFeedExitDuringUnsubscribe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newLifecycleSink()
		started := make(chan struct{})
		finish := make(chan struct{})
		var startedOnce sync.Once
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"),
			core.WithFeeds(core.FeedSpec{
				Name: "probe",
				Run: func(ctx context.Context, io core.FeedIO) error {
					startedOnce.Do(func() { close(started) })
					select {
					case <-finish:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			}))
		waitForSink(t, sink.recordingSink, "the configured feed to start", func() bool {
			return sink.count("feed.started") >= 1
		})
		awaitSignal(t, started, "the configured feed's runner")

		entered, release := make(chan struct{}), make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseHook()
		sink.setBefore(func(rec core.Record) error {
			if rec.Meta().Record == "feed.unsubscribed" {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			return nil
		})

		cancelled := make(chan error, 1)
		go func() { cancelled <- s.CancelJob("feed:probe") }()
		awaitSignal(t, entered, "the unsubscribe write")

		var finishOnce sync.Once
		finishOnce.Do(func() { close(finish) })
		waitForSink(t, sink.recordingSink, "the naturally ended feed's record", func() bool {
			return sink.count("feed.ended") >= 1
		})
		synctest.Wait()
		state := s.HibernateState()
		if state.Eligible || !hasBlockerPrefix(state, core.BlockerMutableSubscription) {
			t.Fatalf("state while the stopped feed's unsubscribe is in flight = %+v, want mutable_subscription", state)
		}

		releaseHook()
		if err := awaitSignal(t, cancelled, "the cancellation"); err != nil && !errors.Is(err, core.ErrUnknownJob) {
			t.Fatalf("CancelJob: %v, want nil or ErrUnknownJob", err)
		}
		synctest.Wait()
		state = s.HibernateState()
		if !state.Eligible || len(state.Blockers) != 0 {
			t.Fatalf("state after the natural exit and completed unsubscribe = %+v, want eligible", state)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate after the natural exit: %v", err)
		}
		if got := sink.count("session.hibernated"); got != 1 {
			t.Fatalf("session.hibernated records = %d, want 1", got)
		}
	})
}

// TestHibernateBlocksHeldWaitingContinuationWithLiveRun covers a held clean
// waiting continuation beside a new prompted run that reaches a timed wait.
// Both are waiting runs, and hibernation cannot preserve both as one
// waiting state: the session refuses with pending_run and writes no
// lifecycle record.
func TestHibernateBlocksHeldWaitingContinuationWithLiveRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sink := newLifecycleSink()
		tr := scripted([]fakeResponse{{calls: []core.ToolCall{pauseCall()}}, {text: "awake"}})
		opts := restoreOptions(t, tr, sink)
		opts.SessionID = "s1"
		opts.Tools["pause"] = renamedYieldTool{timeout: 10 * time.Minute}
		opts.ToolOrder = append(opts.ToolOrder, "pause")
		plan := &core.ContinuationPlan{
			SessionID:    "s1",
			RunID:        "r1",
			Turn:         1,
			Phase:        core.StateWaiting,
			WaitDeadline: now.Add(30 * time.Minute),
			WaitDuration: "30m0s",
		}
		s, _, err := core.Restore(opts, []core.Record{header("s1")}, core.WithContinuation(plan))
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		core.SetNowForTest(s, func() time.Time { return now })
		held := s.HibernateState()
		if !held.Eligible || len(held.Wakes) != 1 || held.Wakes[0].Kind != core.WakeKindWait ||
			held.Wakes[0].At != plan.WaitDeadline.Format(time.RFC3339Nano) {
			t.Fatalf("state with only the held continuation = %+v, want eligible with the plan's wait", held)
		}
		if _, err := s.Prompt(context.Background(), "second"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		synctest.Wait()
		if s.State() != core.StateWaiting {
			t.Fatalf("state = %s, want waiting", s.State())
		}
		state := s.HibernateState()
		if state.Eligible || !hasBlocker(state, core.BlockerPendingRun) {
			t.Fatalf("state with the held continuation and a live waiting run = %+v, want pending_run", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate with the held continuation and a live waiting run = %v, want ErrNotHibernatable", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}
		if recs := sink.lifecycleRecords(); len(recs) != 0 {
			t.Fatalf("lifecycle records = %+v, want none", recs)
		}
	})
}

// TestHibernateRestoreDoesNotResurrectUnsubscribedTimer covers a held
// continuation's subscription snapshot applied after an explicit
// cancellation already wrote feed.unsubscribed. The older snapshot must not
// re-arm the unsubscribed timer, and a still-subscribed timer must restore.
func TestHibernateRestoreDoesNotResurrectUnsubscribedTimer(t *testing.T) {
	const schedule = "5m"
	const instance = "timer[schedule=5m]"
	subscriptions := []core.PendingSubscription{{
		Feed:     core.TimerFeedName,
		Instance: instance,
		Scope:    "schedule=" + schedule,
		Origin:   core.FeedOrigin(instance),
	}}

	t.Run("unsubscribe after continuation capture wins", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{text: "intervening"}, {text: "resumed"}})
			opts := restoreOptions(t, tr, sink)
			opts.SessionID = "s1"
			plan := &core.ContinuationPlan{
				SessionID:     "s1",
				RunID:         "r1",
				Turn:          1,
				Phase:         core.StateRequesting,
				Subscriptions: subscriptions,
			}
			s, _, err := core.Restore(opts, []core.Record{header("s1")},
				core.WithContinuation(plan), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			defer s.Close()

			intervening, err := s.Prompt(context.Background(), "intervening")
			if err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			if _, err := s.WaitRun(context.Background(), intervening); err != nil {
				t.Fatalf("WaitRun intervening: %v", err)
			}
			origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": schedule})
			if err != nil || !started {
				t.Fatalf("SubscribeFeed = %v, %v", started, err)
			}
			if want := string(core.FeedOrigin(instance)); origin != want {
				t.Fatalf("origin = %q, want %q", origin, want)
			}
			if wait := clock.awaitWait(t); wait != 5*time.Minute {
				t.Fatalf("timer waits %s, want 5m", wait)
			}

			entered, release := make(chan struct{}), make(chan struct{})
			var enteredOnce, releaseOnce sync.Once
			releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseHook()
			defer core.SetFeedUnsubscribeSeam(s, func() {
				enteredOnce.Do(func() { close(entered) })
				<-release
			})()

			first := make(chan error, 1)
			go func() { first <- s.CancelJob(origin) }()
			awaitSignal(t, entered, "the unsubscribe decision")
			second := make(chan error, 1)
			go func() { second <- s.CancelJob(origin) }()
			if err := awaitSignal(t, second, "the duplicate cancellation"); err != nil {
				t.Fatalf("duplicate CancelJob: %v", err)
			}
			synctest.Wait()
			releaseHook()
			if err := awaitSignal(t, first, "the first cancellation"); err != nil && !errors.Is(err, core.ErrUnknownJob) {
				t.Fatalf("first CancelJob: %v", err)
			}
			waitForSink(t, sink.recordingSink, "the cancelled timer's unsubscribe and end", func() bool {
				return sink.count("feed.unsubscribed") == 1 && sink.count("feed.ended") == 1
			})
			synctest.Wait()

			if _, err := s.ResumeRun(context.Background()); err != nil {
				t.Fatalf("ResumeRun: %v", err)
			}
			if _, err := s.WaitRun(context.Background(), "r1"); err != nil {
				t.Fatalf("WaitRun resumed: %v", err)
			}
			synctest.Wait()
			select {
			case wait := <-clock.waits:
				t.Fatalf("the restored timer armed a %s wait after its unsubscribe", wait)
			default:
			}
			if got := sink.count("feed.started"); got != 1 {
				t.Fatalf("feed.started records = %d, want 1 with no restored supervisor", got)
			}
			if got := sink.count("feed.subscribed"); got != 1 {
				t.Fatalf("feed.subscribed records = %d, want 1", got)
			}
			state := awaitEligible(t, s)
			if len(state.Wakes) != 0 {
				t.Fatalf("wakes after the resumed run = %+v, want none for the unsubscribed timer", state.Wakes)
			}
			if _, err := s.Hibernate(context.Background()); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}
			recs := sink.lifecycleRecords()
			if len(recs) != 1 {
				t.Fatalf("lifecycle records = %d, want 1", len(recs))
			}
			hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
			if !ok || len(hibernated.Wakes) != 0 {
				t.Fatalf("hibernated record = %+v, want no wakes", recs[0])
			}
		})
	})

	t.Run("clean restore of still-subscribed timer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newHibernateTimerClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sink := newLifecycleSink()
			tr := scripted([]fakeResponse{{text: "resumed"}})
			opts := restoreOptions(t, tr, sink)
			opts.SessionID = "s1"
			plan := &core.ContinuationPlan{
				SessionID:     "s1",
				RunID:         "r1",
				Turn:          1,
				Phase:         core.StateRequesting,
				Subscriptions: subscriptions,
			}
			s, _, err := core.Restore(opts, []core.Record{header("s1")},
				core.WithContinuation(plan), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			defer s.Close()

			if _, err := s.ResumeRun(context.Background()); err != nil {
				t.Fatalf("ResumeRun: %v", err)
			}
			if _, err := s.WaitRun(context.Background(), "r1"); err != nil {
				t.Fatalf("WaitRun resumed: %v", err)
			}
			synctest.Wait()
			if wait := clock.awaitWait(t); wait != 5*time.Minute {
				t.Fatalf("restored timer waits %s, want 5m", wait)
			}
			if got := sink.count("feed.subscribed"); got != 0 {
				t.Fatalf("feed.subscribed records = %d, want none from a restore", got)
			}
			if got := sink.count("feed.started"); got != 1 {
				t.Fatalf("feed.started records = %d, want 1", got)
			}
			state := awaitEligible(t, s)
			wantAt := clock.Now().Add(5 * time.Minute).Format(time.RFC3339Nano)
			if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindTimer ||
				state.Wakes[0].At != wantAt || state.Wakes[0].Instance != instance || state.Wakes[0].Schedule != schedule {
				t.Fatalf("restored wakes = %+v, want one timer at %s", state.Wakes, wantAt)
			}
			if _, err := s.Hibernate(context.Background()); err != nil {
				t.Fatalf("Hibernate: %v", err)
			}
			recs := sink.lifecycleRecords()
			if len(recs) != 1 {
				t.Fatalf("lifecycle records = %d, want 1", len(recs))
			}
			hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
			if !ok || !slices.Equal(hibernated.Wakes, state.Wakes) {
				t.Fatalf("hibernated record = %+v, want the committed timer wake %+v", recs[0], state.Wakes)
			}
		})
	})
}

// TestHibernateBlocksReSubscribeAgainstStoppingSupervisor covers a
// subscription arriving after a timer's unsubscribe landed while the
// cancelled supervisor is still stopping. The subscription must not record
// feed.subscribed against the stopping incarnation. Once the supervisor
// exits, the replacement's durable subscription, timer and wake must agree.
func TestHibernateBlocksReSubscribeAgainstStoppingSupervisor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		waits := make(chan time.Duration, 8)
		stopEntered := make(chan struct{})
		released := make(chan struct{})
		var stopOnce, releaseOnce sync.Once
		releaseHook := func() { releaseOnce.Do(func() { close(released) }) }
		defer releaseHook()
		after := func(d time.Duration) (<-chan time.Time, func()) {
			waits <- d
			return make(chan time.Time, 1), func() {
				stopOnce.Do(func() { close(stopEntered) })
				<-released
			}
		}
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"),
			core.WithFeeds(core.TimerFeedForTest(func() time.Time { return at }, after)))
		origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
		if err != nil || !started {
			t.Fatalf("SubscribeFeed = %v, %v", started, err)
		}
		if wait := awaitSignal(t, waits, "the timer to arm"); wait != 5*time.Minute {
			t.Fatalf("timer waits %s, want 5m", wait)
		}
		awaitEligible(t, s)

		if err := s.CancelJob(origin); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		awaitSignal(t, stopEntered, "the cancelled supervisor's stop callback")
		if got := sink.count("feed.unsubscribed"); got != 1 {
			t.Fatalf("feed.unsubscribed records = %d, want 1", got)
		}

		type subscribeResult struct {
			started bool
			err     error
		}
		resub := make(chan subscribeResult, 1)
		go func() {
			_, started, err := core.SubscribeFeedWithPrompt(s, core.TimerFeedName,
				map[string]string{"schedule": "5m"}, &core.FeedFilterPrompt{})
			resub <- subscribeResult{started: started, err: err}
		}()
		synctest.Wait()
		select {
		case res := <-resub:
			t.Fatalf("SubscribeFeed returned (%v, %v) while the cancelled supervisor was stopping", res.started, res.err)
		default:
		}
		if got := sink.count("feed.subscribed"); got != 1 {
			t.Fatalf("feed.subscribed records = %d while the supervisor stops, want 1", got)
		}
		if state := s.HibernateState(); state.Eligible {
			t.Fatalf("state while the cancelled supervisor stops = %+v, want ineligible", state)
		}

		releaseHook()
		res := awaitSignal(t, resub, "the re-subscription")
		if res.err != nil || !res.started {
			t.Fatalf("SubscribeFeed = %v, %v, want started", res.started, res.err)
		}
		if wait := awaitSignal(t, waits, "the replacement timer to arm"); wait != 5*time.Minute {
			t.Fatalf("replacement timer waits %s, want 5m", wait)
		}
		if got := sink.count("feed.subscribed"); got != 2 {
			t.Fatalf("feed.subscribed records = %d, want 2", got)
		}
		names := sink.Names()
		subscribed, unsubscribed, secondSubscribed := 0, -1, -1
		for i, name := range names {
			switch name {
			case "feed.subscribed":
				subscribed++
				if subscribed == 2 {
					secondSubscribed = i
				}
			case "feed.unsubscribed":
				if unsubscribed < 0 {
					unsubscribed = i
				}
			}
		}
		if subscribed != 2 || unsubscribed < 0 || secondSubscribed < 0 || unsubscribed > secondSubscribed {
			t.Fatalf("records = %v, want feed.unsubscribed before the re-arm's feed.subscribed", names)
		}
		state := awaitEligible(t, s)
		wantAt := at.Add(5 * time.Minute).Format(time.RFC3339Nano)
		if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindTimer || state.Wakes[0].At != wantAt {
			t.Fatalf("wakes after the re-arm = %+v, want one timer at %s", state.Wakes, wantAt)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
		if !ok || !slices.Equal(hibernated.Wakes, state.Wakes) {
			t.Fatalf("hibernated record = %+v, want the committed timer wake %+v", recs[0], state.Wakes)
		}
	})
}

// TestHibernateStartsReplacementAfterUnsubscribeCompletion covers a
// subscription racing the completion of a timer's unsubscribe. The
// cancellation retires its marker and stops its incarnation in one step,
// so the subscription cannot record feed.subscribed against the cancelled
// incarnation. It waits for the supervisor to exit and starts a
// replacement with its own durable record. The replacement's armed wake
// agrees with the committed hibernation.
func TestHibernateStartsReplacementAfterUnsubscribeCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock := newHibernateTimerClock(at)
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
		origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
		if err != nil || !started {
			t.Fatalf("SubscribeFeed = %v, %v", started, err)
		}
		if wait := clock.awaitWait(t); wait != 5*time.Minute {
			t.Fatalf("timer waits %s, want 5m", wait)
		}
		awaitEligible(t, s)

		entered, release := make(chan struct{}), make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseHook()
		defer core.SetFeedUnsubscribeDoneSeam(s, func() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		})()

		cancelled := make(chan error, 1)
		go func() { cancelled <- s.CancelJob(origin) }()
		awaitSignal(t, entered, "the unsubscribe completion")

		type subscribeResult struct {
			started bool
			err     error
		}
		resub := make(chan subscribeResult, 1)
		go func() {
			_, started, err := core.SubscribeFeedWithPrompt(s, core.TimerFeedName,
				map[string]string{"schedule": "5m"}, &core.FeedFilterPrompt{})
			resub <- subscribeResult{started: started, err: err}
		}()
		res := awaitSignal(t, resub, "the re-subscription at the unsubscribe completion")
		if res.err != nil || !res.started {
			t.Fatalf("SubscribeFeed = (%v, %v) at the unsubscribe completion, want a started replacement", res.started, res.err)
		}

		names := sink.Names()
		subscribed, unsubscribed, secondSubscribed := 0, -1, -1
		for i, name := range names {
			switch name {
			case "feed.subscribed":
				subscribed++
				if subscribed == 2 {
					secondSubscribed = i
				}
			case "feed.unsubscribed":
				if unsubscribed < 0 {
					unsubscribed = i
				}
			}
		}
		if subscribed != 2 || unsubscribed < 0 || secondSubscribed < 0 || unsubscribed > secondSubscribed {
			t.Fatalf("records = %v, want feed.unsubscribed before the replacement's feed.subscribed", names)
		}

		releaseHook()
		if err := awaitSignal(t, cancelled, "the cancellation"); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		if wait := awaitSignal(t, clock.waits, "the replacement timer to arm"); wait != 5*time.Minute {
			t.Fatalf("replacement timer waits %s, want 5m", wait)
		}
		if got := sink.count("feed.started"); got != 2 {
			t.Fatalf("feed.started records = %d, want 2 with a replacement supervisor", got)
		}
		state := awaitEligible(t, s)
		wantAt := at.Add(5 * time.Minute).Format(time.RFC3339Nano)
		if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindTimer || state.Wakes[0].At != wantAt {
			t.Fatalf("wakes after the replacement = %+v, want one timer at %s", state.Wakes, wantAt)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
		if !ok || !slices.Equal(hibernated.Wakes, state.Wakes) {
			t.Fatalf("hibernated record = %+v, want the committed timer wake %+v", recs[0], state.Wakes)
		}
	})
}

// timerStopGate holds one timer arm's stop callback until the test
// releases it, so a cancelled supervisor's exit can be ordered against a
// subscription.
type timerStopGate struct {
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func (g *timerStopGate) stop() {
	g.enterOnce.Do(func() { close(g.entered) })
	<-g.release
}

func (g *timerStopGate) let() {
	g.releaseOnce.Do(func() { close(g.release) })
}

// heldTimerClock is a timer clock whose every arm records its wait and a
// stop gate the test releases.
type heldTimerClock struct {
	at    time.Time
	waits chan time.Duration
	gates chan *timerStopGate
	mu    sync.Mutex
	all   []*timerStopGate
}

func newHeldTimerClock(at time.Time) *heldTimerClock {
	return &heldTimerClock{
		at:    at,
		waits: make(chan time.Duration, 8),
		gates: make(chan *timerStopGate, 8),
	}
}

func (c *heldTimerClock) Now() time.Time { return c.at }

func (c *heldTimerClock) After(d time.Duration) (<-chan time.Time, func()) {
	gate := &timerStopGate{entered: make(chan struct{}), release: make(chan struct{})}
	c.mu.Lock()
	c.all = append(c.all, gate)
	c.mu.Unlock()
	c.waits <- d
	c.gates <- gate
	return make(chan time.Time, 1), gate.stop
}

// releaseAll releases every stop gate this clock handed out, so a session
// close after the test does not wait on a held callback.
func (c *heldTimerClock) releaseAll() {
	c.mu.Lock()
	gates := append([]*timerStopGate(nil), c.all...)
	c.mu.Unlock()
	for _, gate := range gates {
		gate.let()
	}
}

// TestHibernateWaitsForEachStoppingIncarnation covers two subscriptions
// reaching the same stopped timer. A delayed subscriber awaits the stopped
// incarnation's supervisor and the first re-arms a replacement. That
// replacement is cancelled while its supervisor is stopping. The delayed
// subscriber must wait for the replacement's supervisor to exit instead of
// recording a prompt-only subscription against the stopping incarnation.
// It then starts a real replacement whose durable record, timer and
// committed wake agree.
func TestHibernateWaitsForEachStoppingIncarnation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock := newHeldTimerClock(at)
		defer clock.releaseAll()
		sink := newLifecycleSink()
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink),
			core.WithOpening("logged"), core.WithFeeds(core.TimerFeedForTest(clock.Now, clock.After)))
		origin, started, err := core.SubscribeFeed(s, core.TimerFeedName, map[string]string{"schedule": "5m"})
		if err != nil || !started {
			t.Fatalf("SubscribeFeed = %v, %v", started, err)
		}
		if wait := awaitSignal(t, clock.waits, "the first timer arm"); wait != 5*time.Minute {
			t.Fatalf("first timer waits %s, want 5m", wait)
		}
		firstGate := awaitSignal(t, clock.gates, "the first timer's stop gate")
		firstGate.let()
		awaitEligible(t, s)

		if err := s.CancelJob(origin); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		waitForSink(t, sink.recordingSink, "the first timer's unsubscribe and end", func() bool {
			return sink.count("feed.unsubscribed") == 1 && sink.count("feed.ended") == 1
		})
		synctest.Wait()

		held, release := make(chan struct{}), make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		releaseHook := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseHook()
		calls := 0
		var callsMu sync.Mutex
		defer core.SetFeedSubscribeWaitSeam(s, func() {
			callsMu.Lock()
			calls++
			n := calls
			callsMu.Unlock()
			if n == 1 {
				heldOnce.Do(func() { close(held) })
				<-release
			}
		})()

		type subscribeResult struct {
			started bool
			err     error
		}
		delayed := make(chan subscribeResult, 1)
		go func() {
			_, started, err := core.SubscribeFeedWithPrompt(s, core.TimerFeedName,
				map[string]string{"schedule": "5m"}, &core.FeedFilterPrompt{})
			delayed <- subscribeResult{started: started, err: err}
		}()
		awaitSignal(t, held, "the delayed subscriber's wait on the stopped incarnation")
		synctest.Wait()

		// The first subscriber re-arms the stopped incarnation.
		if _, firstStarted, err := core.SubscribeFeedWithPrompt(s, core.TimerFeedName,
			map[string]string{"schedule": "5m"}, &core.FeedFilterPrompt{}); err != nil || !firstStarted {
			t.Fatalf("first re-subscription = (%v, %v), want started", firstStarted, err)
		}
		if wait := awaitSignal(t, clock.waits, "the replacement timer arm"); wait != 5*time.Minute {
			t.Fatalf("replacement timer waits %s, want 5m", wait)
		}
		replacementGate := awaitSignal(t, clock.gates, "the replacement timer's stop gate")

		// The replacement is cancelled while its supervisor stops.
		if err := s.CancelJob(origin); err != nil {
			t.Fatalf("CancelJob of the replacement: %v", err)
		}
		awaitSignal(t, replacementGate.entered, "the replacement supervisor's stop callback")
		if state := s.HibernateState(); state.Eligible {
			t.Fatalf("state while the replacement supervisor stops = %+v, want ineligible", state)
		}
		if _, err := s.Hibernate(context.Background()); !errors.Is(err, core.ErrNotHibernatable) {
			t.Fatalf("Hibernate while the replacement supervisor stops = %v, want ErrNotHibernatable", err)
		}
		if got := sink.count("session.hibernated"); got != 0 {
			t.Fatalf("session.hibernated records = %d, want 0", got)
		}

		// The delayed subscriber retries before the replacement's
		// supervisor exits: it must wait rather than record a prompt-only
		// subscription against the stopping incarnation.
		releaseHook()
		synctest.Wait()
		select {
		case res := <-delayed:
			t.Fatalf("the delayed subscriber returned (%v, %v) while the replacement supervisor stopped, want a wait", res.started, res.err)
		default:
		}
		if got := sink.count("feed.subscribed"); got != 2 {
			t.Fatalf("feed.subscribed records = %d while the replacement supervisor stops, want 2", got)
		}
		if got := sink.count("feed.unsubscribed"); got != 2 {
			t.Fatalf("feed.unsubscribed records = %d, want 2", got)
		}

		// Once the replacement supervisor exits, the delayed subscriber
		// starts a real replacement with its own durable record.
		replacementGate.let()
		res := awaitSignal(t, delayed, "the delayed subscriber's replacement")
		if res.err != nil || !res.started {
			t.Fatalf("the delayed subscriber = (%v, %v), want a started replacement", res.started, res.err)
		}
		if wait := awaitSignal(t, clock.waits, "the delayed replacement timer arm"); wait != 5*time.Minute {
			t.Fatalf("delayed replacement timer waits %s, want 5m", wait)
		}
		thirdGate := awaitSignal(t, clock.gates, "the delayed replacement timer's stop gate")
		thirdGate.let()

		names := sink.Names()
		subscribed, unsubscribed := 0, 0
		lastSubscribed, lastUnsubscribed := -1, -1
		for i, name := range names {
			switch name {
			case "feed.subscribed":
				subscribed++
				lastSubscribed = i
			case "feed.unsubscribed":
				unsubscribed++
				lastUnsubscribed = i
			}
		}
		if subscribed != 3 || unsubscribed != 2 || lastUnsubscribed > lastSubscribed {
			t.Fatalf("records = %v, want the delayed replacement's feed.subscribed after the last feed.unsubscribed", names)
		}
		if got := sink.count("feed.started"); got != 3 {
			t.Fatalf("feed.started records = %d, want 3", got)
		}
		state := awaitEligible(t, s)
		wantAt := at.Add(5 * time.Minute).Format(time.RFC3339Nano)
		if len(state.Wakes) != 1 || state.Wakes[0].Kind != core.WakeKindTimer || state.Wakes[0].At != wantAt {
			t.Fatalf("wakes after the delayed replacement = %+v, want one timer at %s", state.Wakes, wantAt)
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		recs := sink.lifecycleRecords()
		if len(recs) != 1 {
			t.Fatalf("lifecycle records = %d, want 1", len(recs))
		}
		hibernated, ok := recs[0].(*core.SessionHibernatedRecord)
		if !ok || !slices.Equal(hibernated.Wakes, state.Wakes) {
			t.Fatalf("hibernated record = %+v, want the committed timer wake %+v", recs[0], state.Wakes)
		}
	})
}
