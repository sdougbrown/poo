// Package wire serves poo's public JSON-RPC protocol.
//
// The protocol is JSON-RPC 2.0. The binary supplies a factory that reads
// settings and builds sessions. Clients depend on the protocol package's
// contract, not the factory.
//
// The server is written for a client that may go away at any moment.
// A transport failure closes sessions owned by the connection and ends
// its attachments to shared sessions.
package wire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The bounds the transport enforces.
//
// The defaults are the plan's: a queue of ten thousand messages or
// sixteen mebibytes, a write that may take ten seconds, a teardown that
// may take five, a close's wait for a settling run that may take ten,
// and a permission ask that may take the asker chain's own budget.
const (
	// DefaultQueueMessages is how many messages the output queue holds.
	DefaultQueueMessages = 10000
	// DefaultQueueBytes is how many bytes the output queue holds.
	DefaultQueueBytes = 16 << 20
	// DefaultWriteStall is how long one write to the client may take.
	DefaultWriteStall = 10 * time.Second
	// DefaultDrain is how long the teardown waits for the output queue
	// to drain.
	DefaultDrain = 5 * time.Second
	// DefaultSettleWait is how long a close waits for a run another
	// goroutine is finalizing.
	//
	// The close waits for the run's commit. Two of the core's record
	// budgets cover the seal, where the finalizing goroutine can spend one
	// on its in-flight work and one on a delivery that work still has to
	// write. If the wait expires before the run commits, the close still
	// tears down the session but reports a store error.
	DefaultSettleWait = 10 * time.Second
	// DefaultEventPageBytes is the byte budget for one page of events.
	// It shares the core's page budget, so the knob has one definition.
	DefaultEventPageBytes = core.PageByteBudget
	// DefaultHistoryPageBytes is the byte budget for one page of
	// history. It shares the core's page budget, so the knob has one
	// definition.
	DefaultHistoryPageBytes = core.PageByteBudget
	// DefaultAttachmentLookups is the per-connection limit on concurrent
	// attachment resolver calls.
	DefaultAttachmentLookups = 3
)

// Bounds are the limits the transport enforces.
//
// A test shortens them: a queue that holds a hundred messages and a
// write that may take a millisecond make the failure paths reachable
// without waiting.
type Bounds struct {
	// QueueMessages is how many messages the output queue holds. Zero
	// takes the default.
	QueueMessages int
	// QueueBytes is how many bytes the output queue holds. Zero takes
	// the default.
	QueueBytes int
	// WriteStall is how long one write to the client may take. Zero
	// takes the default.
	WriteStall time.Duration
	// Drain is how long the teardown waits for the output queue to
	// drain. Zero takes the default.
	Drain time.Duration
	// SettleWait is how long a close waits for a run another goroutine
	// is finalizing. Zero takes the default.
	SettleWait time.Duration
	// EventPageBytes is the byte budget for one page of events. Zero
	// takes the default.
	EventPageBytes int
	// HistoryPageBytes is the byte budget for one page of history.
	// Zero takes the default.
	HistoryPageBytes int
	// AskBudget is how long a client may take to answer a permission
	// ask. Zero takes the asker chain's default.
	AskBudget time.Duration
	// LookupSlots is the maximum number of concurrent attachment resolver
	// calls per connection. Nonpositive values take the default.
	LookupSlots int
	// ReplayMessages is how many events a hub session's replay buffer
	// holds. Zero takes the default.
	ReplayMessages int
	// ReplayBytes is how many event bytes a hub session's replay buffer
	// holds. Zero takes the default.
	ReplayBytes int
}

