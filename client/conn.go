// Package client holds the client's end of poo's wire.
//
// A connection is a JSON-RPC 2.0 peer over the server's pipes: it writes
// requests, demuxes the server's answers, events and permission asks, and —
// when the caller asks for it — reads the live-state contract. Every Go client
// of a poo server talks through this package, so a client speaks one
// connection implementation rather than one of its own.
//
// The package imports the standard library and the wire contract, and nothing
// else, so a client can depend on it without pulling the serving side of poo
// in. The API's reference page is docs/extending/go-client.md, linked from the
// wire protocol's page in the same directory.
package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// CallTimeout is how long a call waits for the server's answer.
//
// The calls a session answers immediately come back in milliseconds;
// the timeout is for a slow machine, not a slow model: a run streams
// its events while the prompt's answer has been in for a while.
const CallTimeout = 2 * time.Minute

// EventBacklog is how many events wait for the main loop. The loop
// renders between reads, and a model streams one delta per token. A
// terminal write or a frame paint can fall behind that stream. The
// backlog holds as many messages as the server's output queue
// (wire.DefaultQueueMessages). A full backlog means the client stopped
// reading, not that it paused.
const EventBacklog = 10000

// The failures a connection reports against itself rather than against one
// method.
var (
	// ErrServerClosed says the server stopped answering: its output ended,
	// so every call still waiting fails with it.
	ErrServerClosed = errors.New("the server closed the connection")
	// ErrEventBacklog means the client stopped reading the server's
	// events and dropped the connection itself.
	ErrEventBacklog = errors.New("the session fell behind the server's events")
	// ErrNoOpening says the connection never opened the session a pull
	// or call was for: a server that does not serve live state never
	// registers the session the create or load opened.
	ErrNoOpening = errors.New("the connection did not open this session")
	// ErrNoNewState says a live-state pull found nothing newer than the
	// revision the connection already applied. A caller pulls on every
	// wake, so the wake that covered a revision the caller has seen ends
	// here instead of rendering the same state twice.
	ErrNoNewState = errors.New("the live state is not newer than the one applied")
	// errLiveStateOff says the connection never declared the live-state
	// contract, so there is nothing to pull.
	errLiveStateOff = errors.New("the connection did not declare live_state")
)

// Options are the contracts a connection declares when it starts.
type Options struct {
	// View is the view surface the connection declares, nil for none. A
	// view connection reads view/update into the accumulators TakeView
	// drains. The server negotiates view only alongside live_state, so a
	// connection that declares it speaks live state too.
	View *protocol.ViewCapability
	// LiveState says the connection speaks the live-state contract. The
	// handshake declares the capability, the reader wakes a puller for the
	// hints that follow, and LiveState reads the snapshots. A live
	// connection's handshake params must decode into
	// protocol.InitializeParams — the capability is injected by decoding
	// and re-encoding them, so extra fields a superset struct carries
	// would be dropped from the wire.
	LiveState bool
}

// Option changes a connection's options when it starts.
type Option func(*Options)

// WithLiveState declares the live_state capability on the handshake.
//
// The capability is not the caller's to declare: a session answers hints and
// opening numbers only to a client that asked for them, and a live-state
// connection is what makes the pull side consistent with the wake side.
func WithLiveState() Option {
	return func(opts *Options) {
		opts.LiveState = true
	}
}

// WithView declares the view surface on the handshake, and the live_state
// capability it requires.
//
// The connection then keeps the latest view update per session for TakeView,
// and wakes ViewReady when one arrives.
func WithView(capability protocol.ViewCapability) Option {
	return func(opts *Options) {
		opts.View = &capability
		opts.LiveState = true
	}
}

