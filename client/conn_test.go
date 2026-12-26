package client

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// wireHarness is a conn wired to pipes a test drives: feed writes the
// server's lines, taken reads the client's.
type wireHarness struct {
	// stdout is the reader the conn reads.
	stdout *io.PipeReader
	// stdin is the writer the conn writes.
	stdin io.Writer

	feed  func(line string)
	taken func() string
	// drain unblocks the conn's writes when no test reads them: a
	// dead server's pipe errors instead of blocking.
	drain func()
}

// newWireHarness wires the pipes and returns the ends the test holds.
func newWireHarness(t *testing.T) *wireHarness {
	t.Helper()
	// The server's output: the test feeds lines in, the conn reads.
	stdoutRead, stdoutWrite := io.Pipe()
	// The server's input: the conn writes, the test takes lines out.
	stdinRead, stdinWrite := io.Pipe()
	t.Cleanup(func() {
		stdoutWrite.Close()
		stdinRead.Close()
	})
	reader := bufio.NewReader(stdinRead)
	return &wireHarness{
		stdout: stdoutRead,
		stdin:  stdinWrite,
		feed: func(line string) {
			stdoutWrite.Write([]byte(line + "\n"))
		},
		drain: func() {
			_, _ = io.Copy(io.Discard, stdinRead)
		},
		taken: func() string {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("reading the conn's request: %v", err)
			}
			return line
		},
	}
}

