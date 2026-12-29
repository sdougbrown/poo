package wire_test

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// newHubHarness starts a server on the shared hub, performing the
// handshake with the permission_answers capability, and returns the
// client that drives it.
func newHubHarness(t *testing.T, factory *testFactory, hub *wire.Hub) *harness {
	t.Helper()
	h := newHarnessOnHub(t, factory, wire.Bounds{AskBudget: 30 * time.Second}, hub)
	h.initialize()
	return h
}

func liveTestHub(t *testing.T) *wire.Hub {
	h := wire.NewHub()
	t.Cleanup(func() {
		_ = h.Close()
		if err := h.Wait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return h
}

func expectBusy(t *testing.T, h *harness, id string, attachments int, work core.ActiveWork) {
	t.Helper()
	_, err := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: id, IfIdle: true})
	if dataCode(err) != protocol.DataSessionBusy {
		t.Fatalf("want session_busy, got %v", err)
	}
	d := err.Data
	if d.Attachments == nil || *d.Attachments != attachments || d.Running == nil || *d.Running != work.Running || d.ActiveJobs == nil || *d.ActiveJobs != work.ActiveJobs || d.ActiveFeeds == nil || *d.ActiveFeeds != work.ActiveFeeds {
		t.Fatalf("wrong busy counts: %+v", d)
	}
	page := listPage(t, h, protocol.ListParams{LiveOnly: true})
	if len(page.Sessions) != 1 {
		t.Fatal(page)
	}
	r := page.Sessions[0]
	if r.SessionID != id || !r.Live || !r.Open || r.Attachments != attachments || r.Running != work.Running || r.ActiveJobs != work.ActiveJobs || r.ActiveFeeds != work.ActiveFeeds {
		t.Fatalf("after refusal: %+v", r)
	}
}

func TestHubIdleCloseProtectsClientsAndRuns(t *testing.T) {
	tr := newHeldRequestTransport(pootest.Turn{Text: "done"})
	f := newTestFactory(t, func() core.ChatTransport { return tr })
	hub := liveTestHub(t)
	a, b := newHubHarness(t, f, hub), newHubHarness(t, f, hub)
	id := createSession(t, a)
	expectBusy(t, b, id, 1, core.ActiveWork{})
	attach(t, b, id, 0)
	expectBusy(t, a, id, 2, core.ActiveWork{})
	if _, err := b.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	run := promptRun(t, a, id, "start")
	awaitSignal(t, tr.started, "run start")
	expectBusy(t, a, id, 1, core.ActiveWork{Running: true})
	close(tr.gate)
	a.awaitSettled(run.RunID)
	if _, err := a.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: id, IfIdle: true}); err != nil {
		t.Fatal(err)
	}
}

func TestHubIdleCloseRacesAttach(t *testing.T) {
	f := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	hub := liveTestHub(t)
	a, b := newHubHarness(t, f, hub), newHubHarness(t, f, hub)
	for range 50 {
		id := createSession(t, a)
		start := make(chan struct{})
		var closed, joined *protocol.Error
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_, closed = a.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: id, IfIdle: true})
		})
		wg.Go(func() {
			<-start
			_, joined = b.call(protocol.MethodSessionAttach, protocol.AttachParams{SessionID: id})
		})
		close(start)
		wg.Wait()
		if joined == nil {
			if dataCode(closed) != protocol.DataSessionBusy {
				t.Fatalf("attach succeeded, close: %v", closed)
			}
			expectBusy(t, b, id, 2, core.ActiveWork{})
			if _, err := a.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: id}); err != nil {
				t.Fatal(err)
			}
		} else if closed != nil || (dataCode(joined) != protocol.DataSessionClosed && dataCode(joined) != protocol.DataSessionNotFound) {
			t.Fatalf("attach: %v, close: %v", joined, closed)
		}
	}
}

// A service job outlives the run that started it.
type serviceJob struct{ *pootest.JobTool }

func (serviceJob) ClassifyBackground(raw json.RawMessage) (core.BackgroundIntent, error) {
	return core.BackgroundIntent{Effective: raw, Service: true}, nil
}

type workFactory struct {
	*testFactory
	opts    core.Options
	session chan *core.Session
}

func (f *workFactory) Create(ctx context.Context, p protocol.CreateParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	s, err := core.New(f.opts, core.WithObserver(env.Observer))
	if err != nil {
		return nil, nil, err
	}
	f.session <- s
	return s, &wire.Info{Mode: "ephemeral"}, nil
}

