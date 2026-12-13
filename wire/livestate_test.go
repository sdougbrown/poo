package wire_test

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// controlledWriter gates every Write call behind a channel so tests can
// deterministically fill and drain the output queue without sleeps.
type controlledWriter struct {
	w       io.Writer
	mu      sync.Mutex
	blocked bool
	gate    chan struct{}
	entered chan struct{}
}

func newControlledWriter(w io.Writer) *controlledWriter {
	return &controlledWriter{
		w:       w,
		gate:    make(chan struct{}),
		entered: make(chan struct{}, 64),
	}
}

func (c *controlledWriter) block() {
	c.mu.Lock()
	if !c.blocked {
		c.blocked = true
		c.gate = make(chan struct{})
	}
	c.mu.Unlock()
}

func (c *controlledWriter) unblock() {
	c.mu.Lock()
	if c.blocked {
		c.blocked = false
		close(c.gate)
	}
	c.mu.Unlock()
}

func (c *controlledWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	blocked := c.blocked
	gate := c.gate
	c.mu.Unlock()
	if blocked {
		select {
		case c.entered <- struct{}{}:
		default:
		}
		<-gate
	}
	return c.w.Write(p)
}

func newControlledHarness(t *testing.T, factory *testFactory, bounds wire.Bounds) (*harness, *controlledWriter) {
	t.Helper()
	return newControlledHarnessWithHooks(t, factory, bounds, wire.HintHooks{})
}

func newControlledHarnessWithHooks(t *testing.T, factory *testFactory, bounds wire.Bounds, hooks wire.HintHooks) (*harness, *controlledWriter) {
	t.Helper()
	return newControlledHarnessWithView(t, factory, bounds, hooks, nil)
}

// newControlledHarnessWithView starts a controlled harness whose server links
// the view host view builds, or none when view is nil.
func newControlledHarnessWithView(t *testing.T, factory *testFactory, bounds wire.Bounds, hooks wire.HintHooks, view func(wire.ViewConn) wire.ViewHost) (*harness, *controlledWriter) {
	t.Helper()
	toServerReader, toServerWriter := io.Pipe()
	toClientReader, toClientWriter := io.Pipe()
	cw := newControlledWriter(toClientWriter)
	// The gate is the harness's uniform Out; the controlled writer
	// below it does the fill and drain work.
	gate := newGateWriter(cw)
	h := &harness{
		t:        t,
		factory:  factory,
		writer:   toServerWriter,
		reader:   bufio.NewReader(toClientReader),
		gate:     gate,
		events:   make(chan event, 1024),
		hints:    make(chan protocol.LiveStateChangedParams, 1024),
		views:    make(chan protocol.ViewUpdate, 1024),
		asks:     make(chan *protocol.Request, 16),
		finished: make(chan struct{}),
		pending:  map[string]chan *protocol.Response{},
		stray:    make(chan []byte, 16),
	}
	go h.read(toClientReader)
	go func() {
		opts := wire.Options{
			In:      toServerReader,
			Out:     gate,
			Factory: factory,
			Build: protocol.Build{
				Name:       "poo-test",
				Version:    "test",
				PooVersion: "test",
			},
			Bounds: bounds,
			View:   view,
		}
		var err error
		if hooks.OnHintQueued != nil || hooks.OnHintRefused != nil || hooks.OnHintEvicted != nil {
			err = wire.ServeWithHintHooks(opts, hooks)
		} else {
			err = wire.Serve(opts)
		}
		_ = toClientWriter.Close()
		h.mu.Lock()
		h.err = err
		h.mu.Unlock()
		close(h.finished)
	}()
	t.Cleanup(func() {
		cw.unblock()
		h.stop()
	})
	return h, cw
}

func awaitHint(t *testing.T, h *harness, sessionID string, wantOpening int64, minRev int64) protocol.LiveStateChangedParams {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case hint := <-h.hints:
			if hint.SessionID != sessionID {
				continue
			}
			if wantOpening > 0 && hint.Opening != wantOpening {
				t.Fatalf("received live_state_changed hint for session %q with opening %d, want %d", sessionID, hint.Opening, wantOpening)
			}
			if hint.Rev >= minRev {
				return hint
			}
		case <-deadline:
			t.Fatalf("timed out waiting for live_state_changed hint for session %q (opening %d, rev >= %d)", sessionID, wantOpening, minRev)
		}
	}
}