// withDefaults returns the bounds with the defaults filled in.
func (b Bounds) withDefaults() Bounds {
	if b.QueueMessages <= 0 {
		b.QueueMessages = DefaultQueueMessages
	}
	if b.QueueBytes <= 0 {
		b.QueueBytes = DefaultQueueBytes
	}
	if b.WriteStall <= 0 {
		b.WriteStall = DefaultWriteStall
	}
	if b.Drain <= 0 {
		b.Drain = DefaultDrain
	}
	if b.SettleWait <= 0 {
		b.SettleWait = DefaultSettleWait
	}
	if b.EventPageBytes <= 0 {
		b.EventPageBytes = DefaultEventPageBytes
	}
	if b.HistoryPageBytes <= 0 {
		b.HistoryPageBytes = DefaultHistoryPageBytes
	}
	if b.AskBudget <= 0 {
		b.AskBudget = perm.DefaultWireBudget
	}
	if b.LookupSlots <= 0 {
		b.LookupSlots = DefaultAttachmentLookups
	}
	if b.ReplayMessages <= 0 {
		b.ReplayMessages = DefaultReplayMessages
	}
	if b.ReplayBytes <= 0 {
		b.ReplayBytes = DefaultReplayBytes
	}
	return b
}

// Options configure the server.
type Options struct {
	// In is the client's request stream. The server reads one JSON
	// object per line from it.
	In io.Reader
	// Out is the server's response stream. The server writes one JSON
	// object per line to it.
	Out io.Writer
	// Factory builds the sessions the server serves.
	Factory Factory
	// Build names the binary the server runs in.
	Build protocol.Build
	// Bounds are the limits the transport enforces.
	Bounds Bounds
	// View builds the connection's view host from what it holds of the
	// connection. Nil links none: the server announces no view, and the
	// view/* methods are methods it does not have.
	View func(ViewConn) ViewHost
	// Observe tracks openings for local inspection. Only observable openings
	// reach the observer stream.
	Observe *Fleet
	// Extension adds to the protocol: methods of its own, capability keys,
	// result fields, and notifications. Nil links none, and the server is
	// the plain one.
	Extension Extension
	// ResolveAttachments enables blob_id on run/prompt and run/message.
	// Nil accepts only inline attachments.
	ResolveAttachments AttachmentResolver
	// OnSubmissionAccepted receives each new tagged acceptance after its core record.
	// Calls may overlap. The callback must return promptly and must not panic.
	OnSubmissionAccepted func(SubmissionAcceptance)
	// Hub owns the sessions this process serves. When it is nil, the
	// server owns the sessions itself: they live as long as the
	// connection does, and the connection's end closes them — the one
	// connection of `poo serve`. When it is non-nil, the sessions the
	// connection opens live in the hub: they outlive the connection,
	// session/attach and session/detach are served, and the handshake
	// announces the attach capability. A binary that serves several
	// connections builds one hub with NewHub, passes it in every
	// Options it serves with, and closes the hub at the process's end.
	Hub *Hub
}

// AttachmentResolver reads all references in one input, in order including
// duplicates. Authorize every ID for the session and return one immutable
// byte slice per ID. Bound the batch to core.MaxImageBytes in total.
// Calls may overlap. Bound the work and do not consume or claim the blobs:
// resolution precedes admission and a client may repeat the request.
// Honor cancellation at connection teardown and set shorter I/O deadlines.
type AttachmentResolver func(ctx context.Context, sessionID string, blobIDs []string) ([][]byte, error)

// SubmissionAcceptance identifies a recorded input and the references it used.
type SubmissionAcceptance struct {
	SessionID    string
	SubmissionID string
	RunID        string
	InputID      string
	BlobIDs      []string
}

// FactoryEnv is what the server gives the factory when it builds a session.
type FactoryEnv struct {
	// Observer sees the session's events. The server sends them to the
	// client as notifications.
	Observer core.Observer
	// Client is the wire client. The session's policy asks it about
	// the calls the policy wants to ask about, and a client that did
	// not declare the permission_answers capability is never asked.
	Client perm.Client
	// LiveState reports whether the connected client negotiated the
	// live_state capability for this opening.
	LiveState bool
}

