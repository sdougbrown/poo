package core_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// The delivery's message is its commit point: once the message record
// lands, the input has reached the model, and the input.delivered record
// that follows it only states that. A settle that begins between the two
// records must not undo the delivery.

// deliveryHoldSink holds the first message record that delivers an input
// until the test releases it.
//
// The held write accepts its record after the release even when the
// write's context has ended, which is the shape of a log write that had
// already started when the run settled.
type deliveryHoldSink struct {
	*recordingSink
	// entered is closed when the held write reaches the sink.
	entered chan struct{}
	// release lets the held write finish.
	release chan struct{}
	// once guards the hold.
	once sync.Once
}

// newDeliveryHoldSink builds a sink that holds one delivery's message.
func newDeliveryHoldSink() *deliveryHoldSink {
	return &deliveryHoldSink{
		recordingSink: &recordingSink{},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
}

// Append holds the first delivery message.
func (s *deliveryHoldSink) Append(ctx context.Context, rec core.Record) error {
	if m, ok := rec.(*core.MessageRecord); ok && m.InputID != "" {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.recordingSink.Append(ctx, rec)
}

// deliveredIDs returns the input ids the log's delivered records name.
func deliveredIDs(sink *recordingSink) []string {
	var out []string
	for _, rec := range sink.allRecords() {
		if d, ok := rec.(*core.InputDeliveredRecord); ok {
			out = append(out, d.InputID)
		}
	}
	return out
}

// deliveryMessages returns the log's message records that name an input.
func deliveryMessages(sink *recordingSink) []*core.MessageRecord {
	var out []*core.MessageRecord
	for _, m := range sink.messages() {
		if m.InputID != "" {
			out = append(out, m)
		}
	}
	return out
}

// deliveryEventIDs returns the input ids the session reported delivered.
func deliveryEventIDs(s *core.Session) []string {
	var out []string
	for _, ev := range s.Events() {
		if ev.Name != core.EventInputDelivered {
			continue
		}
		if id, ok := ev.Payload["input_id"].(string); ok {
			out = append(out, id)
		}
	}
	return out
}

// eventSeqs returns the sequence numbers of the named events, in the
// order the session published them.
func eventSeqs(s *core.Session, name core.EventName) []int64 {
	var out []int64
	for _, ev := range s.Events() {
		if ev.Name == name {
			out = append(out, ev.Seq)
		}
	}
	return out
}

// deliveredEvent returns the session's delivery event.
func deliveredEvent(s *core.Session) (core.Event, bool) {
	for _, ev := range s.Events() {
		if ev.Name == core.EventInputDelivered {
			return ev, true
		}
	}
	return core.Event{}, false
}

// waitingJobSession starts a run whose background job keeps it waiting.
func waitingJobSession(t *testing.T, tr core.ChatTransport, opts core.Options) (*core.Session, *pootest.JobTool) {
	t.Helper()
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")
	opts.Transport = tr
	opts.Tools = map[string]core.Tool{"job": tool}
	opts.ToolOrder = []string{"job"}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == core.StateWaiting })
	return s, tool
}

// deliveryTestOptions builds the options for a waiting run with a sink.
func deliveryTestOptions(t *testing.T, sink core.RecordSink, observers ...core.Observer) core.Options {
	t.Helper()
	opts := core.Options{
		Sink:         sink,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
		Observers:    observers,
	}
	return opts
}