func TestAClientWithoutLiveStateSeesTodaysTraffic(t *testing.T) {
	// Golden DTO shapes taken verbatim from main's wire/protocol/dto.go so any
	// non-omitempty field or envelope change leaking to a non-negotiated client
	// fails the byte-for-byte comparisons below. A capability a later feature
	// announced joins the shape, because it reaches every client.
	type mainCapabilities struct {
		Decider          bool     `json:"decider"`
		Compaction       bool     `json:"compaction"`
		Persistence      []string `json:"persistence"`
		Jobs             bool     `json:"jobs"`
		Feeds            bool     `json:"feeds"`
		InputSubmissions bool     `json:"input_submissions,omitempty"`
		Fork             bool     `json:"fork,omitempty"`
		HistoryOrigin    bool     `json:"history_origin"`
	}
	type mainInitializeResult struct {
		ProtocolVersion int                    `json:"protocol_version"`
		Build           protocol.Build         `json:"build"`
		Profiles        []protocol.ProfileInfo `json:"profiles"`
		DefaultProfile  string                 `json:"default_profile,omitempty"`
		Models          protocol.ModelRoles    `json:"models"`
		Capabilities    mainCapabilities       `json:"capabilities"`
	}
	type mainSessionInfo struct {
		SessionID       string                   `json:"session_id"`
		Mode            string                   `json:"mode"`
		SessionDir      string                   `json:"session_dir,omitempty"`
		Tools           []protocol.ToolInfo      `json:"tools"`
		Models          protocol.ModelRoles      `json:"models"`
		RecoveredTail   bool                     `json:"recovered_tail,omitempty"`
		InterruptedRuns []string                 `json:"interrupted_runs,omitempty"`
		Warnings        []string                 `json:"warnings,omitempty"`
		PendingRun      *protocol.PendingRunInfo `json:"pending_run,omitempty"`
	}

	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	factory.nextSessionID = "sess-golden"
	h := newHarness(t, factory, wire.Bounds{})
	rawInit, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "test",
			Version: "test",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: true,
			},
		},
	})
	if rerr != nil {
		t.Fatalf("poo/initialize: %v", rerr)
	}
	caps := factory.Capabilities()
	// The fork capability is the server's addition: it announces the
	// optional method the factory serves.
	_, forks := wire.Factory(factory).(wire.Forker)
	wantInit, err := json.Marshal(mainInitializeResult{
		ProtocolVersion: protocol.Version,
		Build: protocol.Build{
			Name:       "poo-test",
			Version:    "test",
			PooVersion: "test",
		},
		Profiles:       factory.Profiles(),
		DefaultProfile: factory.DefaultProfile(),
		Models:         factory.Roles(),
		Capabilities: mainCapabilities{
			Decider:          caps.Decider,
			Compaction:       caps.Compaction,
			Persistence:      caps.Persistence,
			Jobs:             caps.Jobs,
			Feeds:            caps.Feeds,
			InputSubmissions: true,
			HistoryOrigin:    caps.HistoryOrigin,
			Fork:             forks,
		},
	})
	if err != nil {
		t.Fatalf("marshaling golden initialize: %v", err)
	}
	if string(rawInit) != string(wantInit) {
		t.Fatalf("non-negotiated initialize bytes differ from main:\ngot:  %s\nwant: %s", string(rawInit), string(wantInit))
	}

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "logged",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create result: %v", err)
	}
	wantCreate, err := json.Marshal(mainSessionInfo{
		SessionID: "sess-golden",
		Mode:      "logged",
		Tools:     factory.Profiles()[0].Tools,
		Models:    factory.Roles(),
	})
	if err != nil {
		t.Fatalf("marshaling golden create info: %v", err)
	}
	if string(rawCreate) != string(wantCreate) {
		t.Fatalf("non-negotiated create bytes differ from main:\ngot:  %s\nwant: %s", string(rawCreate), string(wantCreate))
	}

	// session/live_state must return today's exact method_not_found error before
	// params are decoded, for both valid and malformed params.
	wantMsg := `there is no method "session/live_state"`
	for _, tc := range []struct {
		name   string
		params string
	}{
		{"valid params", `{"session_id":"` + created.SessionID + `"}`},
		{"null params", `null`},
		{"unknown field", `{"unknown":1}`},
	} {
		_, rerr := h.callRaw(protocol.MethodSessionLiveState, tc.params)
		if rerr == nil {
			t.Fatalf("session/live_state (%s) succeeded, want method_not_found", tc.name)
		}
		if rerr.Code != protocol.CodeMethodNotFound {
			t.Errorf("session/live_state (%s) code = %d, want %d", tc.name, rerr.Code, protocol.CodeMethodNotFound)
		}
		if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
			t.Errorf("session/live_state (%s) data = %+v, want %q", tc.name, rerr.Data, protocol.DataMethodNotFound)
		}
		if rerr.Message != wantMsg {
			t.Errorf("session/live_state (%s) message = %q, want %q", tc.name, rerr.Message, wantMsg)
		}
	}

	// A second initialize declaring live_state must not change negotiation
	// for the connection.
	rawInit2, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "test",
			Version: "test",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: true,
				LiveState:         true,
			},
		},
	})
	if rerr != nil {
		t.Fatalf("second poo/initialize: %v", rerr)
	}
	var initObj2 struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(rawInit2, &initObj2); err != nil {
		t.Fatalf("decoding second initialize capabilities: %v", err)
	}
	if _, ok := initObj2.Capabilities["live_state"]; ok {
		t.Errorf("second initialize unexpectedly enabled capabilities.live_state: %s", string(rawInit2))
	}
	if _, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{SessionID: created.SessionID}); rerr == nil || rerr.Code != protocol.CodeMethodNotFound {
		t.Errorf("session/live_state after second initialize = %+v, want method_not_found", rerr)
	}

	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: created.SessionID,
		Text:      "hi",
	}); rerr != nil {
		t.Fatalf("run/prompt: %v", rerr)
	}
	h.event(string(core.EventRunSettled))

	if _, rerr := h.call(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/close: %v", rerr)
	}

	rawLoad, rerr := h.call(protocol.MethodSessionLoad, protocol.LoadParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/load: %v", rerr)
	}
	wantLoad, err := json.Marshal(mainSessionInfo{
		SessionID:  "sess-golden",
		Mode:       "logged",
		SessionDir: factory.dir,
		Tools:      factory.Profiles()[0].Tools,
		Models:     factory.Roles(),
	})
	if err != nil {
		t.Fatalf("marshaling golden load info: %v", err)
	}
	if string(rawLoad) != string(wantLoad) {
		t.Fatalf("non-negotiated load bytes differ from main:\ngot:  %s\nwant: %s", string(rawLoad), string(wantLoad))
	}

	// Failure paths remain unchanged.
	if _, rerr := h.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: "missing-session"}); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataSessionNotFound {
		t.Fatalf("load missing session error = %v, want %s", rerr, protocol.DataSessionNotFound)
	}

	// No live_state_changed notification was ever sent.
	for _, a := range h.arrivalOrder() {
		if a.method == protocol.MethodSessionLiveStateChanged {
			t.Fatalf("non-negotiated client received %s notification", protocol.MethodSessionLiveStateChanged)
		}
	}
}

func TestAPublicationBeforeThePumpStartsIsOffered(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	// Publish a revision before Create even returns (before registration or pump start).
	factory.onCreateSession = func(sess *core.Session) {
		if err := sess.SetReasoning("high"); err != nil {
			t.Errorf("SetReasoning during create: %v", err)
		}
	}

	h := newHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "ephemeral",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create result: %v", err)
	}
	if created.Opening <= 0 {
		t.Fatalf("opening = %d, want > 0", created.Opening)
	}

	// The publication made before the pump started must still be offered.
	hint := awaitHint(t, h, created.SessionID, created.Opening, 2)
	if hint.Rev < 2 {
		t.Fatalf("hint rev = %d, want >= 2", hint.Rev)
	}

	rawState, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/live_state: %v", rerr)
	}
	var got protocol.LiveStateResult
	if err := json.Unmarshal(rawState, &got); err != nil {
		t.Fatalf("decoding live_state result: %v", err)
	}
	if got.Opening != created.Opening {
		t.Errorf("live_state opening = %d, want %d", got.Opening, created.Opening)
	}
	if got.State.Rev < 2 {
		t.Errorf("live_state rev = %d, want >= 2", got.State.Rev)
	}
	if got.State.Model.Reasoning != "high" {
		t.Errorf("live_state model.reasoning = %q, want high", got.State.Model.Reasoning)
	}
}

func TestTheFinalRevisionArrivesAfterADrain(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	settingsEntered := make(chan struct{})
	settingsRelease := make(chan struct{})
	var settingsOnce sync.Once
	var releaseOnce sync.Once
	releaseSettings := func() { releaseOnce.Do(func() { close(settingsRelease) }) }
	defer releaseSettings()
	factory.settings = func() (map[string]any, error) {
		settingsOnce.Do(func() {
			close(settingsEntered)
			<-settingsRelease
		})
		return map[string]any{"version": 1}, nil
	}

	hintRefused := make(chan struct{}, 16)
	// QueueMessages is 2 so two queued reliable responses saturate the queue
	// and force pushHint onto the drain-waiter path, while each reliable line
	// fits without hints.
	h, cw := newControlledHarnessWithHooks(t, factory, wire.Bounds{
		QueueMessages: 2,
		QueueBytes:    64 << 10,
	}, wire.HintHooks{
		OnHintRefused: func() {
			select {
			case hintRefused <- struct{}{}:
			default:
			}
		},
	})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "ephemeral",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create result: %v", err)
	}
	// Wait for initial hint so the pump is running.
	awaitHint(t, h, created.SessionID, created.Opening, 1)

	// Drain any prior refusal signal so the wait below proves pushHint hit
	// the drain-waiter path while the queue was blocked and full.