// TestTheDemuxSendsEachKindWhereItBelongs covers the reader: an
// answer reaches the call, an event reaches the event channel, and a
// permission ask reaches the ask channel with the id it came with.
func TestTheDemuxSendsEachKindWhereItBelongs(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	go func() {
		// The feed waits for the request to be on the wire first: a
		// response that outruns the call has no channel to land in.
		h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
		h.feed(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s1","seq":1,"type":"tool.call","tool":"bash"}}`)
		h.feed(`{"jsonrpc":"2.0","id":"srv-1","method":"permission/ask","params":{"session_id":"s1","ask_id":"a1","tool":"bash"}}`)
	}()

	if err := conn.Call("session/create", map[string]any{}, nil); err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	evt := <-conn.Events()
	if evt.Type != "tool.call" || evt.Payload["tool"] != "bash" {
		t.Errorf("the event read back as %+v", evt)
	}
	ask := <-conn.Asks()
	if ask.Params.Tool != "bash" || ask.Params.AskID != "a1" || string(ask.ID) != `"srv-1"` {
		t.Errorf("the ask read back as %+v", ask)
	}
}

// TestABurstOfEventsOutlastsAStalledLoop covers a fast stream while
// the main loop stops draining for a moment. The deltas wait for the
// loop, and the session goes on.
func TestABurstOfEventsOutlastsAStalledLoop(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	const burst = 1000
	for i := 1; i <= burst; i++ {
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s1","seq":%d,"type":"message.delta"}}`, i))
	}
	select {
	case <-conn.Done():
		t.Fatalf("the connection ended under a burst: %v", conn.Err())
	default:
	}
	for i := 1; i <= burst; i++ {
		evt := <-conn.Events()
		if evt.Seq != int64(i) {
			t.Fatalf("event %d read back as seq %d", i, evt.Seq)
		}
	}
}

func TestAnEventOverflowEndsTheConnection(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	go func() {
		for i := 0; i <= cap(conn.Events()); i++ {
			h.feed(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s1","type":"message.delta"}}`)
		}
	}()
	select {
	case <-conn.Done():
		// The client is the side that gave up, and the failure says
		// so: the server closed nothing.
		if !errors.Is(conn.Err(), ErrEventBacklog) {
			t.Fatalf("the connection did not report the overflow: %v", conn.Err())
		}
		if errors.Is(conn.Err(), ErrServerClosed) {
			t.Fatalf("the overflow blamed the server: %v", conn.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the connection kept running after losing an event")
	}
}

// TestACallCaughtByAnOverflowReportsIt covers a call in flight when the
// backlog fills: the call fails with the overflow, which ends the
// session, and does not blame the server.
func TestACallCaughtByAnOverflowReportsIt(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	go func() {
		h.taken()
		for i := 0; i <= cap(conn.Events()); i++ {
			h.feed(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s1","type":"message.delta"}}`)
		}
	}()
	err := conn.Call("run/message", map[string]any{}, nil)
	if !errors.Is(err, ErrEventBacklog) {
		t.Fatalf("the call failed with %v, want the overflow", err)
	}
	if errors.Is(err, ErrServerClosed) {
		t.Fatalf("the call blamed the server: %v", err)
	}
}

// TestARequestHoldsTheMethodAndTheParams covers what the client puts
// on the wire: a request with an id, the method and the params.
func TestARequestHoldsTheMethodAndTheParams(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	// The pipe is synchronous: the request is read as it is written,
	// and the answer goes back while the call waits.
	linec := make(chan string, 1)
	go func() {
		linec <- h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"result":{}}`)
	}()
	if err := conn.Call("run/prompt", protocol.PromptParams{SessionID: "s1"}, nil); err != nil {
		t.Fatalf("the call failed: %v", err)
	}

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  struct {
			SessionID string `json:"session_id"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(<-linec)), &req); err != nil {
		t.Fatalf("the request did not decode: %v", err)
	}
	if req.JSONRPC != "2.0" || req.Method != "run/prompt" || req.Params.SessionID != "s1" {
		t.Errorf("the request read back as %+v", req)
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		t.Errorf("the request carries no id: %s", req.ID)
	}
}

// TestACallCarriesTheRefusalItGot covers a call the server refused:
// the failure names the method and the server's message.
func TestACallCarriesTheRefusalItGot(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	go func() {
		h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"the session is busy"}}`)
	}() // The pipe is synchronous, so the taken read unblocks the write.

	err := conn.Call("run/prompt", map[string]any{}, nil)
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Errorf("the refusal read back as %v", err)
	}
}

// gatedReader holds its data until released, then delivers the data and
// an immediate end of input without blocking between them.
type gatedReader struct {
	release chan struct{}
	data    []byte
	off     int
}

func (r *gatedReader) Read(p []byte) (int, error) {
	if r.off == 0 {
		<-r.release
	}
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

// TestAReplyThatLandedBeforeTheServerLeftStillAnswers covers a reply
// and a hang-up arriving together: the reader delivers the answer and
// then sees the end of input before the call wakes. A call whose answer
// already landed returns it instead of ErrServerClosed.
func TestAReplyThatLandedBeforeTheServerLeftStillAnswers(t *testing.T) {
	for i := 0; i < 100; i++ {
		h := newWireHarness(t)
		stdout := &gatedReader{
			release: make(chan struct{}),
			data:    []byte(`{"jsonrpc":"2.0","id":1,"result":{"run_id":"r1"}}` + "\n"),
		}
		conn := Start(stdout, h.stdin)
		go func() {
			h.taken()
			close(stdout.release)
		}()
		var res struct {
			RunID string `json:"run_id"`
		}
		if err := conn.Call("run/prompt", map[string]any{}, &res); err != nil {
			t.Fatalf("iteration %d: the call failed with %v, want the reply that landed first", i, err)
		}
		if res.RunID != "r1" {
			t.Fatalf("iteration %d: result read back as %+v", i, res)
		}
	}
}

// TestAConnFailsWhenTheServerLeaves covers the reader's end: a server
// that closed its output fails every call that is still waiting with the
// connection's own sentinel — repl classifies the failure with
// errors.Is(err, ErrServerClosed), so the identity is the contract.
func TestAConnFailsWhenTheServerLeaves(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	h.stdout.Close()
	go h.drain()

	err := conn.Call("run/prompt", map[string]any{}, nil)
	if !errors.Is(err, ErrServerClosed) {
		t.Errorf("the call failed with %v, want ErrServerClosed", err)
	}
	if errors.Is(err, ErrEventBacklog) {
		t.Error("the server-leaves failure read back as an overflow")
	}
}

// TestAnAskTheClientCannotTakeIsDenied covers the ask's failure mode: a
// client that is not taking asks answers the server with a denial,
// because the server blocks on the answer and a dropped ask would hang
// the session.
func TestAnAskTheClientCannotTakeIsDenied(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	// The harness takes lines the conn writes; the ask feed fills the
	// channel past its buffer, and the overflow is answered denied.
	go func() {
		for i := 0; i < 9; i++ {
			h.feed(`{"jsonrpc":"2.0","id":"srv-` + string(rune('1'+i)) + `","method":"permission/ask","params":{"session_id":"s1","tool":"bash"}}`)
		}
	}()

	// The channel holds eight; the ninth overflows and is denied.
	line := strings.TrimSpace(h.taken())
	if !strings.Contains(line, "deny") || !strings.Contains(line, `"id":"srv-9"`) {
		t.Errorf("the overflowed ask was not denied: %s", line)
	}
	// The first eight are still waiting to be read.
	ask := <-conn.Asks()
	if ask.Params.Tool != "bash" || string(ask.ID) != `"srv-1"` {
		t.Errorf("the first ask read back as %+v", ask)
	}
}

func TestPermissionResolutionDoesNotDisconnectABackedUpAskReader(t *testing.T) {
	var stream strings.Builder
	// Nine asks: the eight-slot channel fills and the ninth overflows, so
	// the notice arrives while the ask reader is genuinely backed up.
	for i := 1; i <= 9; i++ {
		fmt.Fprintf(&stream, `{"jsonrpc":"2.0","id":"srv-%d","method":"permission/ask","params":{"session_id":"s1","ask_id":"a%d","tool":"bash"}}`+"\n", i, i)
	}
	stream.WriteString(`{"jsonrpc":"2.0","method":"permission/resolved","params":{"session_id":"s1","ask_id":"a1","decision":"allow"}}` + "\n")
	stream.WriteString(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s1","seq":1,"type":"tool.call","tool":"bash"}}` + "\n")
	conn := Start(strings.NewReader(stream.String()), io.Discard)

	select {
	case evt, ok := <-conn.Events():
		if !ok || evt.Type != "tool.call" {
			t.Fatalf("reader did not deliver the event after the notice: %+v (connection error: %v)", evt, conn.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the resolution notice stalled the reader")
	}
}

// TestTheReaderClosesTheEndsOfTheWire covers a server that goes away
// while a run is streaming: the event and ask channels close, so the run
// waiting on them returns instead of waiting for what will never come.
func TestTheReaderClosesTheEndsOfTheWire(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)
	h.stdout.Close()
	go h.drain()

	select {
	case _, ok := <-conn.Events():
		if ok {
			t.Error("the event channel carried an event after the server left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the event channel stayed open after the server left")
	}
	select {
	case _, ok := <-conn.Asks():
		if ok {
			t.Error("the ask channel carried a request after the server left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ask channel stayed open after the server left")
	}
}
