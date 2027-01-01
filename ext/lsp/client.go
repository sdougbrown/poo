// Package lsp runs the language servers a manifest declares and answers
// the workspace questions codegraph asks: where a symbol is declared,
// referenced, and called.
//
// A client speaks JSON-RPC 2.0 over stdio, the transport every LSP
// server ships. The protocol is hand-rolled on the standard library —
// the same way the core keeps its stdlib-only rule — and launches the
// way MCP launches a server: a plain process with the scrubbed host
// environment, never poo's own.
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	osexec "os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/ext/lsp/wire"

	"github.com/sdougbrown/poo/ext/lsp/manifest"
	"github.com/sdougbrown/poo/safety/exec"
)

// closeGrace bounds the shutdown handshake and, within it, the
// shutdown request.
const closeGrace = 3 * time.Second

// idleStop is how long a client sits with no call before it stops its
// server. poo has no session-end hook a tool can read, so the client
// retires itself instead of leaving a resident server behind a dead
// session; the next call after an idle stop starts a fresh one.
const idleStop = 5 * time.Minute

// Client is one running language server.
//
// The client is safe for concurrent use: calls multiplex over one
// stdin pipe, and a reader goroutine fans the responses out by id.
type Client struct {
	name  string
	dir   string
	cmd   *osexec.Cmd
	stdin io.WriteCloser
	out   *reader

	mu        sync.Mutex
	nextID    int
	pending   map[int]chan rpcResponse
	writeMu   sync.Mutex // serializes stdin frames: call, Close, and the read loop's replies all write
	closeOnce sync.Once
	errOnce   sync.Once
	err       error
	closed    bool
	lastUse   time.Time // the last call or start, for the idle stop
}

// LaunchOptions are the words a launch resolves: the session's own
// id, for a template's ${session:id}, and the host environment a
// ${NAME} reads. A nil HostEnv resolves no reference, so a manifest
// that names one fails the launch. A denied name of the scrub rule never
// resolves through HostEnv.
type LaunchOptions struct {
	// SessionID is the session the server runs for.
	SessionID string
	// HostEnv looks a variable up in the host environment. It is the
	// same lookup the MCP servers' templates read.
	HostEnv func(string) (string, bool)
}

// New starts the named server the manifest declares, in dir, with the
// scrubbed host environment. The manifest's templates resolve here,
// at launch, against the options' session and host; a denied name of the
// scrub rule never resolves.
func New(ctx context.Context, server manifest.Server, dir string, scrub exec.Scrub, launch LaunchOptions) (*Client, error) {
	hostEnv := scrub.FilterLookup(launch.HostEnv)
	command, err := server.Command.Resolve(hostEnv, launch.SessionID)
	if err != nil {
		return nil, fmt.Errorf("lsp %s: %w", server.Name, err)
	}
	args := make([]string, 0, len(server.Args))
	for _, arg := range server.Args {
		resolved, err := arg.Resolve(hostEnv, launch.SessionID)
		if err != nil {
			return nil, fmt.Errorf("lsp %s: %w", server.Name, err)
		}
		args = append(args, resolved)
	}
	cmd := osexec.Command(command, args...)
	cmd.Dir = dir
	cmd.Env = exec.ScrubEnv(nil, scrub)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lsp %s: %w", server.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("lsp %s: %w", server.Name, err)
	}
	// The server's stderr is its log, not the protocol: park it on the
	// session's own so a broken server is diagnosable without
	// polluting the tool result.
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return nil, fmt.Errorf("lsp %s: %w", server.Name, err)
	}
	c := &Client{
		name:    server.Name,
		dir:     dir,
		cmd:     cmd,
		stdin:   stdin,
		out:     newReader(bufio.NewReader(stdout), stdin, nil),
		nextID:  1,
		pending: map[int]chan rpcResponse{},
	}
	c.out.wmu = &c.writeMu
	c.lastUse = time.Now()
	go c.readLoop()
	go c.idleWatch()
	// LSP's handshake: initialize first, then the initialized
	// notification. No request goes out before it.
	root := dir
	if root == "" {
		root = "."
	}
	if err := c.call(ctx, "initialize", map[string]any{
		"processId":    os.Getpid(),
		"rootUri":      pathToURI(root),
		"capabilities": map[string]any{},
	}, nil); err != nil {
		c.Close()
		return nil, fmt.Errorf("lsp %s: initialize: %w", server.Name, err)
	}
	c.notify("initialized", map[string]any{})
	return c, nil
}

