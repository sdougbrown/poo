// Package client holds the client's end of poo's wire.
//
// A connection is a JSON-RPC 2.0 peer over the server's pipes: it writes
// requests, demuxes the server's answers, events and permission asks, and
// reports what the reader saw. Every Go client of a poo server talks through
// this package, so a client speaks one connection implementation rather than
// one of its own.
//
// The package imports the standard library and the wire contract, and nothing
// else, so a client can depend on it without pulling the serving side of poo
// in.
package client

import (
	"bufio"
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
)

// Conn is the client's end of the wire: a JSON-RPC 2.0 peer over the
// server's pipes.
//
// The reader goroutine reads one object per line and demuxes it: an
// answer goes to the call that waits for it, an event notification to
// the event channel, and a permission ask to the ask channel.
type Conn struct {
	// mu guards the writer, the pending map and the reader's failure.
	mu sync.Mutex
	// w writes to the server's input.
	w io.Writer
	// next is the id of the client's next request.
	next int
	// pending holds the channel each in-flight request waits on, by
	// its id.
	pending map[int]chan rpcResult
	// err is the reader's failure, nil while the connection is whole.
	err error

	// events carries the session's events, in arrival order.
	events chan protocol.Event
	// asks carries the server's permission asks, with the raw request
	// id the answer echoes.
	asks chan Ask
	// done is closed when the reader returns.
	done chan struct{}
}

// Ask is one permission ask from the server.
type Ask struct {
	// ID is the raw request id the server sent. The answer echoes it, and
	// the client keeps no mapping of its own.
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

// Start runs the reader over the server's output and returns the connection
// the caller writes requests through.
func Start(stdout io.Reader, stdin io.Writer) *Conn {
	c := &Conn{
		w:       stdin,
		pending: map[int]chan rpcResult{},
		events:  make(chan protocol.Event, EventBacklog),
		asks:    make(chan Ask, 8),
		done:    make(chan struct{}),
	}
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

// Asks returns the server's permission asks, with the id each answer echoes.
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
	for _, ch := range c.pending {
		close(ch)
	}
	c.pending = map[int]chan rpcResult{}
	c.mu.Unlock()
	// The ends close with the server that held them: the run waiting
	// on events, and the ask the client was about to answer, read a
	// closed channel instead of waiting for what will never come.
	// Nothing writes them from here on — the demux above is their only
	// writer, and it has returned.
	close(c.events)
	close(c.asks)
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
			c.Answer(msg.ID, protocol.AskResult{
				Decision: protocol.DecisionDeny,
			})
		}
	case hasID:
		var id int
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			return true
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- rpcResult{raw: msg.Result, err: msg.Error}
		}
	}
	return true
}

// Call sends a request and waits up to CallTimeout for its answer.
//
// The result, when the caller gave one, is decoded from the answer.
func (c *Conn) Call(method string, params, result any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("client: encoding %s: %w", method, err)
	}
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan rpcResult, 1)
	c.pending[id] = ch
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

	select {
	case r, ok := <-ch:
		if !ok {
			return c.closedFailure(method)
		}
		if r.err != nil {
			return fmt.Errorf("client: %s: %s", method, r.err.Message)
		}
		if result != nil && len(r.raw) > 0 {
			if err := json.Unmarshal(r.raw, result); err != nil {
				return fmt.Errorf("client: %s: %w", method, err)
			}
		}
		return nil
	case <-time.After(CallTimeout):
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("client: %s: timed out", method)
	case <-c.done:
		return c.closedFailure(method)
	}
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

// Answer sends the decision for one ask.
func (c *Conn) Answer(id json.RawMessage, decision protocol.AskResult) error {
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