// Conn is the client's end of the wire: a JSON-RPC 2.0 peer over the
// server's pipes.
//
// The reader goroutine reads one object per line and demuxes it: an
// answer goes to the call that waits for it, an event notification to
// the event channel, a permission ask to the ask channel, and a
// live-state hint to the session it wakes.
type Conn struct {
	// mu guards the writer, the pending map and the reader's failure.
	mu sync.Mutex
	// w writes to the server's input.
	w io.Writer
	// next is the id of the client's next request.
	next int
	// pending holds the call each in-flight request waits on, by
	// its id.
	pending map[int]*pendingCall
	// err is the reader's failure, nil while the connection is whole.
	err error

	// events carries the session's events, in arrival order.
	events chan protocol.Event
	// asks carries the server's permission asks, with the raw request
	// id the answer echoes.
	asks chan Ask
	// done is closed when the reader returns.
	done chan struct{}
	// live is the live-state bookkeeping, nil when the connection did not
	// declare the contract.
	live *live
	// view holds the view updates not yet taken, nil when the connection
	// did not declare the view surface.
	view *views
	// models carries one wake per catalog change the server reported.
	models chan struct{}
}

// Ask is one permission request from the server.
type Ask struct {
	// ID is the opaque request ID to echo, not Params.AskID.
	ID json.RawMessage
	// Params is the ask itself.
	Params protocol.AskParams
}

// rpcResult is one answer from the server.
type rpcResult struct {
	// raw is the result, for a call that succeeded.
	raw json.RawMessage
	// err is the failure, for a call the server refused.
	err *protocol.Error
}

// pendingCall is one request the client is waiting on.
type pendingCall struct {
	// method is the request's method, which the answer does not repeat.
	method string
	// ch carries the answer to the call that waits on it.
	ch chan rpcResult
}

// Start runs the reader over the server's output and returns the connection
// the caller writes requests through.
func Start(stdout io.Reader, stdin io.Writer, opts ...Option) *Conn {
	var options Options
	for _, opt := range opts {
		opt(&options)
	}
	c := &Conn{
		w:       stdin,
		pending: map[int]*pendingCall{},
		events:  make(chan protocol.Event, EventBacklog),
		asks:    make(chan Ask, 8),
		done:    make(chan struct{}),
	}
	if options.LiveState {
		c.live = newLive()
	}
	if options.View != nil {
		c.view = newViews(*options.View)
	}
	c.models = make(chan struct{}, 1)
	go c.read(stdout)
	return c
}

// Events returns the session's events, in arrival order.
//
// The channel closes when the connection does, so a loop that selects on it
// reads the end of the wire as a closed channel rather than a stall.
func (c *Conn) Events() <-chan protocol.Event {
	return c.events
}

// Asks returns the server's permission requests in wire order.
//
// The channel closes when the connection does.
func (c *Conn) Asks() <-chan Ask {
	return c.asks
}

// Done returns the channel closed when the reader returns.
func (c *Conn) Done() <-chan struct{} {
	return c.done
}

// Err returns the reader's failure, nil while the connection is whole.
//
// The reader sets it before it closes Done, so a caller that saw Done closed
// reads the failure that ended it.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// setErr records the reader's failure. The first one wins: the cause is set
// where the reader gave up, and what the pipes did afterwards is the effect.
func (c *Conn) setErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
	}
}

// read reads the server's lines and demuxes them.
func (c *Conn) read(r io.Reader) {
	if closer, ok := r.(io.Closer); ok {
		defer closer.Close()
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		if !c.line(scanner.Bytes()) {
			// The client gives up here, not the server: the
			// failure names the side that stopped.
			c.setErr(fmt.Errorf("client: %w: %d were waiting", ErrEventBacklog, cap(c.events)))
			break
		}
	}
	// A read that failed is the local side of the wire, not the server
	// closing it: the failure says which, and the session exits on it.
	if err := scanner.Err(); err != nil {
		c.setErr(fmt.Errorf("client: reading the server: %w", err))
	}
	c.mu.Lock()
	for _, call := range c.pending {
		close(call.ch)
	}
	c.pending = map[int]*pendingCall{}
	c.mu.Unlock()
	// The ends close with the server that held them: the run waiting
	// on events, the ask the client was about to answer, and the pull
	// waiting on a wake read a closed channel instead of waiting for
	// what will never come. Nothing writes them from here on — the
	// demux above is their only writer, and it has returned.
	close(c.events)
	close(c.asks)
	if c.live != nil {
		c.live.close()
	}
	if c.view != nil {
		c.view.close()
	}
	close(c.models)
	close(c.done)
}