// Name is the server's manifest name.
func (c *Client) Name() string { return c.name }

// idleWatch stops the server after idleStop with no call. The check
// runs twice the idle interval, so an idle server waits at most one
// interval too long and a busy one is never read as idle.
func (c *Client) idleWatch() {
	ticker := time.NewTicker(idleStop / 2)
	defer ticker.Stop()
	for range ticker.C {
		c.mu.Lock()
		closed := c.closed
		idle := time.Since(c.lastUse) > idleStop
		c.mu.Unlock()
		if closed {
			return
		}
		if idle {
			c.fail(fmt.Errorf("lsp %s: idle for %s; the server stopped", c.name, idleStop))
			c.Close()
			return
		}
	}
}

// Dir is the directory the server was launched in: the workspace root
// its answers resolve against.
func (c *Client) Dir() string { return c.dir }

// Close shuts the server down: the shutdown request, the exit
// notification, then a bounded wait. A server that ignores both is
// killed when the wait runs out.
//
// The reap runs even when the shutdown request cannot go out — a
// client that is already closed, a stream that already ended — so the
// process never outlives the client because the handshake failed. The
// errOnce guards the teardown's once-ness; the failure record rides a
// separate path.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), closeGrace)
		defer cancel()
		// The shutdown request is written directly: a client that is
		// closed or failed must still reach the server with it, and
		// call() refuses both. The response is never read here — the
		// readLoop owns the stream, and the server's reply-then-exit
		// ends it — so nothing races the reader for its bytes. The id
		// is outside the call sequence on purpose: a reply to an id
		// that cannot name a pending call can never answer one.
		_ = c.write("shutdown", math.MaxInt, nil)
		c.notify("exit", nil)
		done := make(chan struct{})
		go func() { _ = c.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			_ = c.cmd.Process.Kill()
		}
	})
}

// DefinitionsDetailed returns the locations the server resolves the
// symbol to, with each row's protocol symbol kind and name.
func (c *Client) DefinitionsDetailed(ctx context.Context, symbol string) ([]Answer, error) {
	params := map[string]any{"query": symbol}
	var raw []symbolInformation
	if err := c.call(ctx, "workspace/symbol", params, &raw); err != nil {
		return nil, err
	}
	answers := make([]Answer, 0, len(raw))
	for _, s := range raw {
		answers = append(answers, Answer{Loc: s.Location, Kind: s.Kind, Name: s.Name, Server: c.name})
	}
	return answers, nil
}

// Definitions returns the locations the server resolves the symbol to,
// by workspace/symbol. An empty result means the server knows no such
// symbol.
func (c *Client) Definitions(ctx context.Context, symbol string) ([]Location, error) {
	params := map[string]any{"query": symbol}
	var raw []symbolInformation
	if err := c.call(ctx, "workspace/symbol", params, &raw); err != nil {
		return nil, err
	}
	locs := make([]Location, 0, len(raw))
	for _, s := range raw {
		locs = append(locs, s.Location)
	}
	return locs, nil
}

// References returns the references to the location, with the
// declaration included when includeDecl says so.
func (c *Client) References(ctx context.Context, loc Location, includeDecl bool) ([]Location, error) {
	params := map[string]any{
		"context":      map[string]any{"includeDeclaration": includeDecl},
		"textDocument": map[string]any{"uri": loc.URI},
		"position":     loc.Range.Start,
	}
	var locs []Location
	if err := c.call(ctx, "textDocument/references", params, &locs); err != nil {
		return nil, err
	}
	return locs, nil
}