drainRefused:
	for {
		select {
		case <-hintRefused:
		default:
			break drainRefused
		}
	}

	// Block the writer so the first reliable line occupies writeLoop and the
	// next two fill QueueMessages (2).
	cw.block()

	// Unknown methods answer synchronously inside readLoop before the reader
	// moves on to the next line, so we can deterministically fill the queue.
	resp1 := h.callAsync("test/fill", nil)
	select {
	case <-cw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("writer never entered controlled Write")
	}
	resp2 := h.callAsync("test/fill", nil)
	resp3 := h.callAsync("test/fill", nil)
	// This settings/get is read only after readLoop has pushed resp2 and resp3
	// into the output queue, so entering factory.settings proves the queue is full.
	barrier := h.callAsync(protocol.MethodSettingsGet, protocol.SettingsParams{})
	select {
	case <-settingsEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("barrier settings/get never entered factory")
	}

	// Publish several revisions on the session while the queue is full.
	sess := factory.lastSession()
	levels := []string{"low", "off", "high", "low", "high"}
	for _, level := range levels {
		if err := sess.SetReasoning(level); err != nil {
			t.Fatalf("SetReasoning(%s): %v", level, err)
		}
	}
	finalRev := sess.LiveState().Rev

	// Confirm the pump actually hit the drain-waiter refusal path before unblock.
	select {
	case <-hintRefused:
	case <-time.After(5 * time.Second):
		t.Fatal("pushHint never hit the drain-waiter refusal path while queue was full")
	}

	// No hint for finalRev can have arrived while the writer is still blocked.
	select {
	case early := <-h.hints:
		t.Fatalf("received hint %+v before writer was unblocked", early)
	default:
	}

	// Unblock the writer first so the queued fill lines drain before releasing
	// the barrier settings/get response into the 2-slot queue.
	cw.unblock()

	for i, ch := range []<-chan *protocol.Response{resp1, resp2, resp3} {
		select {
		case resp := <-ch:
			if resp.Error == nil || resp.Error.Code != protocol.CodeMethodNotFound {
				t.Fatalf("fill %d response = %+v, want method_not_found", i+1, resp)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("fill %d timed out", i+1)
		}
	}
	releaseSettings()
	select {
	case resp := <-barrier:
		if resp.Error != nil {
			t.Fatalf("barrier settings/get failed: %v", resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("barrier settings/get timed out")
	}

	// The final revision must arrive after the drain with no later publication.
	hint := awaitHint(t, h, created.SessionID, created.Opening, finalRev)
	if hint.Rev != finalRev {
		t.Errorf("final hint rev = %d, want %d", hint.Rev, finalRev)
	}
}

func TestHintsNeverFailReliableTraffic(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	// Reliable responses are ~280 bytes each so two of them plus queued hints
	// exceed QueueBytes unless reliable lines evict hints by byte accounting.
	factory.settings = func() (map[string]any, error) {
		return map[string]any{"version": 1, "pad": strings.Repeat("a", 220)}, nil
	}
	// Apply pure byte pressure: QueueMessages is large so message count never
	// triggers, while QueueBytes (700) fits poo/initialize (~450 B) and only ~6
	// hint lines (~110 B each) across 8 sessions.
	const numSessions = 8
	hintRefused := make(chan struct{}, 64)
	hintEvicted := make(chan struct{}, 64)
	h, cw := newControlledHarnessWithHooks(t, factory, wire.Bounds{
		QueueMessages: 1000,
		QueueBytes:    700,
	}, wire.HintHooks{
		OnHintRefused: func() {
			select {
			case hintRefused <- struct{}{}:
			default:
			}
		},
		OnHintEvicted: func() {
			select {
			case hintEvicted <- struct{}{}:
			default:
			}
		},
	})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	type opened struct {
		id      string
		opening int64
		sess    *core.Session
	}
	var sessions []opened
	for i := 0; i < numSessions; i++ {
		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: factory.dir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("create %d: %v", i, rerr)
		}
		var info protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &info); err != nil {
			t.Fatalf("decode create %d: %v", i, err)
		}
		awaitHint(t, h, info.SessionID, info.Opening, 1)
		sessions = append(sessions, opened{
			id:      info.SessionID,
			opening: info.Opening,
			sess:    factory.lastSession(),
		})
	}

	// Drain any earlier hook signals before blocking the writer.
drainHooks:
	for {
		select {
		case <-hintRefused:
		case <-hintEvicted:
		default:
			break drainHooks
		}
	}

	// Block writer so hints accumulate across all sessions under tight QueueBytes.
	cw.block()

	// Publish across all sessions, advancing revisions past 10 so in-place hint
	// replacements also grow in byte length under byte pressure.
	wantRev := make(map[string]int64, numSessions)
	levels := []string{"low", "off", "high", "low", "off", "high", "low", "off", "high", "low"}
	for _, s := range sessions {
		for _, level := range levels {
			if err := s.sess.SetReasoning(level); err != nil {
				t.Fatalf("SetReasoning(%s) on %s: %v", level, s.id, err)
			}
		}
		wantRev[s.id] = s.sess.LiveState().Rev
	}

	// Wait until one hint occupies the blocked writer and remaining hints fill
	// QueueBytes (700) to the point of refusing another hint.
	select {
	case <-cw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("writer never entered controlled Write")
	}
	select {
	case <-hintRefused:
	case <-time.After(5 * time.Second):
		t.Fatal("hints never filled QueueBytes to the refusal threshold")
	}

	// Send two reliable requests (~280 bytes each, ~560 bytes total) that fit
	// in QueueBytes (700) only when queued hints are evicted by byte pressure.
	var resps []<-chan *protocol.Response
	for i := 0; i < 2; i++ {
		resps = append(resps, h.callAsync(protocol.MethodSettingsGet, protocol.SettingsParams{}))
	}

	// Wait until reliable traffic evicts hints while the writer is still
	// blocked; if eviction-by-byte-pressure is broken, push overflows and the
	// server tears down (closing h.finished).
	select {
	case <-hintEvicted:
	case <-h.finished:
		t.Fatalf("server exited with transport error while pushing reliable requests: %v", h.serverErr())
	case <-time.After(5 * time.Second):
		t.Fatal("reliable requests never evicted queued hints under byte pressure")
	}

	// Unblock writer and verify all reliable responses succeed without transport failure.
	cw.unblock()

	for i, ch := range resps {
		select {
		case resp := <-ch:
			if resp.Error != nil {
				t.Fatalf("reliable request %d failed: %v", i, resp.Error)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("reliable request %d timed out", i)
		}
	}

	// Every session's latest revision must still arrive after drain.
	seen := make(map[string]int64, numSessions)
	deadline := time.After(10 * time.Second)
	for len(seen) < numSessions {
		select {
		case hint := <-h.hints:
			if want, ok := wantRev[hint.SessionID]; ok && hint.Rev >= want {
				seen[hint.SessionID] = hint.Rev
			}
		case <-deadline:
			t.Fatalf("only %d/%d sessions received final hint after drain", len(seen), numSessions)
		}
	}
}

func TestAReloadFencesTheOldOpening(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	releaseEntered := make(chan struct{})
	releaseProceed := make(chan struct{})
	var releaseOnce sync.Once
	var proceedOnce sync.Once
	proceed := func() { proceedOnce.Do(func() { close(releaseProceed) }) }
	defer proceed()
	factory.onRelease = func() {
		releaseOnce.Do(func() {
			close(releaseEntered)
			<-releaseProceed
		})
	}

	h, cw := newControlledHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "logged",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}
	hint1 := awaitHint(t, h, created.SessionID, created.Opening, 1)
	if hint1.Opening != created.Opening {
		t.Fatalf("hint1 opening = %d, want %d", hint1.Opening, created.Opening)
	}

	// Block the writer so a pull response for opening 1 is delayed in flight
	// across the close and reload, arriving with opening 1.
	cw.block()
	delayedState1Ch := h.callAsync(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: created.SessionID,
	})
	select {
	case <-cw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("delayed live_state response never entered controlled Write")
	}

	// Start closing opening 1; its Release hook pauses after store.Close() and
	// before removeSession(oldEntry).
	closeCh := h.callAsync(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	})
	select {
	case <-releaseEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("old opening never reached Release")
	}

	// Reload the same session_id while old opening's close is still finishing.
	// The store lock was already released before our hook paused.
	loadCh := h.callAsync(protocol.MethodSessionLoad, protocol.LoadParams{
		SessionID: created.SessionID,
	})

	// Unblock the writer: the delayed response from opening 1 arrives carrying
	// opening 1, followed by the reload response carrying opening 2.
	cw.unblock()

	select {
	case resp := <-delayedState1Ch:
		if resp.Error != nil {
			t.Fatalf("delayed session/live_state (opening 1): %v", resp.Error)
		}
		var state1 protocol.LiveStateResult
		if err := json.Unmarshal(resp.Result, &state1); err != nil {
			t.Fatalf("decoding delayed live_state 1: %v", err)
		}
		if state1.Opening != created.Opening {
			t.Fatalf("delayed state1 opening = %d, want %d", state1.Opening, created.Opening)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delayed session/live_state (opening 1) timed out")
	}

	var loaded protocol.SessionInfo
	select {
	case resp := <-loadCh:
		if resp.Error != nil {
			t.Fatalf("session/load: %v", resp.Error)
		}
		if err := json.Unmarshal(resp.Result, &loaded); err != nil {
			t.Fatalf("decoding load: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session/load timed out")
	}
	if loaded.Opening <= created.Opening {
		t.Fatalf("reloaded opening = %d, want > %d", loaded.Opening, created.Opening)
	}

	// Let opening 1 finish its close (which calls removeSession(oldEntry)).
	proceed()
	select {
	case resp := <-closeCh:
		if resp.Error != nil {
			t.Fatalf("old close failed: %v", resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old close timed out")
	}

	// Opening 2 must still be registered and carry its own opening number;
	// awaitHint fails if any hint for this session carries opening 1.
	hint2 := awaitHint(t, h, loaded.SessionID, loaded.Opening, 1)
	if hint2.Opening != loaded.Opening {
		t.Fatalf("hint2 opening = %d, want %d", hint2.Opening, loaded.Opening)
	}

	rawState2, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: loaded.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/live_state (opening 2) failed after old close finished: %v", rerr)
	}
	var state2 protocol.LiveStateResult
	if err := json.Unmarshal(rawState2, &state2); err != nil {
		t.Fatalf("decoding live_state 2: %v", err)
	}
	if state2.Opening != loaded.Opening {
		t.Fatalf("state2 opening = %d, want %d", state2.Opening, loaded.Opening)
	}
}

func TestTheHistoryBoundaryPagesNoRecordFromTheWrongOpening(t *testing.T) {
	var built int
	factory := newTestFactory(t, func() core.ChatTransport {
		built++
		if built == 1 {
			return pootest.NewTransport(pootest.Turn{
				Calls:  []pootest.Call{{Name: "test"}},
				Finish: "tool_calls",
			})
		}
		return pootest.NewTransport(pootest.Turn{Text: "resumed done", Finish: "stop"})
	})
	// The run's first call is recorded, then blocked in the tool, so the crash
	// leaves behind a call that a continuation replays under its recorded
	// handle.
	toolStarted := make(chan struct{})
	toolRelease := make(chan struct{})
	var toolCalls atomic.Int32
	factory.onCall = func() {
		if toolCalls.Add(1) == 1 {
			close(toolStarted)
			<-toolRelease
		}
	}
	factory.autoResume = true
	factory.toolClass = core.ClassReadOnly
	defer close(toolRelease)

	h := newHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	// Create a durable session and run until its call is recorded and running.
	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "durable",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}
	if created.HistoryBeforeSeq != 0 {
		t.Errorf("create history_before_seq = %d, want 0", created.HistoryBeforeSeq)
	}

	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: created.SessionID,
		Text:      "run the tool",
	}); rerr != nil {
		t.Fatalf("run/prompt: %v", rerr)
	}
	select {
	case <-toolStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool never ran")
	}
	// Consume the first opening's tool.call event before crashing so beforeLoad
	// excludes it and replayedMatch only inspects events from the reloaded opening.
	h.event(string(core.EventToolCall))

	// Simulate process crash while the run is unsettled.
	factory.crash()

	// Record event count before session/load so replayedMatch only inspects
	// events emitted by the reloaded opening.
	beforeLoad := len(h.allEvents())

	// Load the session: auto-resume replays the recorded call, appending records
	// in the new opening before the first session/history request.
	rawLoad, rerr := h.call(protocol.MethodSessionLoad, protocol.LoadParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/load: %v", rerr)
	}
	var loaded protocol.SessionInfo
	if err := json.Unmarshal(rawLoad, &loaded); err != nil {
		t.Fatalf("decoding load: %v", err)
	}
	if loaded.HistoryBeforeSeq <= 1 {
		t.Fatalf("load history_before_seq = %d, want > 1", loaded.HistoryBeforeSeq)
	}

	// Wait for the auto-resumed run to settle, appending records in the new
	// opening.
	h.event(string(core.EventRunSettled))

	// Page history using the boundary from session/load.
	rawBounded, rerr := h.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
		BeforeSeq: loaded.HistoryBeforeSeq,
	})
	if rerr != nil {
		t.Fatalf("session/history (bounded): %v", rerr)
	}
	var bounded protocol.HistoryResult
	if err := json.Unmarshal(rawBounded, &bounded); err != nil {
		t.Fatalf("decoding bounded history: %v", err)
	}
	if len(bounded.Items) == 0 {
		t.Fatal("bounded history is empty, want prior opening records")
	}
	var recordedRunID, recordedHandle string
	for _, item := range bounded.Items {
		if item.Seq >= loaded.HistoryBeforeSeq {
			t.Errorf("bounded history returned item seq %d >= history_before_seq %d (from new opening)", item.Seq, loaded.HistoryBeforeSeq)
		}
		if item.Type == core.HistoryToolCall {
			recordedRunID = item.RunID
			recordedHandle = item.Handle
		}
	}
	if recordedHandle == "" {
		t.Fatal("bounded history did not contain the recorded tool_call handle")
	}

	// Unbounded history MUST contain records >= history_before_seq, proving the
	// new opening appended records before our history request.
	rawAll, rerr := h.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/history (all): %v", rerr)
	}
	var all protocol.HistoryResult
	if err := json.Unmarshal(rawAll, &all); err != nil {
		t.Fatalf("decoding all history: %v", err)
	}
	hasNewOpeningRecord := false
	for _, item := range all.Items {
		if item.Seq >= loaded.HistoryBeforeSeq {
			hasNewOpeningRecord = true
			break
		}
	}
	if !hasNewOpeningRecord {
		t.Fatalf("expected new opening to append records >= %d", loaded.HistoryBeforeSeq)
	}

	// Verify the durable replay re-emitted the recorded (run_id, handle) after
	// session/load so the client can reconcile it.
	replayedMatch := false
	for _, evt := range h.allEvents()[beforeLoad:] {
		if evt.Type == string(core.EventToolCall) && evt.RunID == recordedRunID {
			if handle, _ := evt.Fields["handle"].(string); handle == recordedHandle {
				replayedMatch = true
				break
			}
		}
	}
	if !replayedMatch {
		t.Errorf("did not observe replayed tool.call event after load for (%q, %q)", recordedRunID, recordedHandle)
	}
}