// TestASteerWhoseMessageLandsDuringSettleIsDelivered covers the settle
// that begins between a steer's message and its delivered record. The
// message landed, so the input reached the model: it is delivered, not
// dropped, and the live view holds its message.
func TestASteerWhoseMessageLandsDuringSettleIsDelivered(t *testing.T) {
	sink := newDeliveryHoldSink()
	settling := make(chan struct{})
	obs := &eventObserver{event: core.EventRunSettling, seen: settling}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	s, _ := waitingJobSession(t, tr, deliveryTestOptions(t, sink, obs))

	sent := make(chan string, 1)
	go func() {
		id, err := s.Send("the steer token", core.Steer)
		if err != nil {
			t.Errorf("sending the steer: %v", err)
		}
		sent <- id
	}()
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the steer's message never reached the sink")
	}

	cancelled := make(chan struct{})
	go func() {
		s.Cancel("probe")
		close(cancelled)
	}()
	select {
	case <-settling:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never began settling")
	}
	close(sink.release)

	id := <-sent
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	<-cancelled

	if res.Reason != core.ReasonCancelled {
		t.Fatalf("the run settled %q, want cancelled", res.Reason)
	}
	if len(res.Detail.UndeliveredInput) != 0 {
		t.Errorf("the settle detail lists %+v, want no undelivered input: the message landed",
			res.Detail.UndeliveredInput)
	}
	if got := deliveredIDs(sink.recordingSink); len(got) != 1 || got[0] != id {
		t.Errorf("the log's delivered inputs are %v, want [%s]", got, id)
	}
	if n := sink.count("input.dropped"); n != 0 {
		t.Errorf("the log holds %d input.dropped records, want none", n)
	}
	msgs := deliveryMessages(sink.recordingSink)
	if len(msgs) != 1 || msgs[0].InputID != id {
		t.Fatalf("the log's delivery messages are %+v, want one for %s", msgs, id)
	}
	if got := deliveryEventIDs(s); len(got) != 1 || got[0] != id {
		t.Errorf("the session reported %v delivered, want [%s]", got, id)
	}
	found := false
	for _, m := range core.Messages(s) {
		if m.Text() == "the steer token" {
			found = true
		}
	}
	if !found {
		t.Error("the live view does not hold the steer's message")
	}
}

// TestAFollowUpWhoseMessageLandsDuringSettleIsDelivered covers the same
// settle for a follow-up, whose delivery the resumed drain writes after
// the natural finalization was abandoned for it.
func TestAFollowUpWhoseMessageLandsDuringSettleIsDelivered(t *testing.T) {
	sink := newDeliveryHoldSink()
	settling := make(chan struct{})
	obs := &eventObserver{event: core.EventRunSettling, seen: settling}
	hook := &blockingBeforeSettle{started: make(chan struct{}), release: make(chan struct{})}
	tr := scripted([]fakeResponse{
		{text: "the first answer"},
		{text: "the second answer"},
	})
	opts := deliveryTestOptions(t, sink, obs)
	opts.Transport = tr
	opts.BeforeSettle = []core.BeforeSettleHook{hook}
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-hook.started
	id, err := s.Send("the follow-up token", core.FollowUp)
	if err != nil {
		t.Fatalf("sending the follow-up: %v", err)
	}
	// The natural finalization is abandoned for the follow-up, and the
	// resumed drain writes its message.
	close(hook.release)
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the follow-up's message never reached the sink")
	}

	cancelled := make(chan struct{})
	go func() {
		s.Cancel("probe")
		close(cancelled)
	}()
	select {
	case <-settling:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never began settling")
	}
	close(sink.release)

	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	<-cancelled

	if res.Reason != core.ReasonCancelled {
		t.Fatalf("the run settled %q, want cancelled", res.Reason)
	}
	if len(res.Detail.UndeliveredInput) != 0 {
		t.Errorf("the settle detail lists %+v, want no undelivered input: the message landed",
			res.Detail.UndeliveredInput)
	}
	if got := deliveredIDs(sink.recordingSink); len(got) != 1 || got[0] != id {
		t.Errorf("the log's delivered inputs are %v, want [%s]", got, id)
	}
	if n := sink.count("input.dropped"); n != 0 {
		t.Errorf("the log holds %d input.dropped records, want none", n)
	}
	found := false
	for _, m := range core.Messages(s) {
		if m.Text() == "the follow-up token" {
			found = true
		}
	}
	if !found {
		t.Error("the live view does not hold the follow-up's message")
	}
	if got := deliveryEventIDs(s); len(got) != 1 || got[0] != id {
		t.Errorf("the session reported %v delivered, want [%s]", got, id)
	}
}