func TestHubDetachedWorkRequiresUnconditionalClose(t *testing.T) {
	for _, kind := range []string{"feed", "job"} {
		t.Run(kind, func(t *testing.T) {
			tr := pootest.NewTransport(pootest.Turn{Calls: []pootest.Call{{Name: "job", Arguments: json.RawMessage(`{"text":"hold","background":true}`)}}}, pootest.Turn{Text: "done"})
			f := newTestFactory(t, func() core.ChatTransport { return tr })
			wf := &workFactory{testFactory: f, session: make(chan *core.Session, 1), opts: core.Options{SessionID: "work", Model: f.model(), Transport: tr, WorkingDir: f.dir}}
			tool := pootest.NewJobTool("job", core.BackgroundAllowed)
			started, stopped := make(chan struct{}), make(chan struct{})
			if kind == "job" {
				wf.opts.Tools = map[string]core.Tool{"job": serviceJob{tool}}
				wf.opts.ToolOrder = []string{"job"}
			} else {
				wf.opts.Feeds = []core.FeedSpec{{Name: "source", Run: func(ctx context.Context, _ core.FeedIO) error {
					close(started)
					<-ctx.Done()
					close(stopped)
					return ctx.Err()
				}}}
			}
			hub := liveTestHub(t)
			a := newHarnessServed(t, wf, f, wire.Bounds{}, hub, nil, nil)
			a.initialize()
			control := newHubHarness(t, f, hub)
			id := createSession(t, a)
			s := awaitSignal(t, wf.session, "opening")
			var want core.ActiveWork
			if kind == "job" {
				run := promptRun(t, a, id, "start")
				awaitSignal(t, tool.Started(), "job")
				a.awaitSettled(run.RunID)
				want.ActiveJobs = 1
			} else {
				awaitSignal(t, started, "feed")
				want.ActiveFeeds = 1
			}
			if _, err := a.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: id}); err != nil {
				t.Fatal(err)
			}
			expectBusy(t, control, id, 0, want)
			if _, err := control.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: id}); err != nil {
				t.Fatal(err)
			}
			if kind == "feed" {
				awaitSignal(t, stopped, "feed cancellation")
			}
			if got := s.ActiveWork(); got != (core.ActiveWork{}) {
				t.Fatal(got)
			}
			if page := listPage(t, control, protocol.ListParams{LiveOnly: true}); len(page.Sessions) != 0 {
				t.Fatal(page)
			}
		})
	}
}

// handshake returns the handshake result the harness read.
func handshakeOf(t *testing.T, h *harness) protocol.InitializeResult {
	t.Helper()
	return h.initializeWithCaps(protocol.ClientCapabilities{PermissionAnswers: true})
}

// attach attaches the harness's client to a session and returns the
// attach's result.
func attach(t *testing.T, h *harness, sessionID string, afterSeq int64) protocol.AttachResult {
	t.Helper()
	raw, rerr := h.call(protocol.MethodSessionAttach, protocol.AttachParams{
		SessionID: sessionID,
		AfterSeq:  afterSeq,
	})
	if rerr != nil {
		t.Fatalf("the attach was refused: %v", rerr)
	}
	var result protocol.AttachResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decoding the attach result: %v", err)
	}
	return result
}

// eventsInOrder returns the sequence numbers of the session's events
// the harness has read, in the order they arrived.
func (h *harness) eventsInOrder(sessionID string) []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	var seqs []int64
	for _, evt := range h.all {
		if evt.SessionID == sessionID {
			seqs = append(seqs, evt.Seq)
		}
	}
	return seqs
}

// settledEvents returns how many run.settled events the harness read
// for the session.
func (h *harness) settledEvents(sessionID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, evt := range h.all {
		if evt.SessionID == sessionID && evt.Type == "run.settled" {
			n++
		}
	}
	return n
}

// awaitSettled waits until the harness reads the run.settled event for
// the run.
func (h *harness) awaitSettled(runID string) event {
	h.t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		h.mu.Lock()
		for _, evt := range h.all {
			if evt.Type == "run.settled" && evt.RunID == runID {
				h.mu.Unlock()
				return evt
			}
		}
		h.mu.Unlock()
		select {
		case <-h.events:
		case <-deadline:
			h.t.Fatalf("the server sent no run.settled for %s", runID)
		}
	}
}

// resolved waits for a permission/resolved notification and returns its
// params.
func (h *harness) resolved(t *testing.T) protocol.ResolvedParams {
	t.Helper()
	select {
	case params := <-h.resolutions:
		return params
	case <-time.After(30 * time.Second):
		t.Fatal("the server sent no permission/resolved")
	}
	return protocol.ResolvedParams{}
}

// Two connections attach to one session: both see the same events in
// sequence order, and either one can steer the run and answer an ask.
func TestTwoConnectionsAttachToOneSession(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	// The handshake announces the attach capability: the harness's
	// initialize answer is read back through a second handshake, which
	// the server answers with its frozen negotiation.
	caps := handshakeOf(t, h1)
	if !caps.Capabilities.Attach {
		t.Error("the handshake did not announce capabilities.attach")
	}

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	// The run starts on the first connection; both read its events.
	runID := startRun(t, h1, sessionID)
	transport.waitStarted(t)
	transport.release()
	h1.awaitSettled(runID)
	h2.awaitSettled(runID)

	seqs1 := h1.eventsInOrder(sessionID)
	seqs2 := h2.eventsInOrder(sessionID)
	if len(seqs1) == 0 {
		t.Fatal("the first connection read no events")
	}
	if strings.Join(intsOf(seqs1), ",") != strings.Join(intsOf(seqs2), ",") {
		t.Errorf("the connections read %v and %v, want the same events in order", seqs1, seqs2)
	}
	for i, seq := range seqs1 {
		if i > 0 && seq <= seqs1[i-1] {
			t.Fatalf("the events arrived out of order: %v", seqs1)
		}
	}
}