// Factory builds the sessions the server serves.
//
// The factory is the seam between the protocol and the binary: it knows
// the settings, the profiles and the models, and the server knows
// neither.
type Factory interface {
	// Profiles returns the profiles the binary offers.
	Profiles() []protocol.ProfileInfo
	// DefaultProfile returns the profile a session runs under when
	// its params name none.
	DefaultProfile() string
	// Capabilities returns what this binary can do. A factory that sets
	// Capabilities().LiveState must also populate Info.HistoryBeforeSeq
	// on Load so negotiated clients page history below the recovered boundary.
	Capabilities() protocol.Capabilities
	// Roles returns the models this binary talks to.
	Roles() protocol.ModelRoles
	// Create builds a session.
	Create(ctx context.Context, params protocol.CreateParams, env FactoryEnv) (*core.Session, *Info, error)
	// Load opens a recorded session.
	Load(ctx context.Context, params protocol.LoadParams, env FactoryEnv) (*core.Session, *Info, error)
	// Configure applies a configuration change to a session between
	// its runs, and says what the session runs at once it is applied.
	Configure(ctx context.Context, sess *core.Session, params protocol.ConfigureParams) (protocol.ConfigureResult, error)
	// Models returns the effective model catalog.
	Models(ctx context.Context, refresh bool) ([]protocol.ModelInfo, error)
	// Settings returns the effective settings, with the credentials
	// redacted.
	Settings(ctx context.Context) (map[string]any, error)
}

// StartupDiscovery optionally registers a connection for catalog changes
// before its first successful handshake reply. Registration must not block.
// The server runs non-nil work after queuing the reply and sends models/changed
// if the work reports a change. Other factories need no startup work.
type StartupDiscovery interface {
	RefreshStartupModels() func(context.Context) (bool, error)
}

// SessionLister is what a factory implements to serve session/list.
//
// It is optional: a Factory that does not implement it answers
// method_not_found, the way a binary built without the method does, so a
// custom binary keeps compiling when it does not list sessions.
type SessionLister interface {
	// ListSessions pages the sessions a store holds.
	ListSessions(ctx context.Context, params protocol.ListParams) (protocol.ListResult, error)
}

// Forker is a factory that can copy a session into a new one.
//
// It is optional: a factory that implements it serves session/fork, and one
// that does not answers method_not_found. The fork is the source's copy, so
// a factory that can load a session can usually fork it.
type Forker interface {
	// Fork copies a session up to a cut into a new session, and opens
	// it. The result is the load's.
	Fork(ctx context.Context, params protocol.ForkParams, env FactoryEnv) (*core.Session, *Info, error)
}

// Info is what the factory says about a session it built.
type Info struct {
	// Observable allows this opening to appear in the observer's fleet.
	Observable bool
	// Mode is the session's persistence mode: "logged" or "ephemeral".
	Mode string
	// Name is the session's name, and empty when it has none.
	Name string
	// SessionDir is the session's directory. It is set for a logged
	// session, and for a durable one whose store names a directory.
	SessionDir string
	// Tools are the tools the session offers.
	Tools []protocol.ToolInfo
	// Skills are the skills a person can invoke by name in the session.
	Skills []protocol.SkillInfo
	// Models are the models the session talks to.
	Models protocol.ModelRoles
	// RecoveredTail says the load truncated a torn tail.
	RecoveredTail bool
	// InterruptedRuns are the runs the load marked interrupted.
	InterruptedRuns []string
	// Warnings are the things the client should know about.
	Warnings []string
	// HistoryBeforeSeq is one past the last record recovered on load.
	// A factory that enables Capabilities().LiveState must set this on Load
	// so live_state clients page history below it without reading records
	// appended by the new opening.
	HistoryBeforeSeq int64
	// Lineage names the session this one was forked from, and is nil on
	// a session that was not forked.
	Lineage *core.SessionLineage
	// Records returns the session's records, oldest first.
	//
	// The server projects them into the session's history, so a
	// factory that keeps its records anywhere can serve it.
	Records func() []core.Record
	// Timestamps returns the session's created_at and latest activity
	// timestamps without copying the record slice. When nil, hub listing
	// falls back to scanning Records.
	Timestamps func() (createdAt, lastActivity string)
	// Release releases what holds the session: the store that took
	// its lock, and the lock itself.
	//
	// The server calls it at the end of the close ordering, after the
	// session's records are flushed.
	Release func() error
}

