package wire_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// harness drives a server over a pair of pipes.
//
// The client writes its requests into one pipe and reads the server's
// answers from the other, exactly as a client of `poo serve` does.
type harness struct {
	t *testing.T
	// factory is the factory the server runs with.
	factory *testFactory
	// writer is the client's end of the request stream.
	writer *io.PipeWriter
	// reader reads the server's answers.
	reader *bufio.Reader
	// events are the notifications the server sent.
	events chan event
	// hints are the live_state_changed notifications the server sent.
	hints chan protocol.LiveStateChangedParams
	// views are the view/update notifications the server sent.
	views chan protocol.ViewUpdate
	// resolutions are the permission/resolved notifications the server
	// sent: an ask another connection answered first.
	resolutions chan protocol.ResolvedParams
	// asks are the requests the server sent to the client.
	asks chan *protocol.Request
	// finished is closed when the server returns.
	finished chan struct{}
	// err is why the server returned.
	err error
	// mu guards the fields below it.
	mu sync.Mutex
	// pending are the outstanding requests, by id.
	pending map[string]chan *protocol.Response
	// ids counts the requests the client made.
	ids int
	// stopped reports that the harness was stopped.
	stopped bool
	// gate holds the server's writes while the client is not
	// reading.
	gate *gateWriter
	// stray holds the messages that answered no request.
	stray chan []byte
	// all holds every event the server sent, in order.
	all []event
	// arrivals are the messages the server sent, in the order the
	// client read them: responses and notifications alike.
	arrivals []arrival
}

// gateWriter is a writer the test can hold closed. A write to a
// closed gate blocks until the gate opens. The gate holds its lock
// across the underlying write, so setClosed waits for an in-flight
// write to finish.
type gateWriter struct {
	w io.Writer
	// mu guards closed and parks the writes the closed gate holds.
	mu sync.Mutex
	// cond wakes the writes the closed gate held.
	cond *sync.Cond
	// closed reports that the client stopped reading.
	closed bool
}

func newGateWriter(w io.Writer) *gateWriter {
	g := &gateWriter{w: w}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *gateWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.closed {
		g.cond.Wait()
	}
	return g.w.Write(p)
}

// setClosed holds or releases the server's writes.
func (g *gateWriter) setClosed(closed bool) {
	g.mu.Lock()
	g.closed = closed
	g.mu.Unlock()
	g.cond.Broadcast()
}

// arrival is one message the server sent, as the client read it.
type arrival struct {
	// id is the response's id, when the message is a response.
	id string
	// method is the message's method, when the message is a
	// notification or a request the server sent.
	method string
}

// event is one notification the server sent.
type event struct {
	// Seq is the event's sequence number.
	Seq int64 `json:"seq"`
	// Type names the event.
	Type string `json:"type"`
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// RunID identifies the run, when the event names one.
	RunID string `json:"run_id"`
	// Reason is the settle reason, for a settled run.
	Reason string `json:"reason"`
	// Fields is the whole notification.
	Fields map[string]any `json:"-"`
	// Bytes is how many bytes the notification took in the server's
	// output queue.
	Bytes int `json:"-"`
}

// newHarness starts a server and returns the client that drives it.
func newHarness(t *testing.T, factory *testFactory, bounds wire.Bounds) *harness {
	return newHarnessOnHub(t, factory, bounds, nil)
}

// newHarnessOnHub starts a server on a hub and returns the client that
// drives it. The hub may be shared with the harnesses the test builds
// beside this one.
func newHarnessOnHub(t *testing.T, factory *testFactory, bounds wire.Bounds, hub *wire.Hub) *harness {
	t.Helper()
	return newHarnessFull(t, factory, bounds, hub, nil)
}

// newHarnessWithExtension starts a server that links an extension, or the
// stock one when ext is nil.
func newHarnessWithExtension(t *testing.T, factory *testFactory, bounds wire.Bounds, ext wire.Extension) *harness {
	t.Helper()
	return newHarnessFull(t, factory, bounds, nil, ext)
}