// A connection that drops mid-run reattaches with its last sequence
// number and receives exactly the events it missed; the run never
// stopped.
func TestAReattachReceivesTheMissedEvents(t *testing.T) {
	transport := newHeldRequestTransport(pootest.Turn{Text: "done", Finish: "stop"})
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	// The run holds at the transport: both connections read its start.
	runID := startRun(t, h1, sessionID)
	transport.waitStarted(t)
	start1 := h1.event("run.started")
	h2.event("run.started")

	// The second connection drops mid-run. The run never noticed: it
	// still holds at the transport, and the hub holds its session.
	h2.stop()

	// A third connection attaches with the cursor of the last event it
	// held — the run's start — and receives exactly the events after
	// it: none yet, because the run is still held.
	h3 := newHubHarness(t, factory, hub)
	attach(t, h3, sessionID, start1.Seq)

	// The run settles; the connections attached at the time read the
	// rest.
	transport.release()
	h1.awaitSettled(runID)
	h3.awaitSettled(runID)

	// The reattach read only the events after its cursor, in order, and
	// every one of them: the sequences it holds are exactly the first
	// connection's above the cursor, so an off-by-one at the replay's
	// boundary cannot pass as a gap.
	missed := h3.eventsInOrder(sessionID)
	if len(missed) == 0 {
		t.Fatal("the reattach received no events")
	}
	live := h1.eventsInOrder(sessionID)
	above := make([]string, 0, len(live))
	for _, seq := range live {
		if seq > start1.Seq {
			above = append(above, strconv.FormatInt(seq, 10))
		}
	}
	if strings.Join(intsOf(missed), ",") != strings.Join(above, ",") {
		t.Errorf("the reattach read %v, want exactly %v", missed, above)
	}
	for i := 1; i < len(missed); i++ {
		if missed[i] <= missed[i-1] {
			t.Fatalf("the reattach read the events out of order: %v", missed)
		}
	}
	if h1.settledEvents(sessionID) == 0 {
		t.Error("the run never settled for the first connection")
	}
}

// Closing the last attachment does not close the session; a
// session/close from any attachment does.
func TestClosingTheLastAttachmentDoesNotCloseTheSession(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	// Both attachments detach.
	if _, rerr := h1.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the detach was refused: %v", rerr)
	}
	h2.stop()

	// The session is still served: a new connection attaches to it.
	h3 := newHubHarness(t, factory, hub)
	if _, rerr := h3.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the get after the detach was refused: %v", rerr)
	}
	attach(t, h3, sessionID, 0)
	if got := factory.releasedSessions(); got != 0 {
		t.Errorf("the factory released %d sessions, want none", got)
	}

	// A close from any attachment closes the session for everyone.
	if _, rerr := h3.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the close was refused: %v", rerr)
	}
	if got := factory.releasedSessions(); got != 1 {
		t.Errorf("the factory released %d sessions after the close, want 1", got)
	}
	if _, rerr := h3.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID}); rerr == nil {
		t.Error("the get after the close was answered, want session_not_found")
	}
}

// An ask reaches two attachments; the first answer wins and the other
// receives a resolution notification.
func TestTheFirstAnswerWinsAcrossAttachments(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	startRun(t, h1, sessionID)

	_, ask1 := theAsk(t, h1)
	req2, ask2 := theAsk(t, h2)
	if ask1.AskID != ask2.AskID {
		t.Fatalf("the attachments read different asks: %q and %q", ask1.AskID, ask2.AskID)
	}

	// The second connection answers first: its answer wins.
	h2.answerWith(req2, map[string]any{"decision": "allow"})
	resolution := h1.resolved(t)
	if resolution.AskID != ask1.AskID {
		t.Errorf("the resolution names ask %q, want %q", resolution.AskID, ask1.AskID)
	}
	if resolution.Decision != protocol.DecisionAllow {
		t.Errorf("the resolution says %q, want allow", resolution.Decision)
	}

	// An attachment that only consumes run events can still retire its prompt.
	answered := h1.event("permission.answered")
	if answered.SessionID != sessionID || answered.Fields["ask_id"] != ask1.AskID || answered.Fields["decision"] != protocol.DecisionAllow {
		t.Errorf("the losing attachment received the wrong permission event: %+v", answered)
	}

	// The run carries on and settles, on both connections: the winning
	// allow is the decision the run applied, so the tool ran and its
	// result says so.
	result := h1.event("tool.result")
	if result.Fields["outcome"] != "ok" {
		t.Errorf("the tool's outcome = %v, want ok", result.Fields["outcome"])
	}
	h1.event("run.settled")
	h2.event("run.settled")
}

// A client that attaches while an ask is pending receives the ask on
// attach.
func TestAnAttachDuringAPendingAskReceivesTheAsk(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	startRun(t, h1, sessionID)

	// The run reaches the ask and waits on it: the pending ask is what
	// holds the run, and the first connection holds the prompt.
	_, ask1 := theAsk(t, h1)

	// A second connection attaches now and receives the pending ask
	// after the replay.
	attach(t, h2, sessionID, 0)
	req2, ask2 := theAsk(t, h2)
	if ask2.AskID != ask1.AskID {
		t.Errorf("the attached connection read ask %q, want the pending %q", ask2.AskID, ask1.AskID)
	}

	// The attached connection answers; the run carries on and settles
	// for both.
	h2.answerWith(req2, map[string]any{"decision": "allow"})
	h1.event("tool.result")
	h1.event("run.settled")
	h2.event("run.settled")
}