// Serve runs the server until the client goes away.
//
// The server reads the client's requests from the options' reader and
// writes its answers to the options' writer. It returns when the client
// closes the stream, or when the transport fails.
//
// Without a shared hub, Serve waits for its sessions to close and their
// stores to be released. It returns any teardown or transport errors.
// With a shared hub, Serve only detaches the connection from its sessions.
func Serve(opts Options) error {
	if opts.In == nil || opts.Out == nil {
		return errors.New("wire: the server needs a reader and a writer")
	}
	if err := validateOptions(opts); err != nil {
		return err
	}
	return newServer(opts).runStream()
}

// ServeMessages serves a connection with its own framing. The read function
// returns one complete message or an error. A clean disconnect returns io.EOF.
// The write function sends one message without a newline.
// Each function has one caller at a time. Close the connection when ServeMessages
// returns to release any I/O still blocked after a transport failure.
// Options.In and Options.Out are unused.
func ServeMessages(opts Options, read func() ([]byte, error), write func([]byte) error) error {
	if read == nil || write == nil {
		return errors.New("wire: the server needs a message reader and writer")
	}
	if err := validateOptions(opts); err != nil {
		return err
	}
	return newServer(opts).run(read, func(line []byte) error {
		return write(bytes.TrimSuffix(line, []byte{'\n'}))
	})
}

func validateOptions(opts Options) error {
	if opts.Factory == nil {
		return errors.New("wire: the server needs a factory")
	}
	return validateExtension(opts.Extension)
}

// server is the running server.
type server struct {
	// opts are the server's configuration.
	opts Options
	// bounds are the limits the transport enforces, with the defaults
	// filled in.
	bounds Bounds
	// factory builds the sessions.
	factory Factory
	// Order catalog snapshots and view publication without locking plain reads.
	catalogMu sync.Mutex
	// lookupCtx ends before teardown closes the sessions.
	lookupCtx     context.Context
	cancelLookups context.CancelFunc
	// lookupSlots bounds concurrent resolver calls across all sessions.
	lookupSlots chan struct{}
	// out is the output queue.
	out *output
	// client is the connected client and the permission asker's client.
	client *wireClient
	// host serves the view surface, nil when the binary links none.
	host ViewHost
	// extension adds the binary's own methods and notifications, nil when
	// the binary links none.
	extension Extension
	// extensionMethods are the method names the extension serves, taken
	// once so a dispatch and a serving check read the same set.
	extensionMethods map[string]bool
	// viewDrain names the sessions whose view lines the queue dropped.
	viewDrain viewDrain

	// hub is the hub the server serves sessions from, nil when the
	// server owns the sessions itself.
	hub *Hub
	// mu guards the fields below it.
	mu sync.Mutex
	// sessions are the sessions the server serves, by id: its own in a
	// private-hub server, the hub's and its attachments in a hub server.
	sessions map[string]*session
	// attachments are the sessions this connection attached to, by id,
	// held beside sessions so a detach and a dropped connection end
	// only the attachment.
	attachments map[string]*attachment
	// detaching seals a hub connection before teardown snapshots its attachments.
	detaching bool
	// nextOpening assigns each session registration its own opening number.
	nextOpening int64
	// nextRequest is the last transport ID allocated on this connection.
	nextRequest uint64
	// pending holds server-initiated requests, by transport ID.
	pending map[string]pendingRequest
	// requestIDs indexes pending deliveries by logical identity and attachment.
	requestIDs map[requestDeliveryKey]string
	// initialized reports that the handshake is done.
	initialized bool
	// liveState is the negotiated live_state capability, frozen at the first
	// successful initialize.
	liveState bool
	// view is the negotiated view surface, frozen with liveState.
	view bool
	// clientInfo is what the handshake said about the client.
	clientInfo protocol.Client

	// failed is closed when the transport fails.
	failed chan struct{}
	// failOnce guards the failure.
	failOnce sync.Once
	// failErr is why the transport failed.
	failErr error
	// writerDone is closed when the writer goroutine has ended.
	writerDone chan struct{}
}