func TestASmallFrameGetsTheMinimalFormOrARefusal(t *testing.T) {
	// Case 0: the line budget overflows the full state (bloated non-identity
	// payload, not session identity) while fitting the summary form.
	t.Run("summary form", func(t *testing.T) {
		factory := newTestFactory(t, func() core.ChatTransport {
			return pootest.NewTransport(
				pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"},
				pootest.Turn{Text: "done", Finish: "stop"},
			)
		})
		factory.unmatched = perm.ActionAsk
		// Bloat model.reasoning_levels (omitted from the summary form) rather
		// than session identity so full state overflows while summary fits.
		levels := make([]string, 80)
		for i := range levels {
			levels[i] = "level-" + strings.Repeat("x", 10)
		}
		factory.reasoningLevels = levels

		// QueueBytes of 2000 gives a live-state budget around 950 bytes:
		// full state (~1800 B) overflows, summary form (~400 B) fits.
		h := newHarness(t, factory, wire.Bounds{
			QueueBytes: 2000,
		})
		h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: true,
			LiveState:         true,
		})
		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: factory.dir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("session/create: %v", rerr)
		}
		var created protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &created); err != nil {
			t.Fatalf("decoding create: %v", err)
		}

		if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
			SessionID: created.SessionID,
			Text:      "call tool",
		}); rerr != nil {
			t.Fatalf("run/prompt: %v", rerr)
		}
		// Pause on the permission ask so run is non-nil in live state.
		_ = h.ask()

		coreState := factory.lastSession().LiveState()
		if coreState.Run == nil {
			t.Fatal("expected active run while paused on permission ask")
		}

		rawState, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
			SessionID: created.SessionID,
		})
		if rerr != nil {
			t.Fatalf("session/live_state: %v", rerr)
		}
		var got protocol.LiveStateResult
		if err := json.Unmarshal(rawState, &got); err != nil {
			t.Fatalf("decoding live_state: %v", err)
		}
		if !got.State.Truncated {
			t.Fatalf("expected truncated summary form, got full state: %s", string(rawState))
		}
		wantCounts := map[string]int{
			"interrupted_runs": len(coreState.InterruptedRuns),
			"asks":             len(coreState.Asks),
			"calls":            len(coreState.Calls),
			"jobs":             len(coreState.Jobs),
			"results":          len(coreState.Results),
			"feeds":            len(coreState.Feeds),
			"asides":           len(coreState.Asides),
		}
		if len(got.State.Counts) != len(wantCounts) {
			t.Fatalf("summary counts has %d keys (%v), want %d (%v)", len(got.State.Counts), got.State.Counts, len(wantCounts), wantCounts)
		}
		for k, want := range wantCounts {
			if actual, ok := got.State.Counts[k]; !ok || actual != want {
				t.Errorf("summary counts[%q] = %d (present=%v), want %d", k, actual, ok, want)
			}
		}

		var envelope struct {
			State map[string]json.RawMessage `json:"state"`
		}
		if err := json.Unmarshal(rawState, &envelope); err != nil {
			t.Fatalf("decoding raw live_state envelope: %v", err)
		}
		for _, wantKey := range []string{"session", "admission", "run", "model", "context", "rev", "counts", "truncated"} {
			if _, ok := envelope.State[wantKey]; !ok {
				t.Errorf("summary JSON missing required key %q: %s", wantKey, string(rawState))
			}
		}
		for _, forbiddenKey := range []string{"asks", "calls", "jobs", "results", "feeds"} {
			if _, ok := envelope.State[forbiddenKey]; ok {
				t.Errorf("summary JSON unexpectedly carries collection key %q: %s", forbiddenKey, string(rawState))
			}
		}
		var rawModel map[string]json.RawMessage
		if err := json.Unmarshal(envelope.State["model"], &rawModel); err != nil {
			t.Fatalf("decoding raw summary model: %v", err)
		}
		if _, ok := rawModel["reasoning_levels"]; ok {
			t.Errorf("summary model JSON unexpectedly carries reasoning_levels: %s", string(envelope.State["model"]))
		}
	})

	// Case 1: the line budget fits the minimal form and not the full state.
	t.Run("minimal form", func(t *testing.T) {
		factory := newTestFactory(t, func() core.ChatTransport {
			return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
		})
		// Make working_dir long enough that the full state and the summary
		// outgrow the line budget, while the minimal form fits it.
		longDir := factory.dir + "/" + strings.Repeat("d", 4000)
		h := newHarness(t, factory, wire.Bounds{
			QueueBytes: 2000,
		})
		h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: true,
			LiveState:         true,
		})
		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: longDir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("session/create: %v", rerr)
		}
		var created protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &created); err != nil {
			t.Fatalf("decoding create: %v", err)
		}

		rawState, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
			SessionID: created.SessionID,
		})
		if rerr != nil {
			t.Fatalf("session/live_state: %v", rerr)
		}
		var got protocol.LiveStateResult
		if err := json.Unmarshal(rawState, &got); err != nil {
			t.Fatalf("decoding live_state: %v", err)
		}
		if !got.State.Truncated {
			t.Errorf("expected truncated minimal form, got full state: %s", string(rawState))
		}
		if got.State.Session.ID != created.SessionID {
			t.Errorf("minimal state session.id = %q, want %q", got.State.Session.ID, created.SessionID)
		}
		if got.State.Admission == "" {
			t.Error("minimal state admission is empty")
		}
		if got.State.Rev < 1 {
			t.Errorf("minimal state rev = %d, want >= 1", got.State.Rev)
		}
		if got.State.Counts != nil {
			t.Errorf("expected minimal form (no counts), got summary form: %s", string(rawState))
		}
	})

	// Case 2: even the minimal form outgrows the line budget.
	t.Run("refusal", func(t *testing.T) {
		factory := newTestFactory(t, func() core.ChatTransport {
			return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
		})
		// A session id is never cut, so an id this long outgrows the line budget
		// in the minimal form while every other response still fits the queue.
		factory.nextSessionID = "sess-" + strings.Repeat("x", 2400)
		h := newHarness(t, factory, wire.Bounds{
			QueueBytes: 4000,
		})
		h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: true,
			LiveState:         true,
		})
		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: factory.dir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("session/create: %v", rerr)
		}
		var created protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &created); err != nil {
			t.Fatalf("decoding create: %v", err)
		}

		_, rerr = h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
			SessionID: created.SessionID,
		})
		if rerr == nil {
			t.Fatal("session/live_state succeeded, want live_state_too_large refusal")
		}
		if rerr.Code != protocol.CodeServerError {
			t.Errorf("error code = %d, want %d", rerr.Code, protocol.CodeServerError)
		}
		if rerr.Data == nil || rerr.Data.Code != protocol.DataLiveStateTooLarge {
			t.Errorf("error data = %+v, want code %q", rerr.Data, protocol.DataLiveStateTooLarge)
		}

		// A follow-up request must still succeed, proving the transport
		// survived live_state_too_large.
		if _, rerr := h.call(protocol.MethodSettingsGet, protocol.SettingsParams{}); rerr != nil {
			t.Fatalf("follow-up settings/get after live_state_too_large failed: %v", rerr)
		}
	})
}

