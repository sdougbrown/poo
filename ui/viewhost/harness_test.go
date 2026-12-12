package viewhost

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// fakeSource is a session's live state that a test publishes revisions to.
type fakeSource struct {
	mu      sync.Mutex
	state   core.LiveState
	changed chan struct{}
}

func newFakeSource(state core.LiveState) *fakeSource {
	state.Rev = 1
	return &fakeSource{state: state, changed: make(chan struct{})}
}

// LiveState returns a copy, as the session's does, so a revision the test
// publishes later never changes a state the owner already read.
func (s *fakeSource) LiveState() core.LiveState {
	s.mu.Lock()
	defer s.mu.Unlock()
	encoded, err := json.Marshal(s.state)
	if err != nil {
		panic(err)
	}
	var copied core.LiveState
	if err := json.Unmarshal(encoded, &copied); err != nil {
		panic(err)
	}
	return copied
}

func (s *fakeSource) LiveStateChanged() (int64, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Rev, s.changed
}

// publish commits one revision, the way the session's bus does: the change
// and the revision step together, then the waiters wake.
func (s *fakeSource) publish(change func(*core.LiveState)) {
	s.mu.Lock()
	change(&s.state)
	s.state.Rev++
	changed := s.changed
	s.changed = make(chan struct{})
	s.mu.Unlock()
	close(changed)
}

// fakeConn is the connection a host is built with: it answers the methods a
// test routes and records the updates the host sends.
type fakeConn struct {
	mu sync.Mutex
	// answer answers a dispatched method; nil answers {}.
	answer func(method string, params any) (json.RawMessage, *protocol.Error)
	// dispatched are the methods dispatched, with their params encoded.
	dispatched []dispatched
	// sends are the updates the host sent, in order.
	sends []protocol.ViewUpdate
	// result is what SendView answers.
	result  wire.SendResult
	onDrain func(string)
	// queueBytes overrides the queue bound a host clamps its budget to;
	// zero takes the wire's default.
	queueBytes int
	// permissionAnswers is what the client declared.
	permissionAnswers bool
}

type dispatched struct {
	method string
	params json.RawMessage
}

func (c *fakeConn) Dispatch(method string, params any) (json.RawMessage, *protocol.Error) {
	encoded, _ := json.Marshal(params)
	c.mu.Lock()
	c.dispatched = append(c.dispatched, dispatched{method: method, params: encoded})
	answer := c.answer
	c.mu.Unlock()
	if answer != nil {
		return answer(method, params)
	}
	return json.RawMessage("{}"), nil
}

func (c *fakeConn) SendView(sessionID string, update protocol.ViewUpdate) wire.SendResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result == wire.SendQueued {
		update.SessionID = sessionID
		c.sends = append(c.sends, update)
	}
	return c.result
}

func (c *fakeConn) OnDrain(fn func(string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onDrain = fn
}

// QueueBytes is the queue bound a host clamps its budget to. Tests that
// need a small queue override the field.
func (c *fakeConn) QueueBytes() int {
	if c.queueBytes > 0 {
		return c.queueBytes
	}
	return wire.DefaultQueueBytes
}

func (c *fakeConn) PermissionAnswers() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.permissionAnswers
}

func (c *fakeConn) setResult(result wire.SendResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.result = result
}

// drained runs the drain callback the host registered.
func (c *fakeConn) drained(sessionID string) {
	c.mu.Lock()
	fn := c.onDrain
	c.mu.Unlock()
	fn(sessionID)
}

func (c *fakeConn) updates() []protocol.ViewUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.ViewUpdate(nil), c.sends...)
}

// updatesFor returns the updates the host sent for one session, in order.
func (c *fakeConn) updatesFor(sessionID string) []protocol.ViewUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []protocol.ViewUpdate
	for _, update := range c.sends {
		if update.SessionID == sessionID {
			out = append(out, update)
		}
	}
	return out
}

// routed returns the dispatched calls that were not the catalog listing.
func (c *fakeConn) routed() []dispatched {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []dispatched
	for _, d := range c.dispatched {
		if d.method != protocol.MethodModelsList {
			out = append(out, d)
		}
	}
	return out
}

// fakeClock is a clock that moves only when a test advances it.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
}

type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	at := c.now.Add(d)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, clockWaiter{at: at, ch: ch})
	return ch
}

// advance moves the clock and fires the waiters it passes.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.now) {
			w.ch <- c.now
			continue
		}
		kept = append(kept, w)
	}
	c.waiters = kept
	c.mu.Unlock()
}

// testCatalog is the catalog the fake connection lists: an effort model with
// levels, a second chat model, and a model that serves no chat.
var testCatalog = protocol.ModelsResult{Models: []protocol.ModelInfo{
	{Name: "flash", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: []string{"low", "medium", "high"}},
	{Name: "pro", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: []string{"low", "high"}},
	{Name: "embedder", Ops: []string{"embed"}},
}}

// catalogAnswer is the encoded models/list answer.
func catalogAnswer() json.RawMessage {
	encoded, err := json.Marshal(testCatalog)
	if err != nil {
		panic(err)
	}
	return encoded
}