// DocumentSymbols returns the declarations the server resolves in one
// document: the outline's rows, each with the protocol's symbol kind
// and the symbol's own name.
func (c *Client) DocumentSymbols(ctx context.Context, path string) ([]Answer, error) {
	params := map[string]any{"textDocument": map[string]any{"uri": pathToURI(path)}}
	// The result is a union the spec permits either shape of: the flat
	// SymbolInformation row, or the hierarchical DocumentSymbol whose
	// children nest inside its range. The decode reads the raw rows and
	// flattens both, because a decode bound to one shape silently
	// empties the other — and the servers the manifests name return
	// the hierarchical one.
	var raw []json.RawMessage
	if err := c.call(ctx, "textDocument/documentSymbol", params, &raw); err != nil {
		return nil, err
	}
	uri := pathToURI(path)
	answers := make([]Answer, 0, len(raw))
	if err := c.appendSymbols(raw, uri, &answers); err != nil {
		return nil, err
	}
	return answers, nil
}

// appendSymbols flattens one documentSymbol union into the answers: a
// row carrying a location is a SymbolInformation; one carrying a range
// is a hierarchical DocumentSymbol whose children nest inside it, each
// answered in the file the request named.
func (c *Client) appendSymbols(raw []json.RawMessage, uri string, into *[]Answer) error {
	for _, r := range raw {
		var si symbolInformation
		if err := json.Unmarshal(r, &si); err != nil {
			return err
		}
		if si.Location.URI != "" {
			*into = append(*into, Answer{Loc: si.Location, Kind: si.Kind, Name: si.Name, Server: c.name})
			continue
		}
		var ds documentSymbol
		if err := json.Unmarshal(r, &ds); err != nil {
			return err
		}
		*into = append(*into, Answer{Loc: wire.Location{URI: uri, Range: ds.Range}, Kind: ds.Kind, Name: ds.Name, Server: c.name})
		if err := c.appendSymbols(ds.Children, uri, into); err != nil {
			return err
		}
	}
	return nil
}

// IncomingCalls returns the call sites that reach the location, as the
// call hierarchy answers them: each row is the caller's location with
// the caller's name.
func (c *Client) IncomingCalls(ctx context.Context, loc Location) ([]CallSite, error) {
	params := map[string]any{
		"textDocument": map[string]any{"uri": loc.URI},
		"position":     loc.Range.Start,
	}
	var items []callHierarchyItem
	if err := c.call(ctx, "textDocument/prepareCallHierarchy", params, &items); err != nil {
		return nil, err
	}
	var sites []CallSite
	for _, item := range items {
		callParams := map[string]any{"item": item}
		var calls []incomingCall
		if err := c.call(ctx, "callHierarchy/incomingCalls", callParams, &calls); err != nil {
			return nil, err
		}
		for _, call := range calls {
			sites = append(sites, CallSite{Loc: call.From.LocationOf(), Name: call.From.Name, Kind: call.From.Kind})
		}
	}
	return sites, nil
}

// CallSite is one incoming-call row: the caller's location and name.
type CallSite struct {
	Loc  Location
	Name string
	Kind int
}

// call sends one request and waits for its response.
func (c *Client) call(ctx context.Context, method string, params, result any) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return fmt.Errorf("lsp %s: the client is closed", c.name)
	}
	id := c.nextID
	c.nextID++
	c.lastUse = time.Now()
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.write(method, id, params); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			if c.Err() != nil {
				return c.Err()
			}
			return fmt.Errorf("lsp %s: the server's stream ended", c.name)
		}
		if resp.err != nil {
			return resp.err
		}
		if result != nil && len(resp.result) > 0 {
			return json.Unmarshal(resp.result, result)
		}
		return nil
	}
}