// newServer builds a server.
func newServer(opts Options) *server {
	bounds := opts.Bounds.withDefaults()
	s := &server{
		opts:             opts,
		bounds:           bounds,
		factory:          opts.Factory,
		out:              newOutput(bounds.QueueMessages, bounds.QueueBytes),
		extension:        opts.Extension,
		extensionMethods: map[string]bool{},
		sessions:         map[string]*session{},
		attachments:      map[string]*attachment{},
		pending:          map[string]pendingRequest{},
		requestIDs:       map[requestDeliveryKey]string{},
		failed:           make(chan struct{}),
		writerDone:       make(chan struct{}),
		hub:              opts.Hub,
	}
	for _, method := range extensionMethodsOf(opts.Extension) {
		s.extensionMethods[method] = true
	}
	s.client = &wireClient{srv: s}
	s.lookupCtx, s.cancelLookups = context.WithCancel(context.Background())
	if opts.ResolveAttachments != nil {
		s.lookupSlots = make(chan struct{}, bounds.LookupSlots)
	}
	if s.hub != nil {
		s.hub.addConn(s)
	}
	if opts.View != nil {
		s.host = opts.View(viewConn{srv: s})
	}
	return s
}

// servesAttachment reports that the connection holds an attachment to the
// session, whether it opened the session or attached to it.
func (s *server) servesAttachment(entry *session) bool {
	return s.attachmentOf(entry) != nil
}

// attachCapable reports that the server serves session/attach: its hub
// is shared, so the sessions it opens outlive the connection.
func (s *server) attachCapable() bool {
	return s.hub != nil
}

// halfQueueBudget returns the byte budget a single large response line may
// claim from the output queue: half the queue's bytes, leaving the other half
// for the envelope and concurrent traffic.
func halfQueueBudget(queueBytes int) int {
	return queueBytes / 2
}

// pageBudget returns a page's byte budget, clamped to halfQueueBudget.
//
// A deployment that lowers QueueBytes lowers the page budgets with it:
// a page is one line the queue takes, and a budget above the queue's
// own would refuse the page — the failure the budgets exist to prevent.
// The other half covers the response's envelope and whatever a
// re-encoding of the page adds.
func pageBudget(bound, queueBytes int) int {
	half := halfQueueBudget(queueBytes)
	if bound > half {
		return half
	}
	return bound
}

func (s *server) runStream() error {
	reader := bufio.NewReader(s.opts.In)
	return s.run(func() ([]byte, error) {
		for {
			line, err := reader.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				return bytes.TrimRight(line, "\r\n"), err
			}
			if err != nil {
				return nil, err
			}
		}
	}, func(line []byte) error {
		_, err := s.opts.Out.Write(line)
		return err
	})
}