// TestAJobOrFeedWhoseMessageLandsDuringSettleIsNotRequeued covers the
// same settle for the session's own work coming back. The result reached
// the model, so it is not requeued and not delivered twice.
func TestAJobOrFeedWhoseMessageLandsDuringSettleIsNotRequeued(t *testing.T) {
	for _, tc := range []struct {
		name string
		// token is the text the delivered message carries.
		token string
		// held is the job or feed name a held record would carry if the
		// result were requeued.
		held string
		// queue puts the result on the session's queue. It may block
		// while the delivery's message is held.
		queue func(s *core.Session, tool *pootest.JobTool) error
	}{
		{
			name:  "job",
			token: "the job's output",
			held:  "j1",
			queue: func(s *core.Session, tool *pootest.JobTool) error {
				tool.Release()
				return nil
			},
		},
		{
			name:  "feed",
			token: "the feed token",
			held:  "feed:inbox",
			queue: func(s *core.Session, tool *pootest.JobTool) error {
				return core.QueueFeedInput(s, "inbox", "", "the feed token")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newDeliveryHoldSink()
			settling := make(chan struct{})
			obs := &eventObserver{event: core.EventRunSettling, seen: settling}
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{jobCall("one", true)}},
				{text: "the answer"},
			})
			opts := deliveryTestOptions(t, sink, obs)
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			s, tool := waitingJobSession(t, tr, opts)

			queued := make(chan error, 1)
			go func() { queued <- tc.queue(s, tool) }()
			select {
			case <-sink.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the result's message never reached the sink")
			}

			cancelled := make(chan struct{})
			go func() {
				s.Cancel("probe")
				close(cancelled)
			}()
			select {
			case <-settling:
			case <-time.After(5 * time.Second):
				t.Fatal("the run never began settling")
			}
			close(sink.release)

			if err := <-queued; err != nil {
				t.Fatalf("queueing the result: %v", err)
			}
			res, err := s.Wait(context.Background())
			if err != nil {
				t.Fatalf("waiting for the run: %v", err)
			}
			<-cancelled
			// The close is the end of the log: a result that was
			// requeued is held now.
			if err := s.Close(); err != nil {
				t.Fatalf("closing the session: %v", err)
			}

			if res.Reason != core.ReasonCancelled {
				t.Fatalf("the run settled %q, want cancelled", res.Reason)
			}
			if len(res.Detail.UndeliveredInput) != 0 {
				t.Errorf("the settle detail lists %+v, want no undelivered input",
					res.Detail.UndeliveredInput)
			}
			if got := deliveredIDs(sink.recordingSink); len(got) != 1 {
				t.Errorf("the log's delivered inputs are %v, want one", got)
			}
			if n := sink.count("input.dropped"); n != 0 {
				t.Errorf("the log holds %d input.dropped records, want none", n)
			}
			for _, rec := range sink.allRecords() {
				held, ok := rec.(*core.InputHeldRecord)
				if !ok {
					continue
				}
				for _, job := range held.Jobs {
					if job == tc.held {
						t.Errorf("the log held %q, want it delivered", job)
					}
				}
			}
			msgs := deliveryMessages(sink.recordingSink)
			if len(msgs) != 1 {
				t.Fatalf("the log holds %d delivery messages, want one: %+v", len(msgs), msgs)
			}
			if !strings.Contains(msgs[0].Content[0].Text, tc.token) {
				t.Errorf("the delivered message holds %q, want %q", msgs[0].Content[0].Text, tc.token)
			}
			if got := deliveryEventIDs(s); len(got) != 1 || got[0] != msgs[0].InputID {
				t.Errorf("the session reported %v delivered, want [%s]", got, msgs[0].InputID)
			}
		})
	}
}

// refusingDeliveredSink refuses the input.delivered record and accepts
// everything before it.
type refusingDeliveredSink struct {
	*recordingSink
}