// An after_seq older than the retained buffer returns the reset result,
// which names the two methods that rebuild the view.
func TestAnAttachBeforeTheRetainedBufferResets(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	// A run settles, so the opening holds events.
	runID := startRun(t, h1, sessionID)
	h1.awaitSettled(runID)

	// The cursor the test names is far below the buffer's floor of zero.
	// The buffer holds everything here, so the reset is forced by naming
	// a cursor below the floor: the floor starts at zero, and a
	// negative cursor is below it.
	_, rerr := h1.call(protocol.MethodSessionAttach, protocol.AttachParams{
		SessionID: sessionID,
		AfterSeq:  -1,
	})
	if rerr == nil {
		t.Fatal("the attach was answered, want the reset")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataAttachReset {
		t.Fatalf("the attach failed with %v, want %s", rerr, protocol.DataAttachReset)
	}
	if !strings.Contains(rerr.Message, "session/history") || !strings.Contains(rerr.Message, "session/live_state") {
		t.Errorf("the reset message is %q, want it to name session/history and session/live_state", rerr.Message)
	}
}

// A nil-hub Serve closes its sessions at EOF, the way `poo serve` does.
func TestANilHubServeClosesItsSessionsAtEOF(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	startRun(t, h, sessionID)
	transport.waitStarted(t)

	h.closeInput()
	if err := h.wait(); err != nil {
		t.Errorf("the server reported %v, want no failure", err)
	}
	if got := factory.releasedSessions(); got != 1 {
		t.Errorf("the factory released %d sessions at EOF, want 1", got)
	}
}

func TestANilHubServeReturnsCloseErrorAtEOF(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	failure := errors.New("flush failed at EOF")
	factory.flushErr = failure
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()
	createSession(t, h)
	h.closeInput()
	if err := h.wait(); !errors.Is(err, failure) {
		t.Errorf("Serve = %v, want %v", err, failure)
	}
	if got := factory.releasedSessions(); got != 1 {
		t.Errorf("Serve released %d sessions at EOF, want 1", got)
	}
}

// A nil-hub server answers session/attach with method_not_found and
// announces no attach capability, so a client knows the session does
// not outlive the connection.
func TestANilHubServeHasNoAttachSurface(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	result := h.initialize()
	if result.Capabilities.Attach {
		t.Error("the handshake announced capabilities.attach without a hub")
	}
	sessionID := createSession(t, h)
	_, rerr := h.call(protocol.MethodSessionAttach, protocol.AttachParams{SessionID: sessionID})
	if rerr == nil {
		t.Fatal("the attach was answered, want method_not_found")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
		t.Errorf("the attach failed with %v, want method_not_found", rerr)
	}
}

// Closing the hub releases every session it serves, a second close is
// safe, and the closed hub refuses to serve or take sessions.
func TestClosingTheHubReleasesItsSessions(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	if err := hub.Close(); !errors.Is(err, core.ErrCloseInProgress) {
		t.Fatalf("starting hub close: %v, want ErrCloseInProgress", err)
	}
	if err := hub.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the hub to close: %v", err)
	}
	if got := factory.releasedSessions(); got != 1 {
		t.Errorf("the close released %d sessions, want 1", got)
	}
	if err := hub.Close(); err != nil {
		t.Fatalf("closing the hub again: %v", err)
	}
	if got := factory.releasedSessions(); got != 1 {
		t.Errorf("the second close released %d sessions, want none more", got)
	}
	if _, rerr := h1.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID}); rerr == nil {
		t.Error("the get on the closed hub was answered, want a refusal")
	}
	if _, rerr := h2.call(protocol.MethodSessionAttach, protocol.AttachParams{SessionID: sessionID}); rerr == nil {
		t.Error("the attach on the closed hub was answered, want a refusal")
	}
	// A create on the closed hub is refused rather than re-registering
	// the session: nothing is left that a later close would fail to
	// release.
	if _, rerr := h1.call(protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: h1.factory.dir}); rerr == nil {
		t.Error("the create on the closed hub was answered, want a refusal")
	}
	if got := factory.releasedSessions(); got != 1 {
		t.Errorf("the closed hub holds %d released sessions, want 1", got)
	}
}

// A session/load of a session the hub holds is an attach: the load
// reuses the opening the create built, and the loaded connection sees
// the same live events.
func TestALoadOfALiveSessionAttaches(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	raw, rerr := h2.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("the load was refused: %v", rerr)
	}
	var loaded protocol.SessionInfo
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatalf("decoding the load result: %v", err)
	}
	if loaded.SessionID != sessionID {
		t.Errorf("the load names the session %q, want %q", loaded.SessionID, sessionID)
	}
	if got := factory.releasedSessions(); got != 0 {
		t.Errorf("the factory released %d sessions, want none: the opening is reused", got)
	}

	// The loaded connection is attached to the live opening: a run the
	// first connection starts settles for it too.
	runID := startRun(t, h1, sessionID)
	transport.waitStarted(t)
	transport.release()
	h1.awaitSettled(runID)
	h2.awaitSettled(runID)
}

// An attach of a load-opened session carries the load's history
// boundary: both answers name one past the records the opening
// recovered, whichever path opened it — not the replay buffer's tail,
// which moves past the boundary as events arrive.
func TestAnAttachOfALoadedSessionCarriesTheLoadBoundary(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHarnessOnHub(t, factory, wire.Bounds{}, hub)
	h2.initializeWithCaps(protocol.ClientCapabilities{PermissionAnswers: true, LiveState: true})

	sessionID := createSession(t, h1)
	// A run settles, so the replay buffer's tail moves past the opening's
	// boundary: the two were confused before the boundary was the
	// opening's own.
	runID := startRun(t, h1, sessionID)
	h1.awaitSettled(runID)

	raw, rerr := h2.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("the load was refused: %v", rerr)
	}
	var loaded protocol.SessionInfo
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatalf("decoding the load result: %v", err)
	}
	result := attach(t, h2, sessionID, 0)
	if result.HistoryBeforeSeq != loaded.HistoryBeforeSeq {
		t.Errorf("the attach boundary is %d, want the load's %d", result.HistoryBeforeSeq, loaded.HistoryBeforeSeq)
	}
}