// run serves the client until the input ends or the transport fails.
func (s *server) run(read func() ([]byte, error), write func([]byte) error) error {
	go s.writeLoop(write)
	readDone := make(chan error, 1)
	go func() { readDone <- s.readLoop(read) }()

	var readErr error
	select {
	case readErr = <-readDone:
	case <-s.failed:
		// The transport failed. The reader may still be waiting for a
		// line that will never come: the teardown does not wait for
		// it.
	}
	s.cancelLookups()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		// The stream broke. It is a transport failure, and it takes the
		// same path as a queue that overflowed.
		s.fail(fmt.Errorf("wire: reading the client: %w", readErr))
	}
	// The sessions are closed either way: a client that hung up and a
	// transport that broke both leave the sessions to be closed. A hub
	// server ends its attachments instead: the sessions live on in the
	// hub for the connections still attached to them.
	source := sourceCancelClose
	if s.failedNow() {
		source = sourceTransportFailed
	}
	closeErr := s.closeAll(source)
	if s.host != nil {
		s.host.CloseAll()
	}
	if s.hub != nil {
		s.hub.removeConn(s)
	}
	if s.failedNow() {
		// The output is not drained: the client is not reading, and
		// the server never waits on the output to finish its teardown.
		s.out.stop(false)
		return errors.Join(s.failure(), closeErr)
	}
	// The client hung up. Drain the queue within its bound.
	s.out.close()
	select {
	case <-s.writerDone:
	case <-time.After(s.bounds.Drain):
	}
	return closeErr
}

// failedNow reports that the transport failed.
func (s *server) failedNow() bool {
	select {
	case <-s.failed:
		return true
	default:
		return false
	}
}

// failure returns why the transport failed.
func (s *server) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failErr == nil {
		return errors.New("wire: the transport failed")
	}
	return s.failErr
}

// fail reports that the transport failed.
//
// The first failure is the one that counts: the queue overflowing, a
// write error and a write stall all take the same path, and only the
// first one is reported.
func (s *server) fail(err error) {
	s.failOnce.Do(func() {
		s.mu.Lock()
		s.failErr = err
		s.mu.Unlock()
		s.cancelLookups()
		close(s.failed)
	})
}

// writeLoop writes the queued messages to the client.
//
// The writer is the only goroutine that writes, so the messages reach
// the client in the order they were queued.
func (s *server) writeLoop(write func([]byte) error) {
	defer close(s.writerDone)
	for {
		line, ok := s.out.pop()
		if !ok {
			return
		}
		if err := s.writeLine(write, line); err != nil {
			s.fail(err)
			return
		}
	}
}

// writeLine writes one message, under the stall watchdog.
//
// A write that does not return in time is a transport failure, even
// when the queue is not full: the client is not reading, and the server
// would wait for it forever.
func (s *server) writeLine(write func([]byte) error, line []byte) error {
	stall := s.bounds.WriteStall
	done := make(chan error, 1)
	go func() {
		done <- write(line)
	}()
	timer := time.NewTimer(stall)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("wire: writing to the client: %w", err)
		}
		return nil
	case <-timer.C:
		return fmt.Errorf("wire: the write to the client took more than %s", stall)
	}
}