// notify sends one notification; nothing comes back.
func (c *Client) notify(method string, params any) {
	_ = c.write(method, 0, params)
}

// write frames one message: the Content-Length header, then the body.
func (c *Client) write(method string, id int, params any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	body := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		body["params"] = params
	}
	if id > 0 {
		body["id"] = id
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(data), data)
	_, err = io.WriteString(c.stdin, msg)
	return err
}

// readLoop fans responses out to their callers until the stream ends.
func (c *Client) readLoop() {
	for {
		resp, ok := c.out.next()
		if !ok {
			break
		}
		c.mu.Lock()
		ch, had := c.pending[resp.id]
		if had {
			delete(c.pending, resp.id)
		}
		c.mu.Unlock()
		if had {
			ch <- resp
			close(ch)
		}
	}
	c.fail(fmt.Errorf("lsp %s: the server's stream ended", c.name))
	c.mu.Lock()
	for _, ch := range c.pending {
		close(ch)
	}
	c.pending = map[int]chan rpcResponse{}
	c.mu.Unlock()
}

// fail records the first error the client hits, so a call after the
// stream's death names the death rather than a confusing EOF. The
// write holds the same lock Err reads under: a watch goroutine and a
// reader share this path, and the pair has to be seen in order.
func (c *Client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.errOnce.Do(func() { c.err = err })
}

// Err reports the first error the client recorded, if any.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// rpcResponse is one decoded response frame.
type rpcResponse struct {
	id     int
	result json.RawMessage
	err    error
}

// rpcError is the protocol's own error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("rpc %d: %s", e.Code, e.Message)
}

// reader decodes one framed message at a time. w is the server's
// stdin, for the error replies a server request earns; wmu serializes
// those replies against the client's own writes.
type reader struct {
	r   *bufio.Reader
	w   io.Writer
	wmu *sync.Mutex
}

func newReader(r *bufio.Reader, w io.Writer, wmu *sync.Mutex) *reader {
	return &reader{r: r, w: w, wmu: wmu}
}

// next returns the next response frame, and whether one arrived. A
// notification the server pushes — progress, diagnostics, log — is
// dropped, and a request the server makes is answered with an empty
// result so a chatty server does not stall the pipe.
func (r *reader) next() (rpcResponse, bool) {
	for {
		length, ok := r.headers()
		if !ok {
			return rpcResponse{}, false
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(r.r, body); err != nil {
			return rpcResponse{}, false
		}
		var frame struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if err := json.Unmarshal(body, &frame); err != nil {
			continue
		}
		if frame.ID == nil {
			continue
		}
		if frame.Method != "" {
			// A request the server makes — window/workDoneProgress/create
			// and its kin — is not a response, whatever id it carries.
			// Answer with the protocol's method-not-found so the server
			// is not left waiting, and keep reading: the id would
			// otherwise collide with a pending call's own.
			r.reply(frame.ID, map[string]any{
				"code": -32601, "message": "method not found",
			})
			continue
		}
		resp := rpcResponse{id: *frame.ID}
		if frame.Error != nil {
			resp.err = frame.Error
		} else {
			resp.result = frame.Result
		}
		return resp, true
	}
}

// reply writes an error response to a server request, through the
// same stdin pipe the client's own requests travel.
func (r *reader) reply(id *int, errObj map[string]any) error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": *id, "error": errObj,
	})
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	r.wmu.Lock()
	defer r.wmu.Unlock()
	_, err = io.WriteString(r.w, msg)
	return err
}

// headers reads the \r\n-separated header block and returns the
// content length.
func (r *reader) headers() (int, bool) {
	length := -1
	for {
		line, err := r.r.ReadString('\n')
		if err != nil {
			return 0, false
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if value, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return 0, false
			}
			length = n
		}
	}
	if length < 0 {
		return 0, false
	}
	return length, true
}