// Events beyond the buffer's budget are evicted: an attach below the
// evicted tail is a reset, and an attach at the floor replays only the
// retained events.
func TestAnAttachBelowTheEvictedTailResets(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	hub := liveTestHub(t)
	h1 := newHarnessOnHub(t, factory, wire.Bounds{ReplayMessages: 2}, hub)
	h1.initialize()

	sessionID := createSession(t, h1)
	// Settled runs push the buffer past its budget of two events.
	for i := 0; i < 3; i++ {
		runID := startRun(t, h1, sessionID)
		h1.awaitSettled(runID)
	}

	h2 := newHubHarness(t, factory, hub)
	_, rerr := h2.call(protocol.MethodSessionAttach, protocol.AttachParams{SessionID: sessionID, AfterSeq: 0})
	if rerr == nil {
		t.Fatal("the attach below the evicted tail was answered, want the reset")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataAttachReset {
		t.Fatalf("the attach failed with %v, want %s", rerr, protocol.DataAttachReset)
	}
	// The reset names the sequence the retained events start at; an
	// attach at the floor is not a reset, and replays only what the
	// buffer still holds.
	match := regexp.MustCompile(`from sequence (\d+) up`).FindStringSubmatch(rerr.Message)
	if match == nil {
		t.Fatalf("the reset message is %q, want it to name the retained floor", rerr.Message)
	}
	floor, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		t.Fatalf("parsing the floor from %q: %v", rerr.Message, err)
	}
	floor-- // the message names one past the floor
	result := attach(t, h2, sessionID, floor)
	if result.Replayed != 2 {
		t.Errorf("the attach at the floor replayed %d events, want the 2 the buffer retains", result.Replayed)
	}
	for _, seq := range h2.eventsInOrder(sessionID) {
		if seq <= floor {
			t.Errorf("the attach at the floor replayed event %d, want only events above %d", seq, floor)
		}
	}
}

func TestLiveLoadResetRecoveryNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		client, server bool
	}{
		{"negotiated", true, true},
		{"client omits live_state", false, true},
		{"server omits live_state", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := permissionFactory(t, func() core.ChatTransport {
				return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
			})
			factory.disableLiveState = !tc.server
			hub := liveTestHub(t)
			owner := newHarnessOnHub(t, factory, wire.Bounds{ReplayMessages: 2}, hub)
			owner.initialize()
			sessionID := createSession(t, owner)
			owner.awaitSettled(startRun(t, owner, sessionID))

			joiner := newHarnessOnHub(t, factory, wire.Bounds{QueueMessages: 2}, hub)
			negotiated := tc.client && tc.server
			if init := joiner.initializeWithCaps(protocol.ClientCapabilities{LiveState: tc.client}); init.Capabilities.LiveState != negotiated {
				t.Fatalf("negotiated live_state = %t, want %t", init.Capabilities.LiveState, negotiated)
			}
			_, err := joiner.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: sessionID})
			if err == nil || err.Data == nil || err.Data.Code != protocol.DataAttachReset {
				t.Fatalf("live load = %v, want attach_reset", err)
			}
			recovery := err.Data.Recovery
			if (recovery != nil) != negotiated || recovery != nil && recovery.Cause != protocol.AttachReplayOverflow {
				t.Fatalf("recovery = %+v, negotiated live_state = %t", recovery, negotiated)
			}
			if seqs := joiner.eventsInOrder(sessionID); len(seqs) != 0 {
				t.Fatalf("live load sent partial replay: %v", seqs)
			}
			_, err = joiner.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID})
			if err == nil || err.Data == nil || err.Data.Code != protocol.DataNotAttached {
				t.Fatalf("detach after refusal = %v, want not_attached", err)
			}
		})
	}
}

// The replay buffer's byte budget bites on its own: a session whose
// events exceed the byte budget while the message budget would hold
// them still evicts, and an attach below the evicted tail is a reset.
func TestAnAttachBelowTheByteBudgetResets(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	hub := liveTestHub(t)
	// The message budget holds plenty; the bytes decide.
	h1 := newHarnessOnHub(t, factory, wire.Bounds{ReplayMessages: 100, ReplayBytes: 400}, hub)
	h1.initialize()

	sessionID := createSession(t, h1)
	for i := 0; i < 3; i++ {
		runID := startRun(t, h1, sessionID)
		h1.awaitSettled(runID)
	}

	h2 := newHubHarness(t, factory, hub)
	_, rerr := h2.call(protocol.MethodSessionAttach, protocol.AttachParams{SessionID: sessionID, AfterSeq: 0})
	if rerr == nil {
		t.Fatal("the attach below the byte-evicted tail was answered, want the reset")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataAttachReset {
		t.Fatalf("the attach failed with %v, want %s", rerr, protocol.DataAttachReset)
	}
	// The attach at the floor replays the retained tail: at least one
	// event, and none below the floor the reset named.
	match := regexp.MustCompile(`from sequence (\d+) up`).FindStringSubmatch(rerr.Message)
	if match == nil {
		t.Fatalf("the reset message is %q, want it to name the retained floor", rerr.Message)
	}
	floor, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		t.Fatalf("parsing the floor from %q: %v", rerr.Message, err)
	}
	floor-- // the message names one past the floor
	result := attach(t, h2, sessionID, floor)
	if result.Replayed == 0 {
		t.Error("the attach at the floor replayed nothing, want the retained tail")
	}
	for _, seq := range h2.eventsInOrder(sessionID) {
		if seq <= floor {
			t.Errorf("the attach at the floor replayed event %d, want only events above %d", seq, floor)
		}
	}
}