func TestLiveStateOnAClosingSession(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	releaseEntered := make(chan struct{})
	releaseProceed := make(chan struct{})
	var releaseOnce sync.Once
	var proceedOnce sync.Once
	proceed := func() { proceedOnce.Do(func() { close(releaseProceed) }) }
	defer proceed()
	factory.onRelease = func() {
		releaseOnce.Do(func() {
			close(releaseEntered)
			<-releaseProceed
		})
	}

	h := newHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "ephemeral",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}

	closeCh := h.callAsync(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	})
	select {
	case <-releaseEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("close never entered Release")
	}

	// While closing, session/live_state answers session_closed.
	_, rerr = h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: created.SessionID,
	})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataSessionClosed {
		t.Fatalf("live_state while closing = %+v, want %s", rerr, protocol.DataSessionClosed)
	}

	proceed()
	select {
	case resp := <-closeCh:
		if resp.Error != nil {
			t.Fatalf("session/close failed: %v", resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session/close timed out")
	}

	// After removal, session/live_state answers session_not_found.
	_, rerr = h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: created.SessionID,
	})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataSessionNotFound {
		t.Fatalf("live_state after close = %+v, want %s", rerr, protocol.DataSessionNotFound)
	}
}

func TestTheAskIDReachesTheHistoryOfNegotiatedClients(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	factory.unmatched = perm.ActionAsk

	// Run a session with a permission ask so both asked and answered records exist.
	h1 := newHarness(t, factory, wire.Bounds{})
	h1.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})
	rawCreate, rerr := h1.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "logged",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}
	if _, rerr := h1.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: created.SessionID,
		Text:      "call tool",
	}); rerr != nil {
		t.Fatalf("run/prompt: %v", rerr)
	}
	ask, params := theAsk(t, h1)
	h1.answer(ask, protocol.DecisionAllow)
	h1.event(string(core.EventRunSettled))

	// Negotiated live_state client sees ask_id on permission history items.
	rawHist1, rerr := h1.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/history (negotiated): %v", rerr)
	}
	var hist1 protocol.HistoryResult
	if err := json.Unmarshal(rawHist1, &hist1); err != nil {
		t.Fatalf("decoding negotiated history: %v", err)
	}
	permCount := 0
	for _, item := range hist1.Items {
		if item.Type == core.HistoryPermission {
			permCount++
			if item.AskID != params.AskID {
				t.Errorf("negotiated permission history item ask_id = %q, want %q", item.AskID, params.AskID)
			}
		}
	}
	if permCount < 2 {
		t.Fatalf("negotiated history had %d permission items, want >= 2 (asked and answered)", permCount)
	}

	if _, rerr := h1.call(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/close: %v", rerr)
	}

	// Non-negotiated client loads the same session and sees NO ask_id field.
	h2 := newHarness(t, factory, wire.Bounds{})
	h2.initialize()
	if _, rerr := h2.call(protocol.MethodSessionLoad, protocol.LoadParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/load (non-negotiated): %v", rerr)
	}
	rawHist2, rerr := h2.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/history (non-negotiated): %v", rerr)
	}
	var hist2Raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rawHist2, &hist2Raw); err != nil {
		t.Fatalf("decoding non-negotiated raw history: %v", err)
	}
	permRawCount := 0
	for _, item := range hist2Raw.Items {
		var typ string
		_ = json.Unmarshal(item["type"], &typ)
		if typ == core.HistoryPermission {
			permRawCount++
			if _, hasAskID := item["ask_id"]; hasAskID {
				t.Errorf("non-negotiated permission history item unexpectedly has ask_id: %v", item)
			}
		}
	}
	if permRawCount < 2 {
		t.Fatalf("non-negotiated history had %d permission items, want >= 2", permRawCount)
	}
}