// Append refuses the delivered record.
func (s *refusingDeliveredSink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == "input.delivered" {
		return errors.New("the store refused the delivered record")
	}
	return s.recordingSink.Append(ctx, rec)
}

// TestARefusedDeliveredRecordDoesNotUndoTheDelivery covers the store's
// refusal of the record that follows a landed message. The message is
// the delivery, so the input is not dropped and the restore reads its
// message once.
func TestARefusedDeliveredRecordDoesNotUndoTheDelivery(t *testing.T) {
	sink := &refusingDeliveredSink{recordingSink: &recordingSink{}}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	s, _ := waitingJobSession(t, tr, deliveryTestOptions(t, sink))

	id, err := s.Send("the refused steer token", core.Steer)
	if err != nil {
		t.Fatalf("sending the steer: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	if res.Reason != core.ReasonStoreError {
		t.Fatalf("the run settled %q, want store_error", res.Reason)
	}
	if !s.Broken() {
		t.Error("the session is not broken")
	}
	if len(res.Detail.UndeliveredInput) != 0 {
		t.Errorf("the settle detail lists %+v, want no undelivered input: the message landed",
			res.Detail.UndeliveredInput)
	}
	if n := sink.count("input.dropped"); n != 0 {
		t.Errorf("the log holds %d input.dropped records, want none", n)
	}
	if got := deliveredIDs(sink.recordingSink); len(got) != 0 {
		t.Errorf("the log holds delivered inputs %v, want none: the store refused the record", got)
	}
	if got := deliveryEventIDs(s); len(got) != 1 || got[0] != id {
		t.Errorf("the session reported %v delivered, want [%s] once", got, id)
	}
	msgs := deliveryMessages(sink.recordingSink)
	if len(msgs) != 1 || msgs[0].InputID != id {
		t.Fatalf("the log's delivery messages are %+v, want one for %s", msgs, id)
	}
	found := false
	for _, m := range core.Messages(s) {
		if m.Text() == "the refused steer token" {
			found = true
		}
	}
	if !found {
		t.Error("the live view does not hold the delivered message")
	}

	// A restore reads the message that landed once, and the missing
	// delivered record is the recovery's to complete.
	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	restored, _, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	defer restored.Close()
	count := 0
	for _, m := range core.Messages(restored) {
		count += strings.Count(m.Text(), "the refused steer token")
	}
	if count != 1 {
		t.Errorf("the restored view holds the steer %d times, want once", count)
	}
}

// TestACloseLetsADeliveryWhoseMessageLandedFinish covers the close that
// begins between a message and its delivered record: the message is
// before the close's fence, so the delivery finishes and the input is
// not dropped.
func TestACloseLetsADeliveryWhoseMessageLandedFinish(t *testing.T) {
	sink := newDeliveryHoldSink()
	settling := make(chan struct{})
	obs := &eventObserver{event: core.EventRunSettling, seen: settling}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	s, _ := waitingJobSession(t, tr, deliveryTestOptions(t, sink, obs))

	sent := make(chan string, 1)
	go func() {
		id, err := s.Send("the closing steer token", core.Steer)
		if err != nil {
			t.Errorf("sending the steer: %v", err)
		}
		sent <- id
	}()
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the steer's message never reached the sink")
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	// The close finalizes the run before it fences the writer, and the
	// finalization waits for the held message write.
	select {
	case <-settling:
	case <-time.After(5 * time.Second):
		t.Fatal("the close never began settling the run")
	}
	close(sink.release)

	id := <-sent
	if err := <-closed; err != nil {
		t.Fatalf("the close failed: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	if res.Reason != core.ReasonCancelled {
		t.Fatalf("the run settled %q, want cancelled", res.Reason)
	}
	if len(res.Detail.UndeliveredInput) != 0 {
		t.Errorf("the settle detail lists %+v, want no undelivered input",
			res.Detail.UndeliveredInput)
	}
	if got := deliveredIDs(sink.recordingSink); len(got) != 1 || got[0] != id {
		t.Errorf("the log's delivered inputs are %v, want [%s]", got, id)
	}
	if n := sink.count("input.dropped"); n != 0 {
		t.Errorf("the log holds %d input.dropped records, want none", n)
	}
}

// heldDeliveredSeam holds a delivery once its message is in the view and
// its event is published, so a test lets the run settle and the session
// close while the deliverer has not returned.
type heldDeliveredSeam struct {
	// entered is closed when the seam is reached.
	entered chan struct{}
	// release ends the hold.
	release chan struct{}
	// once guards the hold, so a later delivery is not held.
	once sync.Once
	// released guards the close of release, so a failure path and the
	// normal path both end the hold.
	released sync.Once
}

// newHeldDeliveredSeam returns a seam that holds the first delivery.
func newHeldDeliveredSeam() *heldDeliveredSeam {
	return &heldDeliveredSeam{entered: make(chan struct{}), release: make(chan struct{})}
}

// hold is the seam the session calls.
func (m *heldDeliveredSeam) hold() {
	m.once.Do(func() {
		close(m.entered)
		<-m.release
	})
}

// releaseHold ends the hold.
func (m *heldDeliveredSeam) releaseHold() {
	m.released.Do(func() { close(m.release) })
}

// TestAFollowUpsDeliveryIsReportedBeforeItsRunSettles covers the order of
// the stream a client reads to the end: a delivery that lands while the
// run settles is reported before that run's own run.settled. The close
// that follows the settled run therefore still holds the delivery.
//
// The message write is held until the run has begun settling, and the
// deliverer is held after its event until the run settled and the session
// closed: an event published after that step is not in the closed
// session's stream at all. A follow-up is delivered by the goroutine that
// drives the run, which the close does not wait for, so the hold can
// outlast the close.
func TestAFollowUpsDeliveryIsReportedBeforeItsRunSettles(t *testing.T) {
	sink := newDeliveryHoldSink()
	settling := make(chan struct{})
	obs := &eventObserver{event: core.EventRunSettling, seen: settling}
	hook := &blockingBeforeSettle{started: make(chan struct{}), release: make(chan struct{})}
	seam := newHeldDeliveredSeam()
	defer seam.releaseHold()
	tr := scripted([]fakeResponse{
		{text: "the first answer"},
		{text: "the second answer"},
	})
	opts := deliveryTestOptions(t, sink, obs)
	opts.Transport = tr
	opts.BeforeSettle = []core.BeforeSettleHook{hook}
	s := newTestSession(t, opts)
	defer core.SetDeliveredSeam(s, seam.hold)()

	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-hook.started
	id, err := s.Send("the follow-up token", core.FollowUp)
	if err != nil {
		t.Fatalf("sending the follow-up: %v", err)
	}
	// The natural finalization is abandoned for the follow-up, and the
	// resumed drain writes its message.
	close(hook.release)
	awaitSignal(t, sink.entered, "the follow-up's message at the sink")

	cancelled := make(chan struct{})
	go func() {
		s.Cancel("probe")
		close(cancelled)
	}()
	awaitSignal(t, settling, "the run to begin settling")
	close(sink.release)
	awaitSignal(t, seam.entered, "the follow-up's delivery")

	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	awaitSignal(t, cancelled, "the cancelled run")
	// The close ends the log and the bus with it, and the deliverer is
	// still held at the seam: the delivery has to be in the stream by
	// then, numbered before the settle.
	if err := s.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	seam.releaseHold()

	if got := deliveryEventIDs(s); len(got) != 1 || got[0] != id {
		t.Fatalf("the closed session reported %v delivered, want [%s]", got, id)
	}
	delivered := eventSeqs(s, core.EventInputDelivered)
	settled := eventSeqs(s, core.EventRunSettled)
	if len(delivered) != 1 || len(settled) != 1 {
		t.Fatalf("the stream holds %d deliveries and %d settled runs, want one of each",
			len(delivered), len(settled))
	}
	if delivered[0] > settled[0] {
		t.Errorf("the delivery took sequence %d, after the run's run.settled at %d",
			delivered[0], settled[0])
	}
}

// TestAJobOrFeedDeliveryIsReportedBeforeItsRunSettles covers the same
// order for the session's own work coming back.
//
// The deliverer is held after its event until the run has settled, so an
// event published after the delivery's finish step is numbered after the
// settle it belongs to, and a close that follows the run still holds it.
// A job's or a feed's delivery runs on the completion the close waits
// for, so the hold ends once the run settled: a seam held across the
// close would hold the close itself.
func TestAJobOrFeedDeliveryIsReportedBeforeItsRunSettles(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mode is the input mode the delivery event names.
		mode string
		// origin is the origin the delivery event names. Only a feed's
		// input carries one.
		origin string
		// queue puts the result on the session's queue. It may block
		// while the delivery's message is held.
		queue func(s *core.Session, tool *pootest.JobTool) error
	}{
		{
			name: "job",
			mode: "job",
			queue: func(s *core.Session, tool *pootest.JobTool) error {
				tool.Release()
				return nil
			},
		},
		{
			name:   "feed",
			mode:   "feed",
			origin: "feed:inbox",
			queue: func(s *core.Session, tool *pootest.JobTool) error {
				return core.QueueFeedInput(s, "inbox", "", "the feed token")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newDeliveryHoldSink()
			settling := make(chan struct{})
			obs := &eventObserver{event: core.EventRunSettling, seen: settling}
			seam := newHeldDeliveredSeam()
			defer seam.releaseHold()
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{jobCall("one", true)}},
				{text: "the answer"},
			})
			opts := deliveryTestOptions(t, sink, obs)
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			s, tool := waitingJobSession(t, tr, opts)
			defer core.SetDeliveredSeam(s, seam.hold)()

			queued := make(chan error, 1)
			go func() { queued <- tc.queue(s, tool) }()
			awaitSignal(t, sink.entered, "the result's message at the sink")

			cancelled := make(chan struct{})
			go func() {
				s.Cancel("probe")
				close(cancelled)
			}()
			awaitSignal(t, settling, "the run to begin settling")
			close(sink.release)
			awaitSignal(t, seam.entered, "the result's delivery")

			if _, err := s.Wait(context.Background()); err != nil {
				t.Fatalf("waiting for the run: %v", err)
			}
			awaitSignal(t, cancelled, "the cancelled run")
			seam.releaseHold()
			// A feed's input is delivered by the caller's own queue call,
			// so the hold ends with that call.
			if err := <-queued; err != nil {
				t.Fatalf("queueing the result: %v", err)
			}
			// The close is the end of the log: the delivery has to be in
			// it by then, numbered before the settle.
			if err := s.Close(); err != nil {
				t.Fatalf("closing the session: %v", err)
			}

			if got := deliveryEventIDs(s); len(got) != 1 {
				t.Fatalf("the closed session reported %v delivered, want one delivery", got)
			}
			delivered := eventSeqs(s, core.EventInputDelivered)
			settled := eventSeqs(s, core.EventRunSettled)
			if len(delivered) != 1 || len(settled) != 1 {
				t.Fatalf("the stream holds %d deliveries and %d settled runs, want one of each",
					len(delivered), len(settled))
			}
			if delivered[0] > settled[0] {
				t.Errorf("the delivery took sequence %d, after the run's run.settled at %d",
					delivered[0], settled[0])
			}
			ev, ok := deliveredEvent(s)
			if !ok {
				t.Fatal("the closed session reported no delivery event")
			}
			if ev.Payload["mode"] != tc.mode {
				t.Errorf("the delivery event names mode %v, want %q", ev.Payload["mode"], tc.mode)
			}
			origin, named := ev.Payload["origin"]
			if tc.origin == "" {
				if named {
					t.Errorf("the delivery event names origin %v, want none", origin)
				}
			} else if origin != tc.origin {
				t.Errorf("the delivery event names origin %v, want %q", origin, tc.origin)
			}
		})
	}
}