// Two attachments' live-state pumps are their own: a detach ends one
// pump and the other attachment's invalidations keep arriving.
func TestALiveStatePumpSurvivesAnotherAttachmentsDetach(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	var sess *core.Session
	factory.onCreateSession = func(s *core.Session) { sess = s }
	hub := liveTestHub(t)
	start := func() *harness {
		h := newHarnessOnHub(t, factory, wire.Bounds{}, hub)
		h.initializeWithCaps(protocol.ClientCapabilities{PermissionAnswers: true, LiveState: true})
		return h
	}
	h1 := start()
	h2 := start()

	sessionID := createSession(t, h1)
	opening := attach(t, h2, sessionID, 0).Opening

	// A revision both attachments' pumps invalidate for.
	if err := sess.SetReasoning("high"); err != nil {
		t.Fatalf("the publication was refused: %v", err)
	}
	awaitHint(t, h1, sessionID, opening, 1)
	awaitHint(t, h2, sessionID, opening, 1)

	// One attachment detaches; the other's pump carries on.
	if _, rerr := h2.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the detach was refused: %v", rerr)
	}
	if err := sess.SetReasoning("low"); err != nil {
		t.Fatalf("the publication was refused: %v", err)
	}
	awaitHint(t, h1, sessionID, opening, 2)
}

// A detach of a session the connection never attached to is refused:
// the client learns its own bookkeeping is wrong.
func TestADetachOfASessionTheConnectionNeverAttachedIsRefused(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	_, rerr := h2.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID})
	if rerr == nil {
		t.Fatal("the detach was answered, want not_attached")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataNotAttached {
		t.Fatalf("the detach failed with %v, want %s", rerr, protocol.DataNotAttached)
	}
}

// An attach of a closing session is refused: the close holds the
// store's release, and the window — the session is marked closing, its
// records not yet released — is where a third connection arrives.
func TestAnAttachOfAClosingSessionIsRefused(t *testing.T) {
	releaseEntered := make(chan struct{})
	releaseProceed := make(chan struct{})
	var proceedOnce sync.Once
	proceed := func() { proceedOnce.Do(func() { close(releaseProceed) }) }
	defer proceed()
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	var releaseOnce sync.Once
	factory.onRelease = func() {
		releaseOnce.Do(func() {
			close(releaseEntered)
			<-releaseProceed
		})
	}
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)

	closeDone := make(chan error, 1)
	go func() {
		_, rerr := h1.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: sessionID})
		var err error
		if rerr != nil {
			err = rerr
		}
		closeDone <- err
	}()
	<-releaseEntered

	// The close holds the store's release: the session is closing, and
	// a connection that attaches now is refused rather than left
	// attached to a dying opening.
	_, rerr := h2.call(protocol.MethodSessionAttach, protocol.AttachParams{SessionID: sessionID})
	if rerr == nil {
		t.Fatal("the attach of a closing session was answered, want session_closed")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataSessionClosed {
		t.Fatalf("the attach failed with %v, want %s", rerr, protocol.DataSessionClosed)
	}
	proceed()
	if err := <-closeDone; err != nil {
		t.Fatalf("the close failed: %v", err)
	}
}

func TestSubmissionsDuringClosingWindowAreRefused(t *testing.T) {
	releaseEntered := make(chan struct{})
	releaseProceed := make(chan struct{})
	var proceedOnce sync.Once
	proceed := func() { proceedOnce.Do(func() { close(releaseProceed) }) }
	defer proceed()
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	var releaseOnce sync.Once
	factory.onRelease = func() {
		releaseOnce.Do(func() {
			close(releaseEntered)
			<-releaseProceed
		})
	}
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	closeDone := make(chan error, 1)
	go func() {
		_, rerr := h1.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: sessionID})
		var err error
		if rerr != nil {
			err = rerr
		}
		closeDone <- err
	}()
	<-releaseEntered

	for _, tc := range []struct {
		name   string
		method string
		params any
	}{
		{"run/prompt", protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "hi"}},
		{"run/message", protocol.MethodRunMessage, protocol.MessageParams{SessionID: sessionID, Text: "hi"}},
		{"session/resume_run", protocol.MethodSessionResumeRun, protocol.ResumeRunParams{SessionID: sessionID}},
	} {
		_, rerr := h2.call(tc.method, tc.params)
		if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataSessionClosed {
			t.Errorf("%s during closing window = %v, want %s", tc.name, rerr, protocol.DataSessionClosed)
		}
	}

	proceed()
	if err := <-closeDone; err != nil {
		t.Fatalf("the close failed: %v", err)
	}
}

// A forked session's asks reach every attachment: the fork is served
// like a loaded session, and the fanout the create and the load build
// is the one the fork builds too.
func TestAForkedSessionsAskReachesItsAttachments(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	// The source settles one turn, so the fork's cut has a turn to fall
	// on.
	sessionID := createSession(t, h1)
	startRun(t, h1, sessionID)
	req, _ := theAsk(t, h1)
	h1.answerWith(req, map[string]any{"decision": "allow"})
	h1.event("tool.result")
	h1.event("run.settled")

	raw, rerr := h1.call(protocol.MethodSessionFork, protocol.ForkParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("the fork was refused: %v", rerr)
	}
	var forked protocol.SessionInfo
	if err := json.Unmarshal(raw, &forked); err != nil {
		t.Fatalf("decoding the fork result: %v", err)
	}

	// A connection attaches to the forked session, and the run the fork
	// starts asks it: the fork's fanout is the create's and the load's.
	attach(t, h2, forked.SessionID, 0)
	startRun(t, h1, forked.SessionID)
	_, ask1 := theAsk(t, h1)
	req2, ask2 := theAsk(t, h2)
	if ask2.AskID != ask1.AskID {
		t.Fatalf("the attachments read different asks: %q and %q", ask1.AskID, ask2.AskID)
	}
	h2.answerWith(req2, map[string]any{"decision": "allow"})
	result := h1.event("tool.result")
	if result.Fields["outcome"] != "ok" {
		t.Errorf("the tool's outcome = %v, want ok", result.Fields["outcome"])
	}
	h1.event("run.settled")
	h2.event("run.settled")
}