// newHarnessFull starts a server on the hub and with the extension the
// caller names, either possibly nil.
func newHarnessFull(t *testing.T, factory *testFactory, bounds wire.Bounds, hub *wire.Hub, ext wire.Extension) *harness {
	t.Helper()
	return newHarnessServed(t, factory, factory, bounds, hub, ext, nil)
}

// newHarnessFullView starts a hub server with an extension and a view
// host, either possibly nil.
func newHarnessFullView(t *testing.T, factory *testFactory, bounds wire.Bounds, hub *wire.Hub, ext wire.Extension, view func(wire.ViewConn) wire.ViewHost) *harness {
	t.Helper()
	return newHarnessServed(t, factory, factory, bounds, hub, ext, view)
}

// newHarnessServed starts a server over any factory, on the hub and with
// the extension the caller names, either possibly nil, and keeps factory
// as the test factory the harness reports.
func newHarnessServed(t *testing.T, served wire.Factory, factory *testFactory, bounds wire.Bounds, hub *wire.Hub, ext wire.Extension, view func(wire.ViewConn) wire.ViewHost) *harness {
	t.Helper()
	toServerReader, toServerWriter := io.Pipe()
	toClientReader, toClientWriter := io.Pipe()
	gate := newGateWriter(toClientWriter)
	h := &harness{
		t:           t,
		factory:     factory,
		writer:      toServerWriter,
		reader:      bufio.NewReader(toClientReader),
		gate:        gate,
		events:      make(chan event, 1024),
		hints:       make(chan protocol.LiveStateChangedParams, 1024),
		views:       make(chan protocol.ViewUpdate, 1024),
		resolutions: make(chan protocol.ResolvedParams, 1024),
		asks:        make(chan *protocol.Request, 16),
		finished:    make(chan struct{}),
		pending:     map[string]chan *protocol.Response{},
		stray:       make(chan []byte, 16),
	}
	go h.read(toClientReader)
	go func() {
		err := wire.Serve(wire.Options{
			In:        toServerReader,
			Out:       gate,
			Factory:   served,
			Extension: ext,
			Hub:       hub,
			Build: protocol.Build{
				Name:       "poo-test",
				Version:    "test",
				PooVersion: "test",
			},
			Bounds:               bounds,
			View:                 view,
			ResolveAttachments:   factory.resolveAttachments,
			OnSubmissionAccepted: factory.onSubmissionAccepted,
		})
		_ = toClientWriter.Close()
		h.mu.Lock()
		h.err = err
		h.mu.Unlock()
		close(h.finished)
	}()
	t.Cleanup(h.stop)
	return h
}

// read reads the server's messages until the stream ends.
func (h *harness) read(r io.Reader) {
	for {
		line, err := h.reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			h.dispatch(bytes.TrimSpace(line))
		}
		if err != nil {
			return
		}
	}
}

// pause holds the server's writes, which is what a stalled client
// looks like to the server.
//
// On return no write is in flight, and any write the server makes
// from here on blocks until the harness stops.
func (h *harness) pause() {
	h.t.Helper()
	h.gate.setClosed(true)
}