func TestHistoryPageBudgetForNonNegotiatedClientMatchesToday(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"},
			pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"},
			pootest.Turn{Text: "done", Finish: "stop"},
		)
	})
	factory.unmatched = perm.ActionAsk

	// Record a logged session with two permission asks (4 permission items).
	h1 := newHarness(t, factory, wire.Bounds{})
	h1.initialize()
	rawCreate, rerr := h1.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "logged",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}
	if _, rerr := h1.call(protocol.MethodRunPrompt, protocol.PromptParams{
		SessionID: created.SessionID,
		Text:      "call tool twice",
	}); rerr != nil {
		t.Fatalf("run/prompt: %v", rerr)
	}
	for i := 0; i < 2; i++ {
		ask := h1.ask()
		h1.answer(ask, protocol.DecisionAllow)
	}
	h1.event(string(core.EventRunSettled))

	// Get the full unbudgeted history as a non-negotiated client to compute
	// today's exact item sizes (without ask_id) vs sizes with ask_id.
	rawFull, rerr := h1.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/history (full): %v", rerr)
	}
	var full protocol.HistoryResult
	if err := json.Unmarshal(rawFull, &full); err != nil {
		t.Fatalf("decoding full history: %v", err)
	}
	if _, rerr := h1.call(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/close: %v", rerr)
	}

	// Compute today's total size of the newest items (without ask_id) up to
	// and including the first permission item from the end, so a budget equal
	// to today's size fits all of those items without ask_id, whereas sizing
	// with ask_id overflows the budget and drops at least one item.
	firstPermIdx := -1
	for i, item := range full.Items {
		if item.Type == core.HistoryPermission {
			firstPermIdx = i
			break
		}
	}
	if firstPermIdx <= 0 {
		t.Fatalf("expected permission items after initial records, got firstPermIdx=%d", firstPermIdx)
	}
	todaySize := 0
	for _, item := range full.Items[firstPermIdx:] {
		b, _ := json.Marshal(item)
		// PageWithinByteBudget charges 1 byte per item for the JSON array separator.
		todaySize += len(b) + 1
	}
	wantCount := len(full.Items) - firstPermIdx
	wantHasMore := firstPermIdx > 0

	// Reopen with a non-negotiated client whose HistoryPageBytes equals
	// todaySize.
	h2 := newHarness(t, factory, wire.Bounds{
		HistoryPageBytes: todaySize,
	})
	h2.initialize()
	if _, rerr := h2.call(protocol.MethodSessionLoad, protocol.LoadParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/load: %v", rerr)
	}
	rawPage, rerr := h2.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/history (budgeted): %v", rerr)
	}
	var page protocol.HistoryResult
	if err := json.Unmarshal(rawPage, &page); err != nil {
		t.Fatalf("decoding budgeted history: %v", err)
	}
	if len(page.Items) != wantCount || page.HasMore != wantHasMore {
		t.Fatalf("non-negotiated budgeted history = (len=%d, has_more=%v), want today's (len=%d, has_more=%v) at budget %d",
			len(page.Items), page.HasMore, wantCount, wantHasMore, todaySize)
	}
	if _, rerr := h2.call(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/close (h2): %v", rerr)
	}

	// Confirm the same budget cuts differently for a negotiated client that
	// actually receives ask_id, proving the budget sits on the boundary.
	h3 := newHarness(t, factory, wire.Bounds{
		HistoryPageBytes: todaySize,
	})
	h3.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})
	if _, rerr := h3.call(protocol.MethodSessionLoad, protocol.LoadParams{
		SessionID: created.SessionID,
	}); rerr != nil {
		t.Fatalf("session/load (h3): %v", rerr)
	}
	rawNegPage, rerr := h3.call(protocol.MethodSessionHistory, protocol.HistoryParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/history (negotiated budgeted): %v", rerr)
	}
	var negPage protocol.HistoryResult
	if err := json.Unmarshal(rawNegPage, &negPage); err != nil {
		t.Fatalf("decoding negotiated budgeted history: %v", err)
	}
	if len(negPage.Items) >= wantCount {
		t.Fatalf("negotiated budgeted history fit %d items at budget %d, expected < %d because of ask_id bytes",
			len(negPage.Items), todaySize, wantCount)
	}
}