// An ask no attachment answers ends at the budget: every attachment
// hears the fallback resolution, and the run carries on to the
// fallback's outcome.
func TestAFanoutAskTimeoutResolvesEveryAttachment(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	hub := liveTestHub(t)
	start := func() *harness {
		h := newHarnessOnHub(t, factory, wire.Bounds{AskBudget: 100 * time.Millisecond}, hub)
		h.initialize()
		return h
	}
	h1 := start()
	h2 := start()

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	runID := startRun(t, h1, sessionID)
	_, ask1 := theAsk(t, h1)
	_, ask2 := theAsk(t, h2)
	if ask2.AskID != ask1.AskID {
		t.Fatalf("the attachments read different asks: %q and %q", ask1.AskID, ask2.AskID)
	}

	// Neither answers: the budget ends the ask for both, and the
	// resolution names no answerer.
	r1 := h1.resolved(t)
	r2 := h2.resolved(t)
	if r1.AskID != ask1.AskID || r2.AskID != ask1.AskID {
		t.Errorf("the resolutions name %q and %q, want the ask %q", r1.AskID, r2.AskID, ask1.AskID)
	}
	if r1.Decision != protocol.DecisionFallback || r2.Decision != protocol.DecisionFallback {
		t.Errorf("the resolutions say %q and %q, want the fallback", r1.Decision, r2.Decision)
	}
	if r1.Answered != "" || r2.Answered != "" {
		t.Errorf("the resolutions name answerers %q and %q, want none", r1.Answered, r2.Answered)
	}

	// The run carries on: the fallback denied the call, and the run
	// settles on both connections.
	settled := h1.awaitSettled(runID)
	if settled.Reason != "end_turn" {
		t.Errorf("the run settled %q, want end_turn", settled.Reason)
	}
	result := h1.event("tool.result")
	if result.Fields["outcome"] != "denied" {
		t.Errorf("the tool's outcome = %v, want denied", result.Fields["outcome"])
	}
	h2.awaitSettled(runID)
	h2.event("tool.result")
}

// A session no connection is attached to streams to no one: its events
// reach only its attachments, never the hub's other connections.
func TestASessionWithNoAttachmentsStreamsToNoOne(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	// The opening's attachment ends; the session lives on unattached.
	if _, rerr := h1.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the detach was refused: %v", rerr)
	}

	// The run settles for the connection that named the session; the
	// connection that never attached reads nothing of it.
	runID := startRun(t, h1, sessionID)
	transport.waitStarted(t)
	transport.release()
	awaitSettledDetached(t, h1, sessionID, runID)
	if got := len(h2.eventsInOrder(sessionID)); got != 0 {
		t.Errorf("the unattached connection read %d events of the session, want none", got)
	}
}

// An ask for a session no one is attached to defers at once: the run
// carries on to the fallback outcome, and no connection that never
// attached is asked.
func TestAnAskWithNoAttachmentsDefers(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHubHarness(t, factory, hub)

	sessionID := createSession(t, h1)
	if _, rerr := h1.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the detach was refused: %v", rerr)
	}

	runID := startRun(t, h1, sessionID)
	awaitSettledDetached(t, h1, sessionID, runID)

	// The run's events went to no one live: the connection that never
	// attached was asked nothing. The events the run did record are the
	// buffer's, so a connection attaching now replays the fallback's
	// outcome.
	h2.mu.Lock()
	got := len(h2.asks)
	h2.mu.Unlock()
	if got != 0 {
		t.Errorf("the unattached connection was asked %d times, want none", got)
	}
	attach(t, h2, sessionID, 0)
	outcome := h2.event("tool.result")
	if outcome.Fields["outcome"] != "denied" {
		t.Errorf("the tool's outcome = %v, want denied", outcome.Fields["outcome"])
	}
}

// awaitSettledDetached waits for a run to settle through run/inspect:
// the settle a detached connection cannot hear, since the session's
// events reach its attachments only.
func awaitSettledDetached(t *testing.T, h *harness, sessionID, runID string) {
	t.Helper()
	raw, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{
		SessionID: sessionID,
		Wait:      &protocol.InspectWait{Until: "settled", RunID: runID, TimeoutMS: 30000},
	})
	if rerr != nil {
		t.Fatalf("the inspect was refused: %v", rerr)
	}
	var result protocol.InspectResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decoding the inspect result: %v", err)
	}
	if result.TimedOut || result.Settled == nil {
		t.Fatalf("the run %s never settled: timed_out=%v", runID, result.TimedOut)
	}
}

