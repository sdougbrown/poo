package core_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/session"
)

// openObserver records every event a session emits in order.
type openObserver struct {
	mu     sync.Mutex
	events []core.Event
}

func newOpenObserver() *openObserver {
	return &openObserver{}
}

func (o *openObserver) Observe(ev core.Event) error {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
	return nil
}

func (o *openObserver) snapshot() []core.Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]core.Event(nil), o.events...)
}

func (o *openObserver) count(name core.EventName) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, ev := range o.events {
		if ev.Name == name {
			n++
		}
	}
	return n
}

// refusingSink wraps a recordingSink and refuses Append for one named record
// kind, returning err.
type refusingSink struct {
	*recordingSink
	refuseKind string
	err        error
}

func (r *refusingSink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == r.refuseKind {
		return r.err
	}
	return r.recordingSink.Append(ctx, rec)
}

// TestTheBaselinePrecedesActivation checks that construction publishes the
// baseline once as revision 1 before any producer, recovered result, or
// continuation driver starts.
func TestTheBaselinePrecedesActivation(t *testing.T) {
	t.Run("restore", func(t *testing.T) {
		var feedStarted atomic.Bool
		tr := pootest.NewTransport(pootest.Turn{Text: "resumed"})
		feedEnter := make(chan struct{})
		feedRelease := make(chan struct{})

		records := []core.Record{
			header("s1"),
			&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r-int"},
			&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r-int", Reason: core.ReasonInterrupted, Turns: 1},
			&core.FeedStartedRecord{RecordMeta: core.NewRecordMetaFrom("feed.started", core.FeedOrigin("inbox")), SessionID: "s1", Feed: "inbox", Attempt: 3, StartedAt: "2026-01-01T00:00:00Z"},
			&core.FeedEndedRecord{RecordMeta: core.NewRecordMetaFrom("feed.ended", core.FeedOrigin("inbox")), SessionID: "s1", Feed: "inbox", Attempt: 3, Outcome: core.FeedExited, EndedAt: "2026-01-01T00:01:00Z"},
			&core.UsageRecord{RecordMeta: core.NewRecordMeta("usage"), RunID: "r-int", Turn: 1, InputTokens: 500, OutputTokens: 100},
		}
		plan := &core.ContinuationPlan{
			RunID: "r-cont",
			Turn:  1,
			Phase: core.StateRequesting,
		}

		sink := &recordingSink{}
		opts := restoreOptions(t, tr, sink)

		var barrierSnap core.LiveState
		barrierHit := false
		sess, _, err := core.Restore(opts, records,
			core.WithContinuation(plan),
			core.WithAutoResume(true),
			core.WithFeeds(core.FeedSpec{
				Name:   "inbox",
				OnIdle: core.OnIdleHold,
				Run: func(ctx context.Context, _ core.FeedIO) error {
					feedStarted.Store(true)
					select {
					case <-feedEnter:
					default:
						close(feedEnter)
					}
					select {
					case <-feedRelease:
					case <-ctx.Done():
					}
					return ctx.Err()
				},
			}),
			core.WithConstructionBarrier(func(s *core.Session) {
				barrierHit = true
				barrierSnap = s.LiveState()
				if feedStarted.Load() {
					t.Error("declared feed started before construction barrier released")
				}
				if len(tr.Requests()) > 0 {
					t.Error("continuation driver called transport before construction barrier released")
				}
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() {
			close(feedRelease)
			_ = sess.Close()
		})

		if !barrierHit {
			t.Fatal("construction barrier was not reached")
		}
		if barrierSnap.Rev != 1 {
			t.Fatalf("baseline rev = %d, want 1", barrierSnap.Rev)
		}
		if barrierSnap.Session.ID != "s1" {
			t.Errorf("baseline session.id = %q, want %q", barrierSnap.Session.ID, "s1")
		}
		if barrierSnap.Admission != "open" {
			t.Errorf("baseline admission = %q, want open", barrierSnap.Admission)
		}
		if barrierSnap.Run == nil || barrierSnap.Run.ID != "r-cont" || barrierSnap.Run.Phase != "pending" {
			t.Errorf("baseline run = %+v, want {ID:r-cont Phase:pending}", barrierSnap.Run)
		}
		if !reflect.DeepEqual(barrierSnap.InterruptedRuns, []string{"r-int"}) {
			t.Errorf("baseline interrupted_runs = %v, want [r-int]", barrierSnap.InterruptedRuns)
		}
		feedRow, ok := barrierSnap.Feeds[string(core.FeedOrigin("inbox"))]
		if !ok {
			t.Fatalf("baseline feeds missing declared feed %q: %+v", core.FeedOrigin("inbox"), barrierSnap.Feeds)
		}
		if feedRow.Attempt != 3 {
			t.Errorf("baseline feed attempt = %d, want 3", feedRow.Attempt)
		}
		if barrierSnap.Usage != (core.LiveUsage{}) {
			t.Errorf("baseline usage = %+v, want zero", barrierSnap.Usage)
		}
		if barrierSnap.LastRequest != nil {
			t.Errorf("baseline last_request = %+v, want nil", barrierSnap.LastRequest)
		}
		<-feedEnter
		waitFor(t, "auto-resumed run to settle", func() bool {
			_, ok := sess.Result("r-cont")
			return ok
		})
	})

	t.Run("create", func(t *testing.T) {
		var feedStarted atomic.Bool
		feedEnter := make(chan struct{})
		feedRelease := make(chan struct{})

		var barrierSnap core.LiveState
		barrierHit := false
		opts := liveStateOptions(t)
		sess, err := core.New(opts,
			core.WithOpening("ephemeral"),
			core.WithFeeds(core.FeedSpec{
				Name:   "ticker",
				OnIdle: core.OnIdleHold,
				Run: func(ctx context.Context, _ core.FeedIO) error {
					feedStarted.Store(true)
					select {
					case <-feedEnter:
					default:
						close(feedEnter)
					}
					select {
					case <-feedRelease:
					case <-ctx.Done():
					}
					return ctx.Err()
				},
			}),
			core.WithConstructionBarrier(func(s *core.Session) {
				barrierHit = true
				barrierSnap = s.LiveState()
				if feedStarted.Load() {
					t.Error("declared feed started before construction barrier released")
				}
			}),
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		t.Cleanup(func() {
			close(feedRelease)
			_ = sess.Close()
		})

		if !barrierHit {
			t.Fatal("construction barrier was not reached")
		}
		if barrierSnap.Rev != 1 {
			t.Fatalf("baseline rev = %d, want 1", barrierSnap.Rev)
		}
		if barrierSnap.Session.ID != opts.SessionID {
			t.Errorf("baseline session.id = %q, want %q", barrierSnap.Session.ID, opts.SessionID)
		}
		if barrierSnap.Session.Mode != "ephemeral" {
			t.Errorf("baseline session.mode = %q, want ephemeral", barrierSnap.Session.Mode)
		}
		if barrierSnap.Session.WorkingDir != opts.WorkingDir {
			t.Errorf("baseline session.working_dir = %q, want %q", barrierSnap.Session.WorkingDir, opts.WorkingDir)
		}
		if barrierSnap.Session.RecordsDir != opts.SessionDir {
			t.Errorf("baseline session.records_dir = %q, want %q", barrierSnap.Session.RecordsDir, opts.SessionDir)
		}
		if barrierSnap.Model.Chat != opts.Model.RoleName() || barrierSnap.Model.ContextLimit != opts.Model.ContextLimit {
			t.Errorf("baseline model = %+v, want chat=%q context_limit=%d", barrierSnap.Model, opts.Model.RoleName(), opts.Model.ContextLimit)
		}
		if barrierSnap.Admission != "open" {
			t.Errorf("baseline admission = %q, want open", barrierSnap.Admission)
		}
		if barrierSnap.Run != nil {
			t.Errorf("baseline run = %+v, want nil", barrierSnap.Run)
		}
		if _, ok := barrierSnap.Feeds[string(core.FeedOrigin("ticker"))]; !ok {
			t.Fatalf("baseline feeds missing declared feed %q: %+v", core.FeedOrigin("ticker"), barrierSnap.Feeds)
		}
		<-feedEnter
	})
}

// TestRecoveryTrafficIsUnchangedForOldClients checks that restoring a session
// with two undelivered results emits the exact same event count, order, and
// payloads as before the live-state foundation, under both hold and wake.
func TestRecoveryTrafficIsUnchangedForOldClients(t *testing.T) {
	twoResults := func() []core.Record {
		return []core.Record{
			header("s1"),
			&core.JobEndedRecord{
				RecordMeta: core.NewRecordMeta("job.ended"),
				JobID:      "j1",
				Handle:     "h1",
				Tool:       "echo",
				RunID:      "r1",
				InputID:    "s1-ji1",
				Outcome:    core.OutcomeOK,
				Text:       "first output",
			},
			&core.JobEndedRecord{
				RecordMeta: core.NewRecordMeta("job.ended"),
				JobID:      "j2",
				Handle:     "h2",
				Tool:       "echo",
				RunID:      "r1",
				InputID:    "s1-ji2",
				Outcome:    core.OutcomeOK,
				Text:       "second output",
			},
		}
	}

	t.Run("hold", func(t *testing.T) {
		obs := newOpenObserver()
		sink := &recordingSink{}
		opts := restoreOptions(t, scripted(nil), sink)
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}

		sess, restored, err := core.Restore(opts, twoResults(), core.WithObserver(obs))
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		if len(restored.Jobs) != 2 {
			t.Fatalf("restored.Jobs = %d, want 2", len(restored.Jobs))
		}
		waitFor(t, "both input.held events", func() bool {
			return obs.count(core.EventInputHeld) >= 2
		})

		events := obs.snapshot()
		var held []core.Event
		for _, ev := range events {
			if ev.Name == core.EventInputHeld {
				held = append(held, ev)
			}
		}
		if len(held) != 2 {
			t.Fatalf("got %d input.held events, want 2: %+v", len(held), held)
		}
		if got := held[0].Payload["jobs"]; !reflect.DeepEqual(got, []string{"j1"}) {
			t.Errorf("first input.held jobs = %v, want [j1]", got)
		}
		if got := held[0].Payload["reason"]; got != string(core.HeldOnIdle) {
			t.Errorf("first input.held reason = %v, want %q", got, core.HeldOnIdle)
		}
		if got := held[1].Payload["jobs"]; !reflect.DeepEqual(got, []string{"j1", "j2"}) {
			t.Errorf("second input.held jobs = %v, want [j1 j2]", got)
		}
		if got := held[1].Payload["reason"]; got != string(core.HeldOnIdle) {
			t.Errorf("second input.held reason = %v, want %q", got, core.HeldOnIdle)
		}
		if got := len(events); got != 2 {
			t.Errorf("total events = %d, want 2: %+v", got, events)
		}
	})

	t.Run("wake", func(t *testing.T) {
		obs := newOpenObserver()
		sink := &recordingSink{}
		tr := newGatedTransport(t, pootest.Turn{Text: "ack-1"}, pootest.Turn{Text: "ack-2"})
		opts := restoreOptions(t, tr, sink)
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}

		sess, restored, err := core.Restore(opts, twoResults(), core.WithObserver(obs))
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() {
			select {
			case <-tr.release:
			default:
				close(tr.release)
			}
			_ = sess.Close()
		})

		if len(restored.Jobs) != 2 {
			t.Fatalf("restored.Jobs = %d, want 2", len(restored.Jobs))
		}
		<-tr.entered
		close(tr.release)
		waitFor(t, "woken run to settle", func() bool {
			return obs.count(core.EventRunSettled) >= 1
		})
		_ = sess.Close()

		events := obs.snapshot()
		var names []core.EventName
		var deliveredIDs []string
		var startedTrigger any
		for _, ev := range events {
			names = append(names, ev.Name)
			if ev.Name == core.EventRunStarted {
				startedTrigger = ev.Payload["trigger"]
			}
			if ev.Name == core.EventInputDelivered {
				if id, ok := ev.Payload["input_id"].(string); ok {
					deliveredIDs = append(deliveredIDs, id)
				}
			}
		}
		wantNames := []core.EventName{
			core.EventRunStarted,
			core.EventInputDelivered,
			core.EventTurnStarted,
			core.EventMessageDelta,
			core.EventTurnEnded,
			core.EventInputDelivered,
			core.EventTurnStarted,
			core.EventMessageDelta,
			core.EventTurnEnded,
			core.EventRunSettling,
			core.EventRunSettled,
		}
		if !reflect.DeepEqual(names, wantNames) {
			t.Errorf("wake event sequence = %v, want %v", names, wantNames)
		}
		if startedTrigger != string(core.TriggerJob) {
			t.Errorf("run.started trigger = %v, want %q", startedTrigger, core.TriggerJob)
		}
		if !reflect.DeepEqual(deliveredIDs, []string{"s1-ji1", "s1-ji2"}) {
			t.Errorf("delivered input_ids = %v, want [s1-ji1 s1-ji2]", deliveredIDs)
		}
	})
}