// readLoop reads the client's requests.
//
// The reader dispatches the requests concurrently, so a request that
// waits — an inspect that waits for a settle — never holds up the
// answer to a server-initiated request.
func (s *server) readLoop(read func() ([]byte, error)) error {
	for {
		msg, err := read()
		if err == nil || msg != nil {
			s.handleLine(msg)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// handleLine acts on one line of the client's stream.
func (s *server) handleLine(line []byte) {
	var msg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
		Result  json.RawMessage `json:"result"`
		Error   *protocol.Error `json:"error"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		// The line is not JSON, so the request is unknown: the answer
		// carries the null id, as JSON-RPC says.
		s.respondError(json.RawMessage("null"), protocol.Errorf(protocol.CodeParseError, protocol.DataParseError,
			"the line is not JSON: %v", err))
		return
	}
	if msg.Method != "" && msg.JSONRPC != "2.0" {
		s.respondError(msg.ID, protocol.Errorf(protocol.CodeInvalidRequest, protocol.DataInvalidRequest,
			"the request's jsonrpc must be \"2.0\", not %q", msg.JSONRPC))
		return
	}
	if msg.Method == "" {
		if len(msg.ID) == 0 {
			// The line is neither a request nor an answer.
			s.respondError(json.RawMessage("null"), protocol.Errorf(protocol.CodeInvalidRequest, protocol.DataInvalidRequest,
				"the line is neither a request nor an answer"))
			return
		}
		// The line is an answer to one of the server's requests.
		s.deliverResponse(msg.ID, msg.Result, msg.Error)
		return
	}
	req := protocol.Request{JSONRPC: msg.JSONRPC, ID: msg.ID, Method: msg.Method, Params: msg.Params}
	if req.Method == protocol.MethodInitialize {
		// The handshake is answered in the reader's own goroutine, so
		// that every later request sees a finished handshake.
		first := !s.isInitialized()
		result, rerr := s.initialize(req.Params)
		var refresh func(context.Context) (bool, error)
		if f, ok := s.factory.(StartupDiscovery); ok && first && rerr == nil {
			refresh = f.RefreshStartupModels()
		}
		s.respond(req, result, rerr)
		if refresh != nil {
			go s.refreshStartupModels(refresh)
		}
		return
	}
	if !s.isInitialized() {
		s.respondError(req.ID, protocol.Errorf(protocol.CodeNotInitialized, protocol.DataNotInitialized,
			"the client must call %s first", protocol.MethodInitialize))
		return
	}
	if !s.serves(req.Method) {
		s.respondError(req.ID, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
			"there is no method %q", req.Method))
		return
	}
	go func() {
		result, rerr := s.dispatch(req)
		if _, answered := result.(responseQueued); answered {
			// The method queued its response itself, in the order it
			// chose: the caller adds no second one.
			return
		}
		s.respond(req, result, rerr)
	}()
}

// respond writes the answer to a request.
//
// A request without an id is a notification: the server acts on it and
// answers nothing.
func (s *server) respond(req protocol.Request, result any, rerr *protocol.Error) {
	if len(req.ID) == 0 {
		return
	}
	if rerr != nil {
		s.respondError(req.ID, rerr)
		return
	}
	if rerr := s.respondResult(req, result); rerr != nil {
		// A result that cannot be encoded is still answered: the client
		// hears the failure instead of waiting for an answer that never
		// comes.
		s.respondError(req.ID, rerr)
	}
}

// respondResult queues the answer to a request.
//
// The methods that name a session queue their response themselves, so
// the response is in the ordered writer before the session's first
// notification can be.
func (s *server) respondResult(req protocol.Request, result any) *protocol.Error {
	line, rerr := s.resultLine(req, result)
	if line != nil {
		_ = s.sendLine(line)
	}
	return rerr
}

func (s *server) resultLine(req protocol.Request, result any) ([]byte, *protocol.Error) {
	if len(req.ID) == 0 {
		return nil, nil
	}
	return encodeResultLine(req.ID, s.extendResult(req.Method, result))
}

// Include the JSON-RPC envelope and newline in the queue cost.
func encodeResultLine(id json.RawMessage, result any) ([]byte, *protocol.Error) {
	encoded, err := json.Marshal(result)
	if err == nil {
		encoded, err = json.Marshal(protocol.Response{JSONRPC: "2.0", ID: id, Result: encoded})
	}
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
			"the result could not be encoded: %v", err)
	}
	return append(encoded, '\n'), nil
}

// respondError writes a failure to a request.
func (s *server) respondError(id json.RawMessage, rerr *protocol.Error) {
	if len(id) == 0 {
		// A failure of a notification is not reported: the client
		// asked for no answer.
		return
	}
	response := protocol.Response{JSONRPC: "2.0", ID: id, Error: rerr}
	if rerr.Data != nil && rerr.Data.Recovery != nil {
		// The refusal takes priority over optional recovery data.
		if line, err := json.Marshal(response); err == nil {
			err = s.out.push(append(line, '\n'))
			if err != errOutputOverflow {
				if err != nil {
					s.fail(err)
				}
				return
			}
			base, data := *rerr, *rerr.Data
			data.Recovery = nil
			base.Data = &data
			response.Error = &base
		}
	}
	_ = s.send(response)
}

// encodeNotificationLine returns the JSON-RPC notification line for a method
// and its parameters, newline included.
func encodeNotificationLine(method string, params any) ([]byte, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	line, err := json.Marshal(protocol.Notification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  encoded,
	})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// sendLine queues an already-encoded line for the client.
//
// A queue that is full is a transport failure: the client stopped
// reading, and the server waits for it no longer.
func (s *server) sendLine(line []byte) error {
	if err := s.out.push(line); err != nil {
		s.fail(err)
		return err
	}
	return nil
}

// send queues a message for the client.
func (s *server) send(msg any) error {
	line, err := json.Marshal(msg)
	if err != nil {
		err = fmt.Errorf("wire: encoding a message: %w", err)
		s.fail(err)
		return err
	}
	return s.sendLine(append(line, '\n'))
}

// sendNotification queues a notification for the client.
func (s *server) sendNotification(method string, params any) error {
	line, err := encodeNotificationLine(method, params)
	if err != nil {
		err = fmt.Errorf("wire: encoding a notification: %w", err)
		s.fail(err)
		return err
	}
	return s.sendLine(line)
}

// isInitialized reports that the handshake is done.
func (s *server) isInitialized() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initialized
}

// liveStateEnabled reports whether both the factory and the connected client
// negotiated the live_state capability at the first handshake.
func (s *server) liveStateEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveState
}

// baseInitializeResult builds the handshake result shared by both stock
// and extension builds.
func (s *server) baseInitializeResult(version int) protocol.InitializeResult {
	caps := s.factory.Capabilities()
	caps.AttachmentRefs = s.opts.ResolveAttachments != nil
	caps.InputSubmissions = true
	caps.LiveState = s.liveStateEnabled()
	caps.Fork = s.canFork()
	caps.Attach = s.attachCapable()
	caps.View = nil
	if s.viewEnabled() {
		caps.View = &protocol.ViewServerCapability{Version: protocol.ViewVersion}
	}
	return protocol.InitializeResult{
		ProtocolVersion: version,
		Build:           s.opts.Build,
		Profiles:        s.factory.Profiles(),
		DefaultProfile:  s.factory.DefaultProfile(),
		Models:          s.factory.Roles(),
		Capabilities:    caps,
	}
}

// serves reports that this server answers the method for this client: a
// method the build or the extension has, the live-state pull only once
// negotiated, the view methods only when the binary links a host, and the
// fork only when the factory can make one.
func (s *server) serves(method string) bool {
	switch {
	case isViewMethod(method):
		return s.host != nil
	case method == protocol.MethodSessionLiveState:
		return s.liveStateEnabled()
	case method == protocol.MethodSessionFork:
		return s.canFork()
	case method == protocol.MethodSessionAttach || method == protocol.MethodSessionDetach:
		// The attach surface exists only where sessions outlive the
		// connection: a private-hub server answers it with
		// method_not_found, the way a build without a view host does.
		return s.attachCapable()
	}
	return s.knownMethod(method)
}

// canFork reports that the factory can copy a session into a new one.
//
// The fork is optional: a factory that does not implement Forker makes the
// method one the server does not have. The handshake then announces no fork
// capability.
func (s *server) canFork() bool {
	_, ok := s.factory.(Forker)
	return ok
}

// knownMethod reports that the server has the method: a built-in one, or one
// the extension serves.
func (s *server) knownMethod(method string) bool {
	return builtinMethod(method) || s.extensionServes(method)
}

// builtinMethod reports that the protocol serves the method.
//
// The table is the one catalog of the served set: a method the server
// dispatches that the table does not name would serve without a schema,
// and a notification or an ask is not a method the client calls. The
// handshake and the view methods are answered before this check, and
// the live-state pull is gated on its negotiation in serves.
func builtinMethod(method string) bool {
	shape, ok := protocol.Methods[method]
	return ok && !shape.Notification && !shape.ServerAsk
}