func TestFactoryOwnsLiveStateCapability(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	factory.disableLiveState = true

	h := newHarness(t, factory, wire.Bounds{})
	rawInit, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "test",
			Version: "test",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: true,
				LiveState:         true,
			},
		},
	})
	if rerr != nil {
		t.Fatalf("poo/initialize: %v", rerr)
	}
	var initObj struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(rawInit, &initObj); err != nil {
		t.Fatalf("decoding initialize capabilities: %v", err)
	}
	if _, ok := initObj.Capabilities["live_state"]; ok {
		t.Errorf("factory with LiveState=false unexpectedly announced capabilities.live_state: %s", string(rawInit))
	}

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "ephemeral",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var createFields map[string]json.RawMessage
	if err := json.Unmarshal(rawCreate, &createFields); err != nil {
		t.Fatalf("decoding create fields: %v", err)
	}
	if _, ok := createFields["opening"]; ok {
		t.Errorf("factory with LiveState=false unexpectedly returned opening: %s", string(rawCreate))
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}

	_, rerr = h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: created.SessionID,
	})
	if rerr == nil || rerr.Code != protocol.CodeMethodNotFound {
		t.Fatalf("session/live_state with LiveState=false factory = %+v, want method_not_found", rerr)
	}
}

func TestWireLiveStateMatchesCoreSnapshotShape(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})
	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "ephemeral",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}
	awaitHint(t, h, created.SessionID, created.Opening, 1)

	rawState, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
		SessionID: created.SessionID,
	})
	if rerr != nil {
		t.Fatalf("session/live_state: %v", rerr)
	}
	var wireResult struct {
		Opening int64           `json:"opening"`
		State   json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal(rawState, &wireResult); err != nil {
		t.Fatalf("decoding live_state result: %v", err)
	}
	coreBytes, err := json.Marshal(factory.lastSession().LiveState())
	if err != nil {
		t.Fatalf("marshaling core LiveState: %v", err)
	}
	if string(wireResult.State) != string(coreBytes) {
		t.Fatalf("wire LiveState JSON differs from core LiveState JSON:\nwire: %s\ncore: %s",
			string(wireResult.State), string(coreBytes))
	}
}

func TestHintRetiresAtMarkClosingAndPumpStops(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	releaseEntered := make(chan struct{})
	releaseProceed := make(chan struct{})
	var releaseOnce sync.Once
	var proceedOnce sync.Once
	proceed := func() { proceedOnce.Do(func() { close(releaseProceed) }) }
	defer proceed()
	factory.onRelease = func() {
		releaseOnce.Do(func() {
			close(releaseEntered)
			<-releaseProceed
		})
	}

	hintQueued := make(chan struct{}, 64)
	h, cw := newControlledHarnessWithHooks(t, factory, wire.Bounds{}, wire.HintHooks{
		OnHintQueued: func() {
			select {
			case hintQueued <- struct{}{}:
			default:
			}
		},
	})
	h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
		LiveState:         true,
	})

	rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "ephemeral",
	})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var created protocol.SessionInfo
	if err := json.Unmarshal(rawCreate, &created); err != nil {
		t.Fatalf("decoding create: %v", err)
	}
	awaitHint(t, h, created.SessionID, created.Opening, 1)
	oldSess := factory.lastSession()
	beforeCloseRev := oldSess.LiveState().Rev

	// Block the writer on a reliable line so any hint queued before close sits
	// unpopped in the output queue and must be withdrawn by markClosing.
	cw.block()
	fillCh := h.callAsync(protocol.MethodSettingsGet, protocol.SettingsParams{})
	select {
	case <-cw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("writer never entered controlled Write")
	}

	// Drain earlier queue signals, publish a new revision, and wait until its
	// hint is actually sitting in the output queue before sending session/close.