// TestAPendingContinuationSuppressesTheWake checks that a restored session
// holding a pending continuation does not start a woken run for recovered
// results even when jobs.on_idle is wake.
func TestAPendingContinuationSuppressesTheWake(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Text: "unexpected"})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}

	records := []core.Record{
		header("s1"),
		&core.JobEndedRecord{
			RecordMeta: core.NewRecordMeta("job.ended"),
			JobID:      "j1",
			Handle:     "h1",
			Tool:       "echo",
			RunID:      "r-prev",
			InputID:    "s1-ji1",
			Outcome:    core.OutcomeOK,
			Text:       "finished",
		},
	}
	plan := &core.ContinuationPlan{
		RunID: "r-cont",
		Turn:  1,
		Phase: core.StateRequesting,
	}

	sess, _, err := core.Restore(opts, records,
		core.WithContinuation(plan),
		core.WithAutoResume(false),
	)
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	snap := sess.LiveState()
	if snap.Admission != "open" {
		t.Errorf("admission = %q, want open", snap.Admission)
	}
	if snap.Run == nil || snap.Run.ID != "r-cont" || snap.Run.Phase != "pending" {
		t.Errorf("run = %+v, want {ID:r-cont Phase:pending}", snap.Run)
	}
	resRow, ok := snap.Results["s1-ji1"]
	if !ok {
		t.Fatalf("missing recovered result row s1-ji1: %+v", snap.Results)
	}
	if resRow.State != "queued" {
		t.Errorf("result state = %q, want queued", resRow.State)
	}
	// Closing joins any goroutines the session started, so checking the
	// transport afterward is race-free.
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := len(tr.Requests()); got != 0 {
		t.Fatalf("transport called %d times, want 0 while continuation is pending", got)
	}
}