// idleState is a session between runs on the flash model.
func idleState() core.LiveState {
	return core.LiveState{
		Session:   core.LiveSession{ID: "s1", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"},
		Admission: "open",
		Model:     core.LiveModel{Chat: "flash", Reasoning: "medium", ReasoningMode: "effort", ReasoningLevels: []string{"low", "medium", "high"}, ContextLimit: 200000},
		Context:   core.LiveContext{Limit: 200000},
	}
}

// activeRun puts a state in an active run.
func activeRun(state *core.LiveState) {
	state.Admission = "busy"
	state.Run = &core.LiveRun{ID: "run1", Phase: "active"}
}

// settle ends a state's run.
func settle(state *core.LiveState) {
	state.Admission = "open"
	state.Run = nil
	state.Calls = nil
}

// testHost is a host on a fake connection and clock, with one session whose
// live state the test publishes.
type testHost struct {
	t     *testing.T
	host  *Host
	conn  *fakeConn
	clock *fakeClock
	src   *fakeSource
}

// newTestHost builds a host and opens session s1 on it.
func newTestHost(t *testing.T, opts Options, state core.LiveState) *testHost {
	t.Helper()
	clock := newFakeClock()
	opts.Clock = clock
	conn := &fakeConn{answer: func(method string, params any) (json.RawMessage, *protocol.Error) {
		if method == protocol.MethodModelsList {
			return catalogAnswer(), nil
		}
		return json.RawMessage("{}"), nil
	}}
	host := New(opts)(conn).(*Host)
	src := newFakeSource(state)
	host.sessionOpened("s1", src)
	th := &testHost{t: t, host: host, conn: conn, clock: clock, src: src}
	t.Cleanup(host.CloseAll)
	return th
}

// projection returns the session's projection.
func (th *testHost) projection() *projection {
	th.t.Helper()
	p := th.host.projection("s1")
	if p == nil {
		th.t.Fatal("the host holds no projection of s1")
	}
	return p
}

// open opens a view on s1 and fails on a refusal.
func (th *testHost) open() protocol.ViewSnapshot {
	th.t.Helper()
	snapshot, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s1", Width: 120, Height: 40})
	if rerr != nil {
		th.t.Fatalf("view/open: %v", rerr)
	}
	return snapshot
}

// sync waits until the owner has read every revision published and acted on
// every deadline the clock has passed.
func (th *testHost) sync() {
	th.t.Helper()
	th.syncSession("s1")
}

// syncSession is sync for any session on the host, so a test can drive a
// sibling whose view nobody watches.
func (th *testHost) syncSession(id string) {
	th.t.Helper()
	p := th.host.projection(id)
	if p == nil {
		th.t.Fatalf("the host holds no projection of %s", id)
	}
	if rerr := p.call(p.catchUp); rerr != nil {
		th.t.Fatalf("%s's owner is gone: %v", id, rerr)
	}
}

// flush lets the coalescing window pass and waits for what it sends.
func (th *testHost) flush() {
	th.t.Helper()
	th.sync()
	th.clock.advance(coalesceWindow)
	th.sync()
}

// intent sends a view/intent with raw arguments.
func (th *testHost) intent(name, args string) (json.RawMessage, *protocol.Error) {
	var raw json.RawMessage
	if args != "" {
		raw = json.RawMessage(args)
	}
	return th.host.Intent(protocol.ViewIntentParams{SessionID: "s1", Intent: name, Args: raw})
}

// stateOf decodes the client state a snapshot or update carries.
func stateOf(t *testing.T, raw json.RawMessage) protocol.LiveState {
	t.Helper()
	var state protocol.LiveState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decoding the view's state: %v", err)
	}
	return state
}

// viewed is what a client holds after applying a snapshot and the updates
// after it, by the view surface's rules.
func viewed(snapshot protocol.ViewSnapshot, updates []protocol.ViewUpdate) protocol.ViewUpdate {
	held := protocol.ViewUpdate{View: snapshot.View, Rev: snapshot.Rev, Full: true,
		Slots: snapshot.Slots, Availability: snapshot.Availability, State: snapshot.State}
	for _, update := range updates {
		held, _ = held.Coalesce(update)
	}
	return held
}

// blockingGit is a git runner whose reads wait for the test, ignoring their
// context, so a result can land after the view that asked for it is gone.
type blockingGit struct {
	mu      sync.Mutex
	calls   int
	release []chan string
	started chan struct{}
}

func newBlockingGit() *blockingGit {
	return &blockingGit{started: make(chan struct{}, 16)}
}

func (g *blockingGit) run(ctx context.Context, dir string, argv []string) ([]byte, error) {
	ch := make(chan string)
	g.mu.Lock()
	g.calls++
	g.release = append(g.release, ch)
	g.mu.Unlock()
	g.started <- struct{}{}
	// The read ends when its context does, as a real runner's does: a close
	// cancels the projection's reads, and a test that leaked the goroutine
	// would leave it consuming the next test's reads.
	var branch string
	select {
	case branch = <-ch:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// A root the session chose is read for its metadata: rev-parse answers
	// the branch and rev-list the distance. Any other read is the porcelain
	// status the session's own directory gets.
	for _, arg := range argv {
		if arg == "rev-parse" {
			return []byte(branch + "\n"), nil
		}
		if arg == "rev-list" {
			return []byte("0\t0\n"), nil
		}
	}
	return []byte("# branch.oid abc\n# branch.head " + branch + "\n"), nil
}

func (g *blockingGit) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// awaitValue waits for what a channel announces. The cap only catches an
// announcement that never comes; a healthy one ends the wait.
func awaitValue[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never came", what)
		var zero T
		return zero
	}
}

// siblingOf returns the row a session published to the connection's fleet,
// empty before its owner's first pass.
func (p *projection) siblingOf() plugin.Sibling {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()
	return p.host.rows[p.id]
}