// dispatch hands one message to the client.
func (h *harness) dispatch(line []byte) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *protocol.Error `json:"error"`
		Params json.RawMessage `json:"params"`
		Fields map[string]any  `json:"-"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		return
	}
	a := arrival{}
	if msg.Method != "" {
		a.method = msg.Method
	} else {
		_ = json.Unmarshal(msg.ID, &a.id)
	}
	h.mu.Lock()
	h.arrivals = append(h.arrivals, a)
	h.mu.Unlock()
	switch {
	case msg.Method != "" && len(msg.ID) > 0:
		// The server asks the client something.
		select {
		case h.asks <- &protocol.Request{ID: msg.ID, Method: msg.Method, Params: msg.Params}:
		default:
		}
	case msg.Method == protocol.MethodSessionLiveStateChanged:
		var hint protocol.LiveStateChangedParams
		_ = json.Unmarshal(msg.Params, &hint)
		select {
		case h.hints <- hint:
		default:
		}
	case msg.Method == protocol.MethodPermissionResolved:
		var params protocol.ResolvedParams
		_ = json.Unmarshal(msg.Params, &params)
		select {
		case h.resolutions <- params:
		default:
		}
	case msg.Method == protocol.MethodViewUpdate:
		var update protocol.ViewUpdate
		_ = json.Unmarshal(msg.Params, &update)
		select {
		case h.views <- update:
		default:
		}
	case msg.Method != "":
		var evt event
		_ = json.Unmarshal(msg.Params, &evt)
		_ = json.Unmarshal(msg.Params, &evt.Fields)
		evt.Bytes = len(line) + 1
		h.mu.Lock()
		h.all = append(h.all, evt)
		h.mu.Unlock()
		select {
		case h.events <- evt:
		default:
		}
	default:
		key := string(msg.ID)
		var text string
		if err := json.Unmarshal(msg.ID, &text); err == nil {
			key = text
		}
		h.mu.Lock()
		ch, ok := h.pending[key]
		if ok {
			delete(h.pending, key)
		}
		h.mu.Unlock()
		if ok {
			ch <- &protocol.Response{ID: msg.ID, Result: msg.Result, Error: msg.Error}
			return
		}
		// The message answered no request: the client holds it, so a
		// test can read it.
		select {
		case h.stray <- line:
		default:
		}
	}
}

// arrivalOrder returns the messages the server sent, in the order the
// client read them.
func (h *harness) arrivalOrder() []arrival {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]arrival(nil), h.arrivals...)
}

// notificationsBefore returns the notifications the client read before
// the response to the request the id names.
func (h *harness) notificationsBefore(id string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, a := range h.arrivals {
		if a.id == id {
			return out
		}
		if a.method != "" {
			out = append(out, a.method)
		}
	}
	return nil
}

// write sends a message to the server.
func (h *harness) write(msg any) {
	h.t.Helper()
	line, err := json.Marshal(msg)
	if err != nil {
		h.t.Fatalf("encoding the message: %v", err)
	}
	if _, err := h.writer.Write(append(line, '\n')); err != nil {
		h.t.Fatalf("writing to the server: %v", err)
	}
}

// call makes a request and waits for its answer.
func (h *harness) call(method string, params any) (json.RawMessage, *protocol.Error) {
	h.t.Helper()
	h.mu.Lock()
	h.ids++
	id := strconv.Itoa(h.ids)
	ch := make(chan *protocol.Response, 1)
	h.pending[id] = ch
	h.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	h.write(req)
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-h.finished:
		h.t.Fatalf("the server stopped before it answered %s: %v", method, h.serverErr())
	case <-time.After(20 * time.Second):
		h.t.Fatalf("the server did not answer %s", method)
	}
	return nil, nil
}

// callAsync makes a request and returns a channel for its answer.
//
// A client that waits for a run and closes the session while it waits
// needs both answers, and the second one comes first.
func (h *harness) callAsync(method string, params any) <-chan *protocol.Response {
	h.t.Helper()
	h.mu.Lock()
	h.ids++
	id := strconv.Itoa(h.ids)
	ch := make(chan *protocol.Response, 1)
	h.pending[id] = ch
	h.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	h.write(req)
	return ch
}

// send makes a request without waiting for its answer.
//
// A client that stopped reading never gets the answer, so the test
// sends the request and waits for the server to fail instead.
func (h *harness) send(method string, params any) {
	h.t.Helper()
	h.mu.Lock()
	h.ids++
	id := strconv.Itoa(h.ids)
	h.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	h.write(req)
}

// callRaw makes a request with a raw params object.
func (h *harness) callRaw(method string, params string) (json.RawMessage, *protocol.Error) {
	h.t.Helper()
	h.mu.Lock()
	h.ids++
	id := strconv.Itoa(h.ids)
	ch := make(chan *protocol.Response, 1)
	h.pending[id] = ch
	h.mu.Unlock()
	h.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": json.RawMessage(params)})
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-h.finished:
		h.t.Fatalf("the server stopped before it answered %s: %v", method, h.serverErr())
	case <-time.After(20 * time.Second):
		h.t.Fatalf("the server did not answer %s", method)
	}
	return nil, nil
}

// writeRaw sends a raw line to the server.
func (h *harness) writeRaw(line string) {
	h.t.Helper()
	if _, err := h.writer.Write([]byte(line + "\n")); err != nil {
		h.t.Fatalf("writing to the server: %v", err)
	}
}

// initialize performs the handshake.
func (h *harness) initialize() protocol.InitializeResult {
	h.t.Helper()
	return h.initializeWithCaps(protocol.ClientCapabilities{
		PermissionAnswers: true,
	})
}

// initializeWithCaps performs the handshake with the given client capabilities.
func (h *harness) initializeWithCaps(caps protocol.ClientCapabilities) protocol.InitializeResult {
	h.t.Helper()
	result, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:         "test",
			Version:      "test",
			Capabilities: caps,
		},
	})
	if rerr != nil {
		h.t.Fatalf("the handshake failed: %v", rerr)
	}
	var out protocol.InitializeResult
	if err := json.Unmarshal(result, &out); err != nil {
		h.t.Fatalf("decoding the handshake result: %v", err)
	}
	return out
}

// allEvents returns a snapshot of every event notification read so far.
func (h *harness) allEvents() []event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]event(nil), h.all...)
}

// awaitState waits until the session reports a state.
//
// A run's end is committed before its run.settled event goes out, so a
// test that reads the state after the event sees the run's last state;
// the wait covers a read that arrives with the settle still under way.
func (h *harness) awaitState(t *testing.T, sessionID, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		raw, rerr := h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID})
		if rerr != nil {
			t.Fatalf("the get was refused: %v", rerr)
		}
		var got protocol.GetResult
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("decoding the get result: %v", err)
		}
		if got.State == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the session did not reach the state %q", want)
}

// event waits for a notification of a type.
//
// The events that already arrived are searched first, so a test may ask
// for an event that came before the one it waited for.
func (h *harness) event(kind string) event {
	h.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		h.mu.Lock()
		for _, evt := range h.all {
			if evt.Type == kind {
				h.mu.Unlock()
				return evt
			}
		}
		h.mu.Unlock()
		select {
		case <-h.events:
		case <-deadline:
			h.t.Fatalf("the server sent no %s event", kind)
		}
	}
}

// ask waits for a permission ask and returns it.
func (h *harness) ask() *protocol.Request {
	h.t.Helper()
	select {
	case req := <-h.asks:
		return req
	case <-time.After(20 * time.Second):
		h.t.Fatal("the server sent no permission ask")
	}
	return nil
}

// answer answers a permission ask.
func (h *harness) answer(req *protocol.Request, decision string) {
	h.t.Helper()
	h.answerWith(req, map[string]any{"decision": decision})
}

// answerWith answers a request the server sent with the result object
// the client chose.
func (h *harness) answerWith(req *protocol.Request, result map[string]any) {
	h.t.Helper()
	h.write(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(req.ID),
		"result":  result,
	})
}

// closeInput closes the client's end of the request stream, which is
// the server's cue to tear down.
func (h *harness) closeInput() {
	h.t.Helper()
	_ = h.writer.Close()
}

// wait waits for the server to return.
func (h *harness) wait() error {
	h.t.Helper()
	select {
	case <-h.finished:
		return h.serverErr()
	case <-time.After(30 * time.Second):
		h.t.Fatal("the server did not stop")
	}
	return nil
}

// serverErr returns why the server returned.
func (h *harness) serverErr() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// stop ends the harness.
func (h *harness) stop() {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.stopped = true
	h.mu.Unlock()
	// The gate opens, so a write the server is holding ends and no
	// goroutine is left behind.
	h.gate.setClosed(false)
	_ = h.writer.Close()
	select {
	case <-h.finished:
	case <-time.After(30 * time.Second):
		h.t.Error("the server did not stop")
	}
}

// testFactory builds the sessions the tests serve.
//
// The factory is the seam the server has: it builds the sessions over
// a scripted transport and a store in a temporary directory.
type testFactory struct {
	t *testing.T
	// dir is where the session logs live.
	dir string
	// transport builds the transport of a session.
	transport            func() core.ChatTransport
	inputs               []core.Modality
	resolveAttachments   wire.AttachmentResolver
	onSubmissionAccepted func(wire.SubmissionAcceptance)
	// unmatched is the action for a side-effecting call no rule covers.
	unmatched perm.Action
	// onCreate fires an event while a session is created, when it is
	// set.
	onCreate func(core.Observer)
	// onCreateSession runs against the newly built session before Create returns.
	onCreateSession func(*core.Session)
	// onLoad fires an event while a session is loaded, when it is set.
	onLoad func(core.Observer)
	// wrapLoadStore wraps the opened store and adds extra options on Load,
	// when it is set.
	wrapLoadStore func(session.Store) (session.Store, []core.Option)
	// onRelease runs after store.Close inside Release, when it is set.
	onRelease func()
	// autoResume enables WithAutoResume(true) on Load when set.
	autoResume bool
	// nextSessionID overrides the next generated session id when non-empty.
	nextSessionID string
	// onCall runs inside every test tool call, when it is set.
	onCall func()
	// toolClass overrides testTool's class when non-empty (defaults to side_effecting).
	toolClass core.ToolKind
	// disableLiveState turns off Capabilities().LiveState when set.
	disableLiveState bool
	// skills are the skills the factory's sessions list.
	skills []protocol.SkillInfo
	// reasoningLevels overrides the test model's reasoning levels when non-empty.
	reasoningLevels []string
	// compactor and compactorFor configure session compaction for tests.
	compactor    core.Compactor
	compactorFor func(string) (core.Compactor, error)
	// settings returns the settings the factory reports, when it is
	// set.
	settings func() (map[string]any, error)
	// mu guards the fields below it.
	mu sync.Mutex
	// sessions are the sessions the factory built.
	sessions []*core.Session
	// crashStore is the store the factory opened last, for a crash
	// simulation: a close of it is the process dying.
	crashStore session.Store
	// released counts the sessions that were released.
	released int
	// ids numbers the sessions.
	ids int
	// flushErr is the failure a session's flush returns, when it is set.
	flushErr error
	// prompt are the prompt changes the session is built with.
	prompt []func(*prompt.Builder)
}

// newTestFactory returns a factory over a temporary directory.
func newTestFactory(t *testing.T, transport func() core.ChatTransport) *testFactory {
	t.Helper()
	return &testFactory{
		t:         t,
		dir:       t.TempDir(),
		transport: transport,
		unmatched: perm.ActionAllow,
	}
}

// Profiles returns the profiles the binary offers.
func (f *testFactory) Profiles() []protocol.ProfileInfo {
	return []protocol.ProfileInfo{{
		Name:      "code",
		Tools:     f.toolInfos(),
		Unmatched: string(f.unmatched),
	}}
}

// DefaultProfile returns the profile a session runs under when its
// params name none.
func (f *testFactory) DefaultProfile() string { return "code" }

// Capabilities returns what this binary can do.
func (f *testFactory) Capabilities() protocol.Capabilities {
	return protocol.Capabilities{
		Decider:     false,
		Compaction:  true,
		Persistence: []string{"ephemeral", "logged", "durable"},
		Jobs:        false,
		// The history items carry their records' origins.
		HistoryOrigin: true,
		LiveState:     !f.disableLiveState,
	}
}

// Roles returns the models this binary talks to.
func (f *testFactory) Roles() protocol.ModelRoles {
	return protocol.ModelRoles{Chat: "test-model"}
}

// Create builds a session.
func (f *testFactory) Create(ctx context.Context, params protocol.CreateParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	mode := params.Mode
	if mode == "" {
		mode = "logged"
	}
	store, err := f.openStore(mode)
	if err != nil {
		return nil, nil, err
	}
	recorder := &session.Recording{Store: store}
	f.mu.Lock()
	f.ids++
	id := "sess-" + strconv.Itoa(f.ids)
	if f.nextSessionID != "" {
		id = f.nextSessionID
		f.nextSessionID = ""
	}
	f.mu.Unlock()
	model := f.model()
	if _, err := store.Create(ctx, &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  id,
			Mode:       mode,
			CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
			WorkingDir: f.dir,

			Tools: f.pooTools(),

			Profile: "code",
			Roles:   core.ModelRoles{Chat: &model}, Model: core.SessionModel{ModelID: "test-model"},

			ContextLimit: 8192,
			ToolsMode:    "native"},
	}); err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	policy, err := f.policy(env)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	var sink core.RecordSink = recorder
	if f.flushErr != nil {
		sink = &flushErrorSink{RecordSink: recorder, err: f.flushErr}
	}
	workDir := params.WorkingDir
	if workDir == "" {
		workDir = f.dir
	}
	sess, err := core.New(core.Options{
		Transport:    f.transport(),
		Tools:        map[string]core.Tool{"test": testTool{onCall: f.onCall, class: f.effectiveToolClass()}},
		ToolOrder:    []string{"test"},
		Sink:         sink,
		SessionID:    id,
		Model:        f.model(),
		Profile:      "code",
		Profiles:     []core.Profile{{Name: "code", Tools: f.pooTools()}},
		Build:        core.BuildInfo{Name: "poo-test", Version: "test"},
		WorkingDir:   workDir,
		ToolsMode:    "native",
		Compactor:    f.compactor,
		CompactorFor: f.compactorFor,
		Prompt:       f.prompt,
	}, core.WithObserver(env.Observer), core.WithPolicy(policy))
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, sess)
	f.crashStore = store
	f.mu.Unlock()
	if f.onCreateSession != nil {
		f.onCreateSession(sess)
	}
	if f.onCreate != nil {
		f.onCreate(env.Observer)
	}
	info := &wire.Info{
		Mode:    mode,
		Tools:   f.toolInfos(),
		Skills:  f.skills,
		Models:  f.Roles(),
		Records: recorder.Records,
		Release: func() error {
			err := store.Close()
			if f.onRelease != nil {
				f.onRelease()
			}
			f.mu.Lock()
			f.released++
			f.mu.Unlock()
			return err
		},
	}
	// The client reads the warning with the session it built, as a
	// real factory's client does.
	if warning := perm.WireClientWarning(policy, policy.Askers(), env.Client); warning != "" {
		info.Warnings = append(info.Warnings, warning)
	}
	return sess, info, nil
}

// Load opens a recorded session.
func (f *testFactory) Load(ctx context.Context, params protocol.LoadParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	// The store is the session's own mode: a durable session's
	// unsettled run is planned for a continuation by the store's
	// recovery, and the plan needs the store's durable options.
	meta, err := session.MetadataOf(f.dir, params.SessionID)
	if err != nil {
		return nil, nil, err
	}
	store, err := f.openStore(string(meta.Mode))
	if err != nil {
		return nil, nil, err
	}
	loadStore := store
	loadOpts := []core.Option{core.WithObserver(env.Observer)}
	if f.wrapLoadStore != nil {
		var extra []core.Option
		loadStore, extra = f.wrapLoadStore(store)
		loadOpts = append(loadOpts, extra...)
	}
	recorder := &session.Recording{Store: loadStore}
	policy, err := f.policy(env)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	loadOpts = append(loadOpts, core.WithPolicy(policy))
	if f.autoResume {
		loadOpts = append(loadOpts, core.WithAutoResume(true))
	}
	resumed, err := session.Resume(ctx, recorder, params.SessionID, core.Options{
		Transport:  f.transport(),
		Tools:      map[string]core.Tool{"test": testTool{onCall: f.onCall, class: f.effectiveToolClass()}},
		ToolOrder:  []string{"test"},
		Model:      f.model(),
		Profiles:   []core.Profile{{Name: "code", Tools: f.pooTools()}},
		Build:      core.BuildInfo{Name: "poo-test", Version: "test"},
		WorkingDir: f.dir,
		ToolsMode:  "native",
	}, loadOpts...)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, resumed.Session)
	f.mu.Unlock()
	if f.onLoad != nil {
		f.onLoad(env.Observer)
	}
	loaded := resumed.Loaded
	var lastSeq int64
	for _, rec := range loaded.Records {
		if seq := rec.Meta().Seq; seq > lastSeq {
			lastSeq = seq
		}
	}
	info := &wire.Info{
		Mode:             string(loaded.Metadata.Mode),
		SessionDir:       f.dir,
		Tools:            f.toolInfos(),
		Models:           f.Roles(),
		RecoveredTail:    loaded.RecoveredTail,
		InterruptedRuns:  resumed.Restored.Interrupted,
		Warnings:         resumed.Restored.Warnings,
		HistoryBeforeSeq: lastSeq + 1,
		Lineage:          loaded.Metadata.Lineage,
		Records:          func() []core.Record { return recorder.RecordsWith(loaded.Records) },
		Release: func() error {
			err := store.Close()
			if f.onRelease != nil {
				f.onRelease()
			}
			f.mu.Lock()
			f.released++
			f.mu.Unlock()
			return err
		},
	}
	if warning := perm.WireClientWarning(policy, policy.Askers(), env.Client); warning != "" {
		info.Warnings = append(info.Warnings, warning)
	}
	return resumed.Session, info, nil
}

// Fork copies a session up to a cut into a new session.
//
// It is the fork the server's factory serves, over the test's store: the
// copy is the session package's, and the new session is opened the way a
// load opens one.
func (f *testFactory) Fork(ctx context.Context, params protocol.ForkParams, env wire.FactoryEnv) (*core.Session, *wire.Info, error) {
	forked, err := session.Fork(ctx, f.dir, params.SessionID, params.AtSeq, core.BuildInfo{Name: "poo-test", Version: "test"})
	if err != nil {
		return nil, nil, err
	}
	return f.Load(ctx, protocol.LoadParams{SessionID: forked.SessionID, SessionDir: f.dir}, env)
}

// Configure applies a configuration change to a session.
func (f *testFactory) Configure(ctx context.Context, sess *core.Session, params protocol.ConfigureParams) (protocol.ConfigureResult, error) {
	if params.Models != nil && params.Models.Chat != "" && params.Models.Chat != "test-model" {
		return protocol.ConfigureResult{}, core.ErrUnknownModel
	}
	if params.Reasoning != "" {
		if err := sess.SetReasoning(params.Reasoning); err != nil {
			return protocol.ConfigureResult{}, err
		}
	}
	return protocol.ConfigureResult{Models: f.Roles(), Reasoning: sess.ReasoningLevel()}, nil
}

// Models returns the effective model catalog.
func (f *testFactory) Models(ctx context.Context, refresh bool) ([]protocol.ModelInfo, error) {
	model := f.model()
	return []protocol.ModelInfo{{
		Name:            "test-model",
		ModelID:         "test-model",
		API:             string(core.APIChatCompletions),
		Ops:             []string{string(core.OpChat)},
		ContextLimit:    8192,
		ToolsMode:       "native",
		ReasoningLevels: model.ReasoningLevels,
	}}, nil
}

// Settings returns the effective settings.
func (f *testFactory) Settings(ctx context.Context) (map[string]any, error) {
	if f.settings != nil {
		return f.settings()
	}
	return map[string]any{"version": 1}, nil
}

// openStore opens the store a session's records live in.
func (f *testFactory) openStore(mode string) (session.Store, error) {
	if mode == string(session.ModeEphemeral) {
		return session.NewMemory(), nil
	}
	build := session.WithBuild(core.BuildInfo{Name: "poo-test", Version: "test"})
	if mode == string(session.ModeDurable) {
		return session.NewStore(f.dir, build, session.WithDurableOptions(session.DurableOptions{}))
	}
	return session.NewStore(f.dir, build)
}

// crash closes the session's store without settling the session, which
// is what a dead process leaves behind: the records hold the run the
// process was in, and the next load recovers it.
func (f *testFactory) crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.crashStore != nil {
		_ = f.crashStore.Close()
		f.crashStore = nil
	}
}

// policy builds the permission policy of a session.
//
// The wire asker is in the chain, so a client that declared the
// permission_answers capability is asked about the calls the policy
// wants to ask about.
func (f *testFactory) policy(env wire.FactoryEnv) (*perm.Policy, error) {
	opts := perm.Options{Unmatched: f.unmatched, WorkingDir: f.dir}
	if env.Client != nil {
		opts.Askers = []perm.Asker{perm.NewWireAsker(env.Client, 0)}
	}
	return perm.New(opts)
}

// model returns the descriptor of the chat model.
func (f *testFactory) model() core.ModelInfo {
	levels := f.reasoningLevels
	if len(levels) == 0 {
		levels = []string{"off", "low", "high"}
	}
	return core.ModelInfo{
		ModelID:      "test-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		Inputs:       f.inputs,
		ContextLimit: 8192,
		Tools:        core.ToolCalling{Mode: core.ToolsNative},
		// The model thinks when it is asked to, at the levels its endpoint
		// knows: a wire test cycles them the way a client does.
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: levels,
	}
}

// effectiveToolClass returns the class of the test tool.
func (f *testFactory) effectiveToolClass() core.ToolKind {
	if f.toolClass != "" {
		return f.toolClass
	}
	return core.ClassSideEffecting
}

// toolInfos returns the tools the sessions offer.
func (f *testFactory) toolInfos() []protocol.ToolInfo {
	return []protocol.ToolInfo{{
		Name:       "test",
		Class:      string(f.effectiveToolClass()),
		Background: string(core.BackgroundNever),
	}}
}

// pooTools returns the tools the sessions link.
func (f *testFactory) pooTools() []core.ToolInfo {
	return []core.ToolInfo{{
		Name:       "test",
		Class:      f.effectiveToolClass(),
		Background: core.BackgroundNever,
	}}
}

// lastSession returns the session the factory built last.
func (f *testFactory) lastSession() *core.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) == 0 {
		return nil
	}
	return f.sessions[len(f.sessions)-1]
}

// releasedSessions returns how many sessions were released.
func (f *testFactory) releasedSessions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.released
}

// flushErrorSink wraps a sink whose flush fails.
type flushErrorSink struct {
	core.RecordSink
	err error
}

// Flush returns the configured failure.
func (s *flushErrorSink) Flush(ctx context.Context) error { return s.err }

// testTool is a side-effecting tool the scripted model calls.
type testTool struct {
	// onCall runs inside the call, when it is set.
	onCall func()
	// class is the tool's class; defaults to side_effecting when empty.
	class core.ToolKind
}

// Spec describes the tool.
func (t testTool) Spec() core.ToolSpec {
	class := t.class
	if class == "" {
		class = core.ClassSideEffecting
	}
	return core.ToolSpec{
		Name:        "test",
		Description: "a tool the tests call",
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Class:       class,
	}
}

// Prepare validates the call's arguments.
func (testTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	return testPrepared{}, nil
}

// Call runs the tool.
func (t testTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if t.onCall != nil {
		t.onCall()
	}
	return core.ToolResult{Text: "the tool ran"}, nil
}

// testPrepared is a validated call of the test tool.
type testPrepared struct{}

// Summary describes the call.
func (testPrepared) Summary() string { return "the test tool" }