drainQueued:
	for {
		select {
		case <-hintQueued:
		default:
			break drainQueued
		}
	}
	if err := oldSess.SetReasoning("high"); err != nil {
		t.Fatalf("SetReasoning before close: %v", err)
	}
	select {
	case <-hintQueued:
	case <-time.After(5 * time.Second):
		t.Fatal("hint for pre-close revision was never queued")
	}

	// Start closing: markClosing retires the pump and withdraws its queued hint
	// before oldSess.Close() publishes admission=closing and before Release.
	closeCh := h.callAsync(protocol.MethodSessionClose, protocol.CloseParams{
		SessionID: created.SessionID,
	})
	select {
	case <-releaseEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("close never reached Release")
	}

	// Also attempt a publish on the old *poo.Session after close has run.
	_ = oldSess.SetReasoning("low")
	if oldSess.LiveState().Rev <= beforeCloseRev {
		t.Fatalf("expected revisions to advance during/after close, got rev %d <= %d", oldSess.LiveState().Rev, beforeCloseRev)
	}

	// Unblock the writer while Release is still paused so any hint not retired
	// before Release is flushed ahead of the sentinel response.
	cw.unblock()

	select {
	case resp := <-fillCh:
		if resp.Error != nil {
			t.Fatalf("fill settings/get failed: %v", resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fill settings/get timed out")
	}
	if _, rerr := h.call(protocol.MethodSettingsGet, protocol.SettingsParams{}); rerr != nil {
		t.Fatalf("pre-release sentinel settings/get failed: %v", rerr)
	}

	proceed()
	select {
	case resp := <-closeCh:
		if resp.Error != nil {
			t.Fatalf("session/close failed: %v", resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session/close timed out")
	}

	// A sentinel reliable response ordered after the close proves no hint for
	// the retired opening was left in the queue or emitted by the stopped pump.
	if _, rerr := h.call(protocol.MethodSettingsGet, protocol.SettingsParams{}); rerr != nil {
		t.Fatalf("sentinel settings/get failed: %v", rerr)
	}
	for {
		select {
		case hint := <-h.hints:
			if hint.SessionID == created.SessionID && hint.Opening == created.Opening {
				t.Fatalf("received unexpected hint for retired opening %d: %+v", created.Opening, hint)
			}
		default:
			return
		}
	}
}

func TestReinitializeUpdatesClientInfoWhileFreezingLiveState(t *testing.T) {
	t.Run("non-negotiated client flips permission_answers", func(t *testing.T) {
		factory := newTestFactory(t, func() core.ChatTransport {
			return pootest.NewTransport(
				pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"},
				pootest.Turn{Text: "done", Finish: "stop"},
			)
		})
		factory.unmatched = perm.ActionAsk

		h := newHarness(t, factory, wire.Bounds{})
		h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: false,
			LiveState:         false,
		})
		// Re-initialize to enable permission_answers (main's behavior).
		h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: true,
			LiveState:         false,
		})

		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: factory.dir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("session/create: %v", rerr)
		}
		var created protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &created); err != nil {
			t.Fatalf("decoding create: %v", err)
		}
		if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
			SessionID: created.SessionID,
			Text:      "call tool",
		}); rerr != nil {
			t.Fatalf("run/prompt: %v", rerr)
		}

		// Wait for either the permission ask or an early run.settled (which
		// happens if PermissionAnswers stayed false and the ask deferred).
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ask := <-h.asks:
				h.answer(ask, protocol.DecisionAllow)
				h.event(string(core.EventRunSettled))
				return
			case evt := <-h.events:
				if evt.Type == string(core.EventRunSettled) {
					t.Fatal("run settled without sending permission/ask after re-initialize flipped permission_answers to true")
				}
			case <-deadline:
				t.Fatal("timed out waiting for permission/ask")
			}
		}
	})

	t.Run("negotiated client keeps live_state across re-initialize", func(t *testing.T) {
		factory := newTestFactory(t, func() core.ChatTransport {
			return pootest.NewTransport(
				pootest.Turn{Calls: []pootest.Call{{Name: "test"}}, Finish: "tool_calls"},
				pootest.Turn{Text: "done", Finish: "stop"},
			)
		})
		factory.unmatched = perm.ActionAsk

		h := newHarness(t, factory, wire.Bounds{})
		rawInit1, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
			ProtocolVersions: []int{protocol.Version},
			Client: protocol.Client{
				Name:    "test",
				Version: "1",
				Capabilities: protocol.ClientCapabilities{
					PermissionAnswers: false,
					LiveState:         true,
				},
			},
		})
		if rerr != nil {
			t.Fatalf("first poo/initialize: %v", rerr)
		}
		var init1 protocol.InitializeResult
		if err := json.Unmarshal(rawInit1, &init1); err != nil {
			t.Fatalf("decoding first initialize: %v", err)
		}
		if !init1.Capabilities.LiveState {
			t.Fatalf("first initialize capabilities.live_state = false, want true")
		}

		// Re-initialize dropping live_state and enabling permission_answers:
		// live_state stays frozen on, while permission_answers updates.
		rawInit2, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
			ProtocolVersions: []int{protocol.Version},
			Client: protocol.Client{
				Name:    "test",
				Version: "2",
				Capabilities: protocol.ClientCapabilities{
					PermissionAnswers: true,
					LiveState:         false,
				},
			},
		})
		if rerr != nil {
			t.Fatalf("second poo/initialize: %v", rerr)
		}
		var init2 protocol.InitializeResult
		if err := json.Unmarshal(rawInit2, &init2); err != nil {
			t.Fatalf("decoding second initialize: %v", err)
		}
		if !init2.Capabilities.LiveState {
			t.Fatalf("second initialize capabilities.live_state = false, want true (frozen from first handshake)")
		}

		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: factory.dir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("session/create: %v", rerr)
		}
		var created protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &created); err != nil {
			t.Fatalf("decoding create: %v", err)
		}
		if created.Opening <= 0 {
			t.Fatalf("opening = %d, want > 0", created.Opening)
		}
		if _, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
			SessionID: created.SessionID,
		}); rerr != nil {
			t.Fatalf("session/live_state after re-initialize failed: %v", rerr)
		}
		if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{
			SessionID: created.SessionID,
			Text:      "call tool",
		}); rerr != nil {
			t.Fatalf("run/prompt: %v", rerr)
		}
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ask := <-h.asks:
				h.answer(ask, protocol.DecisionAllow)
				h.event(string(core.EventRunSettled))
				return
			case evt := <-h.events:
				if evt.Type == string(core.EventRunSettled) {
					t.Fatal("run settled without sending permission/ask after re-initialize flipped permission_answers to true")
				}
			case <-deadline:
				t.Fatal("timed out waiting for permission/ask")
			}
		}
	})

	t.Run("non-negotiated client keeps live_state off across re-initialize", func(t *testing.T) {
		factory := newTestFactory(t, func() core.ChatTransport {
			return pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
		})

		h := newHarness(t, factory, wire.Bounds{})
		init1 := h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: false,
			LiveState:         false,
		})
		if init1.Capabilities.LiveState {
			t.Fatalf("first initialize capabilities.live_state = true, want false")
		}

		// Re-initialize declaring live_state: negotiation is frozen at the first
		// handshake, so the connection keeps main's traffic.
		init2 := h.initializeWithCaps(protocol.ClientCapabilities{
			PermissionAnswers: true,
			LiveState:         true,
		})
		if init2.Capabilities.LiveState {
			t.Fatalf("second initialize capabilities.live_state = true, want false (frozen from first handshake)")
		}

		rawCreate, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{
			WorkingDir: factory.dir,
			Mode:       "ephemeral",
		})
		if rerr != nil {
			t.Fatalf("session/create: %v", rerr)
		}
		var created protocol.SessionInfo
		if err := json.Unmarshal(rawCreate, &created); err != nil {
			t.Fatalf("decoding create: %v", err)
		}
		if created.Opening != 0 {
			t.Errorf("create opening = %d, want 0 for a client that did not negotiate live_state", created.Opening)
		}
		if _, rerr := h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{
			SessionID: created.SessionID,
		}); rerr == nil || rerr.Code != protocol.CodeMethodNotFound {
			t.Errorf("session/live_state after re-initialize = %+v, want method_not_found", rerr)
		}
	})
}