// An extension event for a session another connection opened is found
// through the hub and delivered to the attachments: the sending
// connection holds no session of its own, and the fan-out reaches the
// opening's attachments.
func TestAnExtensionEventReachesTheHubSAttachments(t *testing.T) {
	transport := newBlockingTransport()
	factory := permissionFactory(t, func() core.ChatTransport { return transport })
	hub := liveTestHub(t)
	ext := &emittingExtension{}
	h1 := newHarnessFull(t, factory, wire.Bounds{}, hub, nil)
	h2 := newHarnessFull(t, factory, wire.Bounds{}, hub, ext)
	h1.initialize()
	h2.initialize()

	sessionID := createSession(t, h1)
	ext.sessionID = sessionID

	// The extension on the second connection sends an event for the
	// session the first connection opened: the sender holds no
	// attachment, so its own map holds nothing and the lookup falls
	// back to the hub, and the event reaches the opening's attachments.
	if _, rerr := h2.call("test/emit", map[string]any{}); rerr != nil {
		t.Fatalf("the emit was refused: %v", rerr)
	}
	evt := h1.event("test.extension")
	if evt.SessionID != sessionID {
		t.Errorf("the event names the session %q, want %q", evt.SessionID, sessionID)
	}
}

// A connection that did not negotiate permission_answers is never
// asked: the ask goes to the capable attachments alone, and a session
// whose attachments all lack the capability defers at once.
func TestAnAttachWithoutTheCapabilityIsNeverAsked(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	hub := liveTestHub(t)
	h1 := newHubHarness(t, factory, hub)
	h2 := newHarnessOnHub(t, factory, wire.Bounds{}, hub)
	h2.initializeWithCaps(protocol.ClientCapabilities{})

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	// A pending ask reaches the capable attachment alone; the run
	// settles, and the connection that declared nothing never saw it.
	startRun(t, h1, sessionID)
	req, _ := theAsk(t, h1)
	h1.answerWith(req, map[string]any{"decision": "allow"})
	h1.event("run.settled")
	h2.mu.Lock()
	got := len(h2.asks)
	h2.mu.Unlock()
	if got != 0 {
		t.Errorf("the connection without the capability was asked %d times, want none", got)
	}

	// A session whose attachments all lack the capability defers at
	// once: no ask is delivered, and the fallback denies the call.
	sessionID2 := createSession(t, h2)
	runID := startRun(t, h2, sessionID2)
	settled := h2.awaitSettled(runID)
	if settled.Reason != "end_turn" {
		t.Errorf("the run settled %q, want end_turn", settled.Reason)
	}
	h2.mu.Lock()
	denied := false
	for _, evt := range h2.all {
		if evt.SessionID == sessionID2 && evt.Type == "tool.result" && evt.Fields["outcome"] == "denied" {
			denied = true
		}
	}
	got = len(h2.asks)
	h2.mu.Unlock()
	if !denied {
		t.Error("the fallback never denied the call")
	}
	if got != 0 {
		t.Errorf("the connection without the capability was asked %d times, want none", got)
	}
}

// Two attachments' view lines are their own: one connection's update
// coalesces onto its own line and never the other's, and a detach
// retires only the line of the connection that detached.
func TestViewLinesArePerAttachment(t *testing.T) {
	factory := permissionFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	hub := liveTestHub(t)
	host1, host2 := newFakeHost(), newFakeHost()
	h1 := newHarnessFullView(t, factory, wire.Bounds{}, hub, nil, host1.build)
	h2 := newHarnessFullView(t, factory, wire.Bounds{}, hub, nil, host2.build)
	h1.initializeWithCaps(viewCaps)
	h2.initializeWithCaps(viewCaps)

	sessionID := createSession(t, h1)
	attach(t, h2, sessionID, 0)

	// Each connection's host sends its own update, and each connection
	// reads its own: neither sees the other's line.
	if got := host1.viewConn().SendView(sessionID, partial(1, "h1", "one")); got != wire.SendQueued {
		t.Fatalf("the first connection's update: %v, want queued", got)
	}
	if got := host2.viewConn().SendView(sessionID, partial(1, "h2", "two")); got != wire.SendQueued {
		t.Fatalf("the second connection's update: %v, want queued", got)
	}
	awaitView(t, h1, "h1")
	awaitView(t, h2, "h2")

	// The detach retires the detached connection's line alone: the
	// still-attached connection's host keeps sending, and the detached
	// one's send is refused.
	if _, rerr := h2.call(protocol.MethodSessionDetach, protocol.DetachParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the detach was refused: %v", rerr)
	}
	if got := host1.viewConn().SendView(sessionID, partial(2, "h1", "one")); got != wire.SendQueued {
		t.Fatalf("the first connection's update after the detach: %v, want queued", got)
	}
	if got := host2.viewConn().SendView(sessionID, partial(2, "h2", "two")); got != wire.SendClosed {
		t.Errorf("the detached connection's update: %v, want closed", got)
	}
	awaitView(t, h1, "h1")
}

// awaitView waits for the connection's queued view update naming the
// slot the test sent.
func awaitView(t *testing.T, h *harness, slot string) protocol.ViewUpdate {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case update := <-h.views:
			for name := range update.Slots {
				if name == slot {
					return update
				}
			}
		case <-deadline:
			t.Fatalf("the connection never received the view update for %q", slot)
		}
	}
}

// startRun starts a run and returns its id.
func startRun(t *testing.T, h *harness, sessionID string) string {
	t.Helper()
	raw, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "go"})
	if rerr != nil {
		t.Fatalf("the prompt was refused: %v", rerr)
	}
	var result protocol.PromptResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decoding the prompt result: %v", err)
	}
	return result.RunID
}

// intsOf renders sequence numbers as strings.
func intsOf(seqs []int64) []string {
	out := make([]string, 0, len(seqs))
	for _, seq := range seqs {
		out = append(out, strconv.FormatInt(seq, 10))
	}
	return out
}