// line demuxes one line from the server.
func (c *Conn) line(line []byte) bool {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *protocol.Error `json:"error"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		return true
	}
	// An id the server sent is present when it is neither absent nor
	// null: JSON-RPC's notification shape.
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method == protocol.MethodEvent && !hasID:
		var evt protocol.Event
		if err := json.Unmarshal(msg.Params, &evt); err != nil {
			return true
		}
		select {
		case c.events <- evt:
		default:
			return false
		}
	case msg.Method == protocol.MethodModelsChanged && !hasID:
		// The notification carries no catalog, and no params at all is the
		// same message: the client rereads its own listing.
		c.changedModels()
	case msg.Method == protocol.MethodSessionLiveStateChanged && !hasID:
		var hint protocol.LiveStateChangedParams
		if err := json.Unmarshal(msg.Params, &hint); err != nil {
			return true
		}
		// A hint is an invalidation, never a failure: one for a session
		// or an opening this connection does not hold says nothing.
		if c.live != nil {
			c.live.hint(hint.SessionID, hint.Opening)
		}
	case msg.Method == protocol.MethodViewUpdate && !hasID:
		// An update the connection cannot read is one it never asked for,
		// or one a later server shaped differently: either way it says
		// nothing this client renders.
		var update protocol.ViewUpdate
		if c.view == nil || json.Unmarshal(msg.Params, &update) != nil {
			return true
		}
		c.view.add(update)
	case msg.Method == protocol.MethodPermissionAsk && hasID:
		var ask protocol.AskParams
		if err := json.Unmarshal(msg.Params, &ask); err != nil {
			return true
		}
		select {
		case c.asks <- Ask{ID: msg.ID, Params: ask}:
		default:
			// The client is not taking asks, and the server blocks on
			// the answer: a dropped ask is a session that hangs. The
			// refusal frees it — the call the ask was about runs
			// denied, and the tool result says so.
			c.answer(msg.ID, protocol.AskResult{
				Decision: protocol.DecisionDeny,
			})
		}
	case hasID:
		var id int
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			return true
		}
		c.mu.Lock()
		call := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if call != nil {
			// The opening is learned here, in the reader's own order,
			// rather than by the goroutine the answer wakes: the
			// server queues the first hint right behind this answer,
			// and a hint judged against an opening nobody recorded yet
			// would be dropped.
			if msg.Error == nil {
				c.opened(call.method, msg.Result)
			}
			call.ch <- rpcResult{raw: msg.Result, err: msg.Error}
		}
	}
	return true
}

// Call sends a request and waits up to CallTimeout for its answer.
//
// The result, when the caller gave one, is decoded from the answer.
func (c *Conn) Call(method string, params, result any) error {
	return c.call(context.Background(), method, params, result)
}

// call sends a request and waits for its answer, or for ctx to end.
func (c *Conn) call(ctx context.Context, method string, params, result any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("client: encoding %s: %w", method, err)
	}
	if c.live != nil && method == protocol.MethodInitialize {
		rawParams, err = c.declare(rawParams)
		if err != nil {
			return fmt.Errorf("client: encoding %s: %w", method, err)
		}
	}
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan rpcResult, 1)
	c.pending[id] = &pendingCall{method: method, ch: ch}
	rawID, _ := json.Marshal(id)
	payload, err := json.Marshal(protocol.Request{
		JSONRPC: "2.0",
		ID:      rawID,
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("client: encoding %s: %w", method, err)
	}
	if _, err := c.w.Write(append(payload, '\n')); err != nil {
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("client: writing %s: %w", method, err)
	}
	c.mu.Unlock()

	// The timer is stopped on every path: a live-state client pulls once per
	// wake, so an unstopped two-minute timer would pile up over a busy run.
	timer := time.NewTimer(CallTimeout)
	defer timer.Stop()

	select {
	case r, ok := <-ch:
		return c.callResult(method, r, ok, result)
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("client: %s: %w", method, ctx.Err())
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("client: %s: timed out", method)
	case <-c.done:
		// The reader may deliver the answer and close Done before this
		// select wakes, leaving both ends ready. A reply that already
		// landed is the call's answer; only a call still waiting fails
		// with the closed connection.
		select {
		case r, ok := <-ch:
			return c.callResult(method, r, ok, result)
		default:
			return c.closedFailure(method)
		}
	}
}

// callResult turns a delivered answer into the call's result.
func (c *Conn) callResult(method string, r rpcResult, ok bool, result any) error {
	if !ok {
		return c.closedFailure(method)
	}
	if r.err != nil {
		// The refusal keeps its structured self: a caller that needs
		// the machine-readable code finds it with errors.As, instead
		// of matching the prose.
		return fmt.Errorf("client: %s: %w", method, r.err)
	}
	if result != nil && len(r.raw) > 0 {
		if err := json.Unmarshal(r.raw, result); err != nil {
			return fmt.Errorf("client: %s: %w", method, err)
		}
	}
	return nil
}

// closedFailure names what ended the connection, for a call that was still
// waiting when it went.
//
// The reader set its failure before it closed Done. An overflow is the client's
// own, and the call names it; every other end is the server's.
func (c *Conn) closedFailure(method string) error {
	if err := c.Err(); errors.Is(err, ErrEventBacklog) {
		return fmt.Errorf("client: %s: %w", method, err)
	}
	return fmt.Errorf("client: %s: %w", method, ErrServerClosed)
}

// Answer sends the decision for one ask, echoing Ask.ID.
func (c *Conn) Answer(id json.RawMessage, decision protocol.AskResult) error {
	return c.answer(id, decision)
}

// answer writes the decision with the request's transport ID.
func (c *Conn) answer(id json.RawMessage, decision protocol.AskResult) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  decision,
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.w.Write(append(payload, '\n'))
	return err
}

// declare adds the connection's capabilities to a handshake's params.
//
// The capabilities are the connection's, not its caller's: the hints, opening
// numbers, ask ids and view updates a client reads arrive only for a client
// that declared them, so the options that turn the contracts on declare them
// here rather than trusting every caller's handshake to say so.
func (c *Conn) declare(raw json.RawMessage) (json.RawMessage, error) {
	var params protocol.InitializeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	params.Client.Capabilities.LiveState = true
	if c.view != nil {
		capability := c.view.capability
		params.Client.Capabilities.View = &capability
	}
	return json.Marshal(params)
}

// opened learns the opening a create, a load or a fork registered.
//
// The hint and the snapshot both name the opening, and the connection holds one
// of them per session: only the current opening's revisions are comparable with
// the one last applied, so a reload starts the count over. The reader calls
// this in its own order, before it hands the answer on: the server queues the
// opening's first hint right behind the answer, and a hint judged against an
// opening nobody had recorded yet would be dropped.
func (c *Conn) opened(method string, raw json.RawMessage) {
	if c.live == nil || !opensSession(method) {
		return
	}
	var info protocol.SessionInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.SessionID == "" || info.Opening <= 0 {
		return
	}
	c.live.opened(info.SessionID, info.Opening)
}

// opensSession reports that the method's answer opens a session on the wire,
// so the connection records the opening it carries.
func opensSession(method string) bool {
	switch method {
	case protocol.MethodSessionCreate, protocol.MethodSessionLoad, protocol.MethodSessionFork:
		return true
	}
	return false
}

// LiveState pulls a session's live state.
//
// The snapshot comes back only when its revision is newer than the one the
// connection last applied, so a caller can pull on every wake and render only
// what changed. ErrNoNewState is the answer when there is nothing newer: the
// wake covered a revision the caller already had.
//
// A failed pull leaves the applied revision alone, so the retry after the next
// wake still sees what the failure hid.
func (c *Conn) LiveState(ctx context.Context, session string) (protocol.LiveState, error) {
	if c.live == nil {
		return protocol.LiveState{}, fmt.Errorf("client: %s: %w", session, errLiveStateOff)
	}
	// The wake the caller pulls on is spent whether or not the pull
	// succeeds: a pending session left behind would wake for a revision
	// this pull already asked for.
	if !c.live.consumed(session) {
		return protocol.LiveState{}, fmt.Errorf("client: %s: %w", session, errNoOpening)
	}
	var result protocol.LiveStateResult
	if err := c.call(ctx, protocol.MethodSessionLiveState, protocol.LiveStateParams{SessionID: session}, &result); err != nil {
		return protocol.LiveState{}, err
	}
	if !c.live.pulled(session, result.Opening, result.State.Rev) {
		return protocol.LiveState{}, fmt.Errorf("client: %s: %w", session, ErrNoNewState)
	}
	return result.State, nil
}

// LiveReady returns the channel that wakes a puller, carrying the id of the
// session whose live state changed.
//
// A connection started without WithLiveState has no wake to offer: the channel
// is nil, so a select on it never fires. The channel closes when the connection
// does.
func (c *Conn) LiveReady() <-chan string {
	if c.live == nil {
		return nil
	}
	return c.live.wake.ready
}

var errNoOpening = ErrNoOpening

// live is the connection's live-state bookkeeping.
//
// The reader records what a hint names and a pull records what it applied, and
// both hold the lock, so a hint a pull has already answered waits for nothing.
type live struct {
	mu sync.Mutex
	// sessions holds the opening the connection last registered for each
	// session, and the revision it last applied.
	sessions map[string]*liveSession
	// wake offers the sessions a hint has marked since the last pull.
	wake wake
}

// liveSession is what the connection holds for one session.
type liveSession struct {
	// opening identifies the registration of the session the connection is
	// reading.
	opening int64
	// applied is the revision whose state the puller has.
	applied int64
}

// newLive gives a connection the live-state bookkeeping it declares.
func newLive() *live {
	return &live{
		sessions: map[string]*liveSession{},
		wake:     newWake(),
	}
}

// opened records the opening a create or a load registered, and drops what the
// retired opening left behind.
func (l *live) opened(session string, opening int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.wake.closed {
		return
	}
	l.sessions[session] = &liveSession{opening: opening}
	l.wake.drop(session)
}

// hint marks a session for a pull when the hint names the opening the
// connection holds.
//
// A hint from an opening the connection has left behind names a state that is
// not the session's any more: a reload counts its revisions again from the
// start, so waking for the retired one would pull what the client already
// discarded.
func (l *live) hint(session string, opening int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.sessions[session]
	if s == nil || s.opening != opening {
		return
	}
	l.wake.mark(session)
}

// consumed clears the session's pending wake and reports whether the
// connection opened the session at all.
func (l *live) consumed(session string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions[session] == nil {
		l.wake.drop(session)
		return false
	}
	// Whatever the pull finds, the other sessions a hint marked are still
	// waiting for a wake, and this is the moment to offer the next one.
	l.wake.take(session)
	return true
}

// pulled records the revision a pull returned and reports whether it is newer
// than the one already applied.
//
// A snapshot from another opening is never newer: the opening it names is not
// the session's any more, and the connection judges revisions only within the
// registration it holds.
func (l *live) pulled(session string, opening, rev int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.sessions[session]
	if s == nil || s.opening != opening || rev <= s.applied {
		return false
	}
	s.applied = rev
	return true
}

// close ends the wake, after the reader that owns it has returned.
func (l *live) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wake.close()
}