// TestARefusedResumeStartsNoContinuationEffects checks that when the store
// refuses run.resumed, no continuation-owned subscriptions, pending inputs, or
// run driver start, and the run settles through the ordinary store-error path,
// while an accepted run.resumed starts the same subscription and delivers the
// pending input.
func TestARefusedResumeStartsNoContinuationEffects(t *testing.T) {
	makePlan := func() *core.ContinuationPlan {
		return &core.ContinuationPlan{
			RunID: "r-cont",
			Turn:  1,
			Phase: core.StateRequesting,
			Subscriptions: []core.PendingSubscription{
				{Feed: "alerts"},
			},
			PendingInputs: []core.PlannedInput{
				{InputID: "in-1", Mode: core.Steer, Text: "keep going", Attachments: []core.Attachment{
					{Modality: core.ModalityImage, MediaType: "image/png", Data: pngHead},
				}},
			},
		}
	}

	t.Run("refused", func(t *testing.T) {
		var subFeedStarted atomic.Bool
		obs := newOpenObserver()
		tr := pootest.NewTransport(pootest.Turn{Text: "should not run"})
		baseSink := &recordingSink{}
		sink := &refusingSink{
			recordingSink: baseSink,
			refuseKind:    "run.resumed",
			err:           errors.New("disk full"),
		}
		opts := restoreOptions(t, tr, sink)

		sess, _, err := core.Restore(opts, []core.Record{header("s1")},
			core.WithObserver(obs),
			core.WithContinuation(makePlan()),
			core.WithAutoResume(false),
			core.WithFeeds(core.FeedSpec{
				Name:     "alerts",
				Optional: true,
				Run: func(ctx context.Context, _ core.FeedIO) error {
					subFeedStarted.Store(true)
					<-ctx.Done()
					return ctx.Err()
				},
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		runID, err := sess.ResumeRun(context.Background())
		if err != nil {
			t.Fatalf("ResumeRun returned error %v, want runID with store-error settle", err)
		}
		if runID != "r-cont" {
			t.Fatalf("runID = %q, want r-cont", runID)
		}
		waitFor(t, "refused resume to settle", func() bool {
			_, ok := sess.Result("r-cont")
			return ok
		})
		res, _ := sess.Result("r-cont")
		if res.Reason != core.ReasonStoreError {
			t.Errorf("settle reason = %q, want %q", res.Reason, core.ReasonStoreError)
		}
		if !sess.Broken() {
			t.Error("session should be broken after refused run.resumed")
		}
		if got := core.QueuedInputIDs(sess); len(got) != 0 {
			t.Errorf("queued input IDs = %v, want empty (in-1 must not be requeued before run.resumed)", got)
		}
		if baseSink.count("input.dropped") != 0 {
			t.Errorf("input.dropped count = %d, want 0 (in-1 must not have been requeued and dropped)", baseSink.count("input.dropped"))
		}
		if baseSink.count("input.delivered") != 0 {
			t.Errorf("pending input delivered despite refused run.resumed")
		}
		if baseSink.count("feed.started") != 0 {
			t.Errorf("feed.started count = %d, want 0 despite refused run.resumed", baseSink.count("feed.started"))
		}
		snap := sess.LiveState()
		if snap.Admission != "broken" {
			t.Errorf("admission = %q, want broken", snap.Admission)
		}
		if _, ok := snap.Feeds[string(core.FeedOrigin("alerts"))]; ok {
			t.Errorf("optional feed row present in live state despite refused run.resumed: %+v", snap.Feeds)
		}
		// Close joins any started feed or run goroutines and drains observers
		// before checking observer, runner, and transport side effects.
		if err := sess.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		if got := obs.count(core.EventInputDropped); got != 0 {
			t.Errorf("input.dropped observer events = %d, want 0 (in-1 must not have been requeued before run.resumed)", got)
		}
		if subFeedStarted.Load() {
			t.Error("optional feed subscription started despite refused run.resumed")
		}
		if got := len(tr.Requests()); got != 0 {
			t.Errorf("transport called %d times despite refused run.resumed", got)
		}
	})

	t.Run("accepted_positive_control", func(t *testing.T) {
		subStarted := make(chan struct{})
		var subOnce sync.Once
		tr := pootest.NewTransport(pootest.Turn{Text: "resumed ok"})
		sink := &recordingSink{}
		opts := restoreOptions(t, tr, sink)

		sess, _, err := core.Restore(opts, []core.Record{header("s1")},
			core.WithContinuation(makePlan()),
			core.WithAutoResume(false),
			core.WithFeeds(core.FeedSpec{
				Name:     "alerts",
				Optional: true,
				Run: func(ctx context.Context, _ core.FeedIO) error {
					subOnce.Do(func() { close(subStarted) })
					<-ctx.Done()
					return ctx.Err()
				},
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		if _, err := sess.ResumeRun(context.Background()); err != nil {
			t.Fatalf("ResumeRun failed: %v", err)
		}
		select {
		case <-subStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("optional feed subscription did not start when run.resumed succeeded")
		}
		waitFor(t, "accepted resume to settle", func() bool {
			_, ok := sess.Result("r-cont")
			return ok
		})
		res, _ := sess.Result("r-cont")
		if res.Reason != core.ReasonEndTurn {
			t.Errorf("settle reason = %q, want %q", res.Reason, core.ReasonEndTurn)
		}
		if sink.count("input.delivered") == 0 {
			t.Errorf("expected in-1 to be delivered when run.resumed succeeded")
		}
		// The input's attachment rides the restored delivery too.
		block, ok := deliveredImage(sink)
		if !ok || !bytes.Equal(block.Data, pngHead) || block.MediaType != "image/png" {
			t.Errorf("the restored delivery's image is %+v, want the png", block)
		}
	})
}

// TestAFeedThatEmitsAtOnceFollowsTheRecoveredResults checks that a declared
// feed whose runner emits immediately on start always lands after the
// recovered results in both the hold sequence and live state.
func TestAFeedThatEmitsAtOnceFollowsTheRecoveredResults(t *testing.T) {
	recovered := &core.InputQueuedRecord{
		RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("digest")),
		SessionID:  "s1",
		InputID:    "s1-ji1",
		Mode:       core.InputModeFeed,
		Text:       "first",
		QueuedAt:   "2026-01-01T00:00:00Z",
	}
	sink := &recordingSink{}
	obs := newOpenObserver()
	opts := restoreOptions(t, scripted(nil), sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}

	var firstResultOrder []string
	var orderMu sync.Mutex
	sess, _, err := core.Restore(opts, []core.Record{header("s1"), recovered},
		core.WithObserver(obs),
		core.WithFeeds(core.FeedSpec{
			Name:   "fast",
			OnIdle: core.OnIdleHold,
			Run: func(ctx context.Context, io core.FeedIO) error {
				if err := io.Emit("", "immediate", nil, nil); err != nil {
					return err
				}
				<-ctx.Done()
				return ctx.Err()
			},
		}),
		core.WithConstructionBarrier(func(s *core.Session) {
			core.SetLiveStateCommitHook(s, func(st *core.LiveState) {
				orderMu.Lock()
				defer orderMu.Unlock()
				for id := range st.Results {
					seen := false
					for _, existing := range firstResultOrder {
						if existing == id {
							seen = true
							break
						}
					}
					if !seen {
						firstResultOrder = append(firstResultOrder, id)
					}
				}
			})
		}),
	)
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	waitFor(t, "both inputs held", func() bool {
		return obs.count(core.EventInputHeld) >= 2
	})
	var held []core.Event
	for _, ev := range obs.snapshot() {
		if ev.Name == core.EventInputHeld {
			held = append(held, ev)
		}
	}
	if got := held[0].Payload["jobs"]; !reflect.DeepEqual(got, []string{"feed:digest"}) {
		t.Errorf("first input.held jobs = %v, want [feed:digest]", got)
	}
	if got := held[1].Payload["jobs"]; !reflect.DeepEqual(got, []string{"feed:digest", "feed:fast"}) {
		t.Errorf("second input.held jobs = %v, want [feed:digest feed:fast]", got)
	}
	orderMu.Lock()
	gotOrder := append([]string(nil), firstResultOrder...)
	orderMu.Unlock()
	if len(gotOrder) < 2 || gotOrder[0] != "s1-ji1" {
		t.Errorf("live state result appearance order = %v, want s1-ji1 first", gotOrder)
	}
}

// TestAFailedConstructionCleansUp checks that a construction failure —
// including an unanswered call during restore and lease loss at the
// construction barrier — cleans up attached resources, stops the log
// dispatcher, leaves no records or observer events, and starts no feed
// producer, recovered result, or driver.
func TestAFailedConstructionCleansUp(t *testing.T) {
	t.Run("restore_unanswered_call", func(t *testing.T) {
		var attachedClosed atomic.Bool
		var attachCtxDone atomic.Bool
		var feedStarted atomic.Bool
		obs := newOpenObserver()
		sink := &recordingSink{}

		opts := restoreOptions(t, scripted(nil), sink)
		opts.Logger = slog.New(slog.DiscardHandler)
		records := []core.Record{
			header("s1"),
			&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1"},
			&core.MessageRecord{
				RecordMeta: core.NewRecordMetaFrom("message", core.OriginModel),
				RunID:      "r1",
				Turn:       1,
				MessageID:  "m1",
				Role:       core.RoleAssistant,
				Content: []core.ContentBlock{{
					Kind:       core.ContentToolCall,
					ToolCallID: "c-unanswered",
					Name:       "echo",
				}},
			},
		}

		_, _, err := core.Restore(opts, records,
			core.WithObserver(obs),
			core.WithSessionAttach(func(ctx context.Context, _ *core.Attach) (func() error, error) {
				return func() error {
					attachedClosed.Store(true)
					select {
					case <-ctx.Done():
						attachCtxDone.Store(true)
					default:
					}
					return nil
				}, nil
			}),
			core.WithFeeds(core.FeedSpec{
				Name: "inbox",
				Run: func(ctx context.Context, _ core.FeedIO) error {
					feedStarted.Store(true)
					<-ctx.Done()
					return ctx.Err()
				},
			}),
		)
		if !errors.Is(err, core.ErrUnansweredCall) {
			t.Fatalf("Restore error = %v, want ErrUnansweredCall", err)
		}
		if !attachedClosed.Load() {
			t.Error("attachClose was not called on failed restore")
		}
		if !attachCtxDone.Load() {
			t.Error("session jobCtx was not cancelled before attachClose")
		}
		if feedStarted.Load() {
			t.Error("feed started on failed restore")
		}
		if got := len(sink.allRecords()); got != 0 {
			t.Errorf("failed restore wrote %d records, want 0", got)
		}
		if got := len(obs.snapshot()); got != 0 {
			t.Errorf("failed restore emitted %d observer events, want 0", got)
		}
	})

	t.Run("lease_loss_at_barrier_new", func(t *testing.T) {
		var attachedClosed atomic.Bool
		var feedStarted atomic.Bool
		obs := newOpenObserver()
		lost := make(chan struct{})
		sink := &session.Recording{Store: &leaseMemory{Memory: session.NewMemory(), lost: lost}}

		opts := liveStateOptions(t)
		opts.Sink = sink
		opts.Logger = slog.New(slog.DiscardHandler)
		var logDone <-chan struct{}
		_, err := core.New(opts,
			core.WithObserver(obs),
			core.WithSessionAttach(func(_ context.Context, _ *core.Attach) (func() error, error) {
				return func() error {
					attachedClosed.Store(true)
					return nil
				}, nil
			}),
			core.WithFeeds(core.FeedSpec{
				Name: "inbox",
				Run: func(ctx context.Context, _ core.FeedIO) error {
					feedStarted.Store(true)
					<-ctx.Done()
					return ctx.Err()
				},
			}),
			core.WithConstructionBarrier(func(s *core.Session) {
				logDone = core.LogDispatcherStopped(s)
				close(lost)
			}),
		)
		if !errors.Is(err, core.ErrLeaseLost) {
			t.Fatalf("New error = %v, want ErrLeaseLost", err)
		}
		if !attachedClosed.Load() {
			t.Error("attachClose was not called on lease loss at barrier")
		}
		if feedStarted.Load() {
			t.Error("feed started despite lease loss at barrier")
		}
		if got := len(sink.Records()); got != 0 {
			t.Errorf("failed New wrote %d records, want 0", got)
		}
		if got := len(obs.snapshot()); got != 0 {
			t.Errorf("failed New emitted %d observer events, want 0", got)
		}
		if logDone == nil {
			t.Fatal("log dispatcher was not started")
		}
		select {
		case <-logDone:
		case <-time.After(5 * time.Second):
			t.Fatal("log dispatcher did not stop on failed New")
		}
	})

	t.Run("lease_loss_at_barrier_restore", func(t *testing.T) {
		var attachedClosed atomic.Bool
		var feedStarted atomic.Bool
		obs := newOpenObserver()
		tr := pootest.NewTransport(pootest.Turn{Text: "should not run"})
		lost := make(chan struct{})
		sink := &session.Recording{Store: &leaseMemory{Memory: session.NewMemory(), lost: lost}}

		opts := restoreOptions(t, tr, sink)
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		opts.Logger = slog.New(slog.DiscardHandler)
		records := []core.Record{
			header("s1"),
			&core.JobEndedRecord{
				RecordMeta: core.NewRecordMeta("job.ended"),
				JobID:      "j1",
				Handle:     "h1",
				Tool:       "echo",
				RunID:      "r1",
				InputID:    "s1-ji1",
				Outcome:    core.OutcomeOK,
				Text:       "output",
			},
		}
		plan := &core.ContinuationPlan{
			RunID: "r-cont",
			Turn:  1,
			Phase: core.StateRequesting,
		}
		var logDone <-chan struct{}
		_, _, err := core.Restore(opts, records,
			core.WithObserver(obs),
			core.WithContinuation(plan),
			core.WithAutoResume(true),
			core.WithSessionAttach(func(_ context.Context, _ *core.Attach) (func() error, error) {
				return func() error {
					attachedClosed.Store(true)
					return nil
				}, nil
			}),
			core.WithFeeds(core.FeedSpec{
				Name: "inbox",
				Run: func(ctx context.Context, _ core.FeedIO) error {
					feedStarted.Store(true)
					<-ctx.Done()
					return ctx.Err()
				},
			}),
			core.WithConstructionBarrier(func(s *core.Session) {
				logDone = core.LogDispatcherStopped(s)
				close(lost)
			}),
		)
		if !errors.Is(err, core.ErrLeaseLost) {
			t.Fatalf("Restore error = %v, want ErrLeaseLost", err)
		}
		if !attachedClosed.Load() {
			t.Error("attachClose was not called on lease loss at barrier")
		}
		if feedStarted.Load() {
			t.Error("feed started despite lease loss at barrier")
		}
		if got := len(tr.Requests()); got != 0 {
			t.Errorf("auto-resume called transport %d times despite lease loss at barrier", got)
		}
		if got := len(sink.Records()); got != 0 {
			t.Errorf("failed Restore wrote %d records, want 0", got)
		}
		if got := len(obs.snapshot()); got != 0 {
			t.Errorf("failed Restore emitted %d observer events, want 0", got)
		}
		if logDone == nil {
			t.Fatal("log dispatcher was not started")
		}
		select {
		case <-logDone:
		case <-time.After(5 * time.Second):
			t.Fatal("log dispatcher did not stop on failed Restore")
		}
	})
}

// TestTheRestoredBaselineCarriesTheLastCompactionAndEstimatedGauge checks that
// a restored session's revision-1 baseline carries the last installed
// compaction, sets the context gauge's estimate when the view is still the
// compaction's estimate, clears the estimate when a main request has measured
// the view since, and keeps usage and last_request empty.
func TestTheRestoredBaselineCarriesTheLastCompactionAndEstimatedGauge(t *testing.T) {
	baseRecords := func() []core.Record {
		compMeta := core.NewRecordMeta("compaction")
		compMeta.TS = "2026-01-01T00:05:00Z"
		return []core.Record{
			header("s1"),
			&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1"},
			&core.MessageRecord{
				RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
				RunID:      "r1",
				Turn:       1,
				MessageID:  "m1",
				Role:       core.RoleUser,
				Content:    core.NewTextMessage(core.RoleUser, "hello").Content,
			},
			&core.MessageRecord{
				RecordMeta: core.NewRecordMetaFrom("message", core.OriginModel),
				RunID:      "r1",
				Turn:       1,
				MessageID:  "m2",
				Role:       core.RoleAssistant,
				Content:    core.NewTextMessage(core.RoleAssistant, "world").Content,
			},
			&core.UsageRecord{
				RecordMeta:   core.NewRecordMeta("usage"),
				RunID:        "r1",
				Turn:         1,
				InputTokens:  1200,
				OutputTokens: 300,
			},
			&core.CompactionRecord{
				RecordMeta:   compMeta,
				RunID:        "r1",
				Strategy:     "summary",
				Form:         "replace",
				TokensBefore: 1200,
				TokensAfter:  420,
				Compaction: core.Compaction{
					Strategy: "summary",
					Replace: &core.RangeReplacement{
						Cut:      core.TurnRange{First: 1, Last: 1},
						Messages: []core.Message{core.NewTextMessage(core.RoleUser, "summary")},
					},
				},
			},
		}
	}

	t.Run("estimated_when_unmeasured", func(t *testing.T) {
		var snap core.LiveState
		opts := restoreOptions(t, scripted(nil), &recordingSink{})
		sess, _, err := core.Restore(opts, baseRecords(),
			core.WithConstructionBarrier(func(s *core.Session) {
				snap = s.LiveState()
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		if snap.Rev != 1 {
			t.Fatalf("rev = %d, want 1", snap.Rev)
		}
		if snap.Compaction == nil {
			t.Fatal("baseline compaction is nil, want last installed compaction")
		}
		if snap.Compaction.At != "2026-01-01T00:05:00Z" || snap.Compaction.Strategy != "summary" ||
			snap.Compaction.TokensBefore != 1200 || snap.Compaction.TokensAfter != 420 {
			t.Errorf("baseline compaction = %+v", snap.Compaction)
		}
		if snap.Context.InputTokens == nil || *snap.Context.InputTokens != 420 || !snap.Context.Estimated {
			t.Errorf("baseline context = %+v, want input_tokens=420 estimated=true", snap.Context)
		}
		if snap.Usage != (core.LiveUsage{}) || snap.LastRequest != nil {
			t.Errorf("baseline usage=%+v last_request=%+v, want empty", snap.Usage, snap.LastRequest)
		}
	})

	t.Run("not_estimated_after_main_usage", func(t *testing.T) {
		records := append(baseRecords(), &core.UsageRecord{
			RecordMeta:   core.NewRecordMeta("usage"),
			RunID:        "r1",
			Turn:         2,
			InputTokens:  510,
			OutputTokens: 80,
		})
		var snap core.LiveState
		opts := restoreOptions(t, scripted(nil), &recordingSink{})
		sess, _, err := core.Restore(opts, records,
			core.WithConstructionBarrier(func(s *core.Session) {
				snap = s.LiveState()
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		if snap.Rev != 1 {
			t.Fatalf("rev = %d, want 1", snap.Rev)
		}
		if snap.Compaction == nil || snap.Compaction.TokensAfter != 420 {
			t.Errorf("baseline compaction = %+v, want tokens_after=420", snap.Compaction)
		}
		if snap.Context.InputTokens != nil || snap.Context.Estimated {
			t.Errorf("baseline context = %+v, want absent input_tokens and estimated=false", snap.Context)
		}
		if snap.Usage != (core.LiveUsage{}) || snap.LastRequest != nil {
			t.Errorf("baseline usage=%+v last_request=%+v, want empty", snap.Usage, snap.LastRequest)
		}
	})

	t.Run("ignores_end_compaction", func(t *testing.T) {
		endMeta := core.NewRecordMeta("compaction")
		endMeta.TS = "2026-01-01T00:09:00Z"
		records := append(baseRecords(), &core.CompactionRecord{
			RecordMeta:   endMeta,
			RunID:        "r1",
			Strategy:     "handoff",
			Form:         "end",
			TokensBefore: 900,
			TokensAfter:  0,
			Compaction: core.Compaction{
				Strategy: "handoff",
				End:      &core.EndRun{Handoff: "continue in a fresh session"},
			},
		})
		var snap core.LiveState
		opts := restoreOptions(t, scripted(nil), &recordingSink{})
		sess, _, err := core.Restore(opts, records,
			core.WithConstructionBarrier(func(s *core.Session) {
				snap = s.LiveState()
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		if snap.Compaction == nil {
			t.Fatal("baseline compaction is nil, want the earlier non-End compaction")
		}
		if snap.Compaction.At != "2026-01-01T00:05:00Z" || snap.Compaction.Strategy != "summary" ||
			snap.Compaction.TokensBefore != 1200 || snap.Compaction.TokensAfter != 420 {
			t.Errorf("baseline compaction = %+v, want summary compaction (ignoring End != nil)", snap.Compaction)
		}
		if snap.Context.InputTokens == nil || *snap.Context.InputTokens != 420 || !snap.Context.Estimated {
			t.Errorf("baseline context = %+v, want input_tokens=420 estimated=true", snap.Context)
		}
	})

	t.Run("matches_live_compaction_row", func(t *testing.T) {
		sink := &recordingSink{}
		tr := scripted([]fakeResponse{
			{
				calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"payload"}`)}},
				usage: &core.UsageReport{InputTokens: 4000, OutputTokens: 50},
			},
			{
				text:  "done",
				usage: &core.UsageReport{InputTokens: 600, OutputTokens: 25},
			},
		})
		opts := testOptions(t, tr, &echoTool{result: "echoed"}, sink)
		opts.Model.ContextLimit = 16000
		opts.Compactor = &replaceFirstTurnCompactor{}
		sess := newTestSession(t, opts)
		res := runSession(t, sess, "start")
		if res.Reason != core.ReasonEndTurn {
			t.Fatalf("run settled %q, want end_turn", res.Reason)
		}
		liveSnap := sess.LiveState()
		if liveSnap.Compaction == nil {
			t.Fatal("live compaction is nil after compacting run")
		}

		// Restore from the exact recorded log (prepended with a header) and
		// verify the restored baseline compaction row matches the live one.
		recs := append([]core.Record{header(opts.SessionID)}, sink.allRecords()...)
		var restoredSnap core.LiveState
		restored, _, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), recs,
			core.WithConstructionBarrier(func(s *core.Session) {
				restoredSnap = s.LiveState()
			}),
		)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		t.Cleanup(func() { _ = restored.Close() })
		if !reflect.DeepEqual(restoredSnap.Compaction, liveSnap.Compaction) {
			t.Fatalf("restored compaction = %+v, live compaction = %+v; want identical rows", restoredSnap.Compaction, liveSnap.Compaction)
		}
	})
}

// TestManualAndAutoResumeReachActiveThroughResumeStart checks that both manual
// ResumeRun and WithAutoResume(true) transition the pending continuation to
// phase active through resumeStart.
func TestManualAndAutoResumeReachActiveThroughResumeStart(t *testing.T) {
	for _, auto := range []bool{false, true} {
		name := "manual"
		if auto {
			name = "auto"
		}
		t.Run(name, func(t *testing.T) {
			tr := newGatedTransport(t, pootest.Turn{Text: "resumed"})
			opts := restoreOptions(t, tr, &recordingSink{})
			plan := &core.ContinuationPlan{
				RunID: "r-cont",
				Turn:  1,
				Phase: core.StateRequesting,
			}

			var barrierSnap core.LiveState
			sess, _, err := core.Restore(opts, []core.Record{header("s1")},
				core.WithContinuation(plan),
				core.WithAutoResume(auto),
				core.WithConstructionBarrier(func(s *core.Session) {
					barrierSnap = s.LiveState()
				}),
			)
			if err != nil {
				t.Fatalf("Restore failed: %v", err)
			}
			t.Cleanup(func() {
				select {
				case <-tr.release:
				default:
					close(tr.release)
				}
				_ = sess.Close()
			})

			if barrierSnap.Rev != 1 {
				t.Fatalf("baseline rev = %d, want 1", barrierSnap.Rev)
			}
			if barrierSnap.Run == nil || barrierSnap.Run.ID != "r-cont" || barrierSnap.Run.Phase != "pending" {
				t.Fatalf("baseline run = %+v, want {ID:r-cont Phase:pending}", barrierSnap.Run)
			}

			if !auto {
				if _, err := sess.ResumeRun(context.Background()); err != nil {
					t.Fatalf("ResumeRun failed: %v", err)
				}
			}

			<-tr.entered
			activeSnap := sess.LiveState()
			if activeSnap.Run == nil || activeSnap.Run.ID != "r-cont" || activeSnap.Run.Phase != "active" {
				t.Errorf("active run = %+v, want {ID:r-cont Phase:active}", activeSnap.Run)
			}
			if activeSnap.Admission != "busy" {
				t.Errorf("active admission = %q, want busy", activeSnap.Admission)
			}

			close(tr.release)
			waitFor(t, "resumed run to settle", func() bool {
				_, ok := sess.Result("r-cont")
				return ok
			})
			settledSnap := sess.LiveState()
			if settledSnap.Run != nil || settledSnap.Admission != "open" {
				t.Errorf("after settle: run=%+v admission=%q, want nil/open", settledSnap.Run, settledSnap.Admission)
			}
		})
	}
}

// TestTheSessionStartRecordsWaitForConstruction covers the session-start
// hooks' records and construction's transaction: the records the hooks'
// messages become are held on the session and written once construction
// finishes, so a lease lost at the barrier writes none of them, and a
// session that is built writes them in the hooks' order.
func TestTheSessionStartRecordsWaitForConstruction(t *testing.T) {
	appending := func(text string) core.SessionStartHook {
		return &recordingStartHook{decision: core.StartDecision{
			Append: []core.Message{core.NewTextMessage(core.RoleUser, text)},
		}}
	}

	t.Run("lease_lost_at_barrier", func(t *testing.T) {
		lost := make(chan struct{})
		memory := &leaseMemory{Memory: session.NewMemory(), lost: lost}
		sink := &session.Recording{Store: memory}

		opts := liveStateOptions(t)
		opts.Sink = sink
		opts.Logger = slog.New(slog.DiscardHandler)
		_, err := core.New(opts,
			core.WithSessionStart(appending("the session's context")),
			core.WithConstructionBarrier(func(*core.Session) { close(lost) }),
		)
		if !errors.Is(err, core.ErrLeaseLost) {
			t.Fatalf("New error = %v, want ErrLeaseLost", err)
		}
		if got := len(memory.Records()); got != 0 {
			t.Errorf("failed New wrote %d records, want 0", got)
		}
	})

	t.Run("construction_finishes", func(t *testing.T) {
		sink := &recordingSink{}
		opts := liveStateOptions(t)
		opts.Sink = sink
		opts.Logger = slog.New(slog.DiscardHandler)
		s, err := core.New(opts,
			core.WithSessionStart(appending("the first hook's message")),
			core.WithSessionStart(appending("the second hook's message")),
		)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })

		var texts []string
		for _, rec := range sink.Records() {
			msg, ok := rec.(*core.MessageRecord)
			if !ok {
				continue
			}
			texts = append(texts, msg.Content[0].Text)
		}
		want := []string{"the first hook's message", "the second hook's message"}
		if !reflect.DeepEqual(texts, want) {
			t.Errorf("the store's messages = %v, want %v", texts, want)
		}
	})
}
