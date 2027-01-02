package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
)

// testToken is the bearer token the test service is configured with.
const testToken = "test-secret-token"

// testClock is a clock a test moves. It also creates the manual tickers
// and timers leases read: Tick delivers a heartbeat tick, and Advance
// fires a timer once the clock reaches its deadline.
type testClock struct {
	mu              sync.Mutex
	t               time.Time
	tickers         []*manualTicker
	timers          []*manualTimer
	tickerDurations []time.Duration
	timerArmed      chan struct{}
}

// newTestClock returns a clock starting at a fixed time.
func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
}

// Now returns the clock's time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward and fires every timer whose deadline
// the clock passed.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	now := c.t
	timers := append([]*manualTimer(nil), c.timers...)
	c.mu.Unlock()
	for _, timer := range timers {
		timer.fireIfDue(now)
	}
}

// Tick delivers one heartbeat tick to every live ticker.
func (c *testClock) Tick() {
	now := c.Now()
	c.mu.Lock()
	tickers := append([]*manualTicker(nil), c.tickers...)
	c.mu.Unlock()
	for _, ticker := range tickers {
		ticker.tick(now)
	}
}

// NewTicker returns a ticker the test drives with Tick.
func (c *testClock) NewTicker(d time.Duration) leaseTicker {
	ticker := &manualTicker{c: make(chan time.Time, 1)}
	c.mu.Lock()
	c.tickers = append(c.tickers, ticker)
	c.tickerDurations = append(c.tickerDurations, d)
	c.mu.Unlock()
	return ticker
}

// TickerDurations returns the interval of every ticker created.
func (c *testClock) TickerDurations() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.tickerDurations...)
}

// ArmTimer returns a timer for an absolute deadline. Arming is atomic
// with Advancing: a deadline the clock already passed fires at once.
func (c *testClock) ArmTimer(_ func() time.Time, deadline time.Time) leaseTimer {
	timer := &manualTimer{c: make(chan time.Time, 1), deadline: deadline}
	c.mu.Lock()
	now := c.t
	if now.Before(deadline) {
		c.timers = append(c.timers, timer)
		armed := c.timerArmed
		c.mu.Unlock()
		if armed != nil {
			select {
			case armed <- struct{}{}:
			default:
			}
		}
		return timer
	}
	c.mu.Unlock()
	timer.mu.Lock()
	timer.fired = true
	timer.mu.Unlock()
	select {
	case timer.c <- now:
	default:
	}
	return timer
}

// TimerArmed returns a channel notified whenever ArmTimer registers a
// timer for a deadline the clock has not reached.
func (c *testClock) TimerArmed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timerArmed == nil {
		c.timerArmed = make(chan struct{}, 16)
	}
	return c.timerArmed
}

// manualTicker is a ticker a test ticks.
type manualTicker struct {
	c       chan time.Time
	mu      sync.Mutex
	stopped bool
}

func (t *manualTicker) C() <-chan time.Time { return t.c }

func (t *manualTicker) Stop() {
	t.mu.Lock()
	t.stopped = true
	t.mu.Unlock()
}

func (t *manualTicker) tick(now time.Time) {
	t.mu.Lock()
	stopped := t.stopped
	t.mu.Unlock()
	if stopped {
		return
	}
	select {
	case t.c <- now:
	default:
	}
}

// manualTimer is a timer that fires when the clock reaches its deadline.
type manualTimer struct {
	c        chan time.Time
	mu       sync.Mutex
	deadline time.Time
	stopped  bool
	fired    bool
}

func (t *manualTimer) C() <-chan time.Time { return t.c }

func (t *manualTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	wasLive := !t.stopped && !t.fired
	t.stopped = true
	return wasLive
}

func (t *manualTimer) fireIfDue(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.fired || now.Before(t.deadline) {
		return
	}
	t.fired = true
	select {
	case t.c <- now:
	default:
	}
}

// testService is an in-process remote service over a SQLite backend.
type testService struct {
	service *sqlite.Service
	server  *httptest.Server
	clock   *testClock
	url     string
	path    string
}

// newTestService starts a service over a fresh database on clock.
func newTestService(t *testing.T, clock *testClock) *testService {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	svc, err := sqlite.NewService(path, sqlite.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("opening the sqlite service: %v", err)
	}
	srv, err := remoteserve.New(svc, testToken)
	if err != nil {
		t.Fatalf("building the remote service: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		svc.Close()
	})
	return &testService{service: svc, server: ts, clock: clock, url: ts.URL, path: path}
}

// newTestTLSService starts a service over a fresh database on clock
// behind a TLS listener that trusts its test certificate, returning the
// matching client.
func newTestTLSService(t *testing.T, clock *testClock) (*testService, *http.Client) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	svc, err := sqlite.NewService(path, sqlite.WithServiceClock(clock.Now))
	if err != nil {
		t.Fatalf("opening the sqlite service: %v", err)
	}
	srv, err := remoteserve.New(svc, testToken)
	if err != nil {
		t.Fatalf("building the remote service: %v", err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		svc.Close()
	})
	return &testService{service: svc, server: ts, clock: clock, url: ts.URL, path: path}, ts.Client()
}

// testEnv is a shared clock and service.
type testEnv struct {
	clock *testClock
	svc   *testService
}

// newTestEnv starts a service on a shared clock.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	clock := newTestClock()
	return &testEnv{clock: clock, svc: newTestService(t, clock)}
}

// storeOptions are the defaults every test store gets: the shared
// clock, a 50ms lease with no heartbeat tick unless a test ticks one,
// and zero retry delay.
func (e *testEnv) storeOptions(opts ...Option) []Option {
	base := []Option{
		WithClock(e.clock.Now),
		WithLeaseOptions(session.LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, Now: e.clock.Now}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
	}
	return append(base, opts...)
}

// newStore opens a remote store over the environment's service.
func (e *testEnv) newStore(t *testing.T, opts ...Option) *Store {
	t.Helper()
	s := openStore(t, e.svc.url, e.clock, e.storeOptions(opts...)...)
	return s
}

// openStore opens a remote store with the clock's test ticker and timer
// seams installed, and closes it when the test ends.
func openStore(t *testing.T, url string, clock *testClock, opts ...Option) *Store {
	t.Helper()
	s, err := New(url, testToken, opts...)
	if err != nil {
		t.Fatalf("opening the remote store: %v", err)
	}
	if clock != nil {
		s.newTicker = clock.NewTicker
		s.newTimer = clock.ArmTimer
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// faultTransport wraps the default transport and lets a test intercept
// every request.
type faultTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	h    func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error)
	seen []string
}

// newFaultTransport returns a transport that forwards to the network.
func newFaultTransport() *faultTransport {
	return &faultTransport{base: http.DefaultTransport}
}

// SetHandler replaces the transport's interceptor.
func (f *faultTransport) SetHandler(h func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error)) {
	f.mu.Lock()
	f.h = h
	f.mu.Unlock()
}

// RoundTrip runs the interceptor.
func (f *faultTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.seen = append(f.seen, req.Method+" "+req.URL.EscapedPath())
	h := f.h
	f.mu.Unlock()
	next := func(r *http.Request) (*http.Response, error) {
		return f.base.RoundTrip(r)
	}
	if h != nil {
		return h(req, next)
	}
	return next(req)
}

// Requests returns the method and escaped path of every request sent.
func (f *faultTransport) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

// CountSuffix counts the requests whose path ends in suffix.
func (f *faultTransport) CountSuffix(suffix string) int {
	count := 0
	for _, req := range f.Requests() {
		if strings.HasSuffix(req, suffix) {
			count++
		}
	}
	return count
}

// errTransport is the injected transport failure.
var errTransport = errors.New("remote test: the injected transport failure")

// response builds a synthetic HTTP response with body.
func response(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// responseWithBody builds a synthetic HTTP response with body.
func responseWithBody(req *http.Request, status int, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
		Request:    req,
	}
}

// truncatedBody returns some bytes and then fails, as a truncated
// response does.
type truncatedBody struct {
	data []byte
	read bool
}

func (b *truncatedBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		n := copy(p, b.data)
		return n, nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (b *truncatedBody) Close() error { return nil }

// requestBody reads and restores a request's body.
func requestBody(t *testing.T, req *http.Request) []byte {
	t.Helper()
	if req.Body == nil {
		return nil
	}
	data, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		t.Fatalf("reading the request body: %v", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.ContentLength = int64(len(data))
	return data
}

// createHeader returns the header of a logged session.
func createdRecord(id string) *core.SessionCreatedRecord {
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         string(session.ModeLogged),
			CreatedAt:    "2026-10-20T00:00:00Z",
			WorkingDir:   "/tmp",
			Tools:        []core.ToolInfo{{Name: "bash", Class: core.ClassSideEffecting}, {Name: "read", Class: core.ClassReadOnly}},
			Build:        core.BuildInfo{Name: "poo", Version: "0.1.0"},
			Model:        core.SessionModel{ModelID: "m"},
			ContextLimit: 32768,
			ToolsMode:    "native",
		},
	}
}

// runStarted returns a run's first record.
func runStarted(runID string) *core.RunStartedRecord {
	return &core.RunStartedRecord{
		RecordMeta: core.NewRecordMeta("run.started"),
		RunID:      runID,
		StartedAt:  "2026-10-20T00:00:00Z",
		ModelID:    "m",
		ToolsMode:  "native",
	}
}

// toolCall returns a tool call's record.
func toolCall(runID string, turn int, handle, tool string) *core.ToolCallRecord {
	return &core.ToolCallRecord{
		RecordMeta: core.NewRecordMeta("tool.call"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		Tool:       tool,
		Arguments:  json.RawMessage(`{}`),
	}
}

// toolResult returns a tool result's record.
func toolResult(runID string, turn int, handle, tool string, outcome core.Outcome) *core.ToolResultRecord {
	return &core.ToolResultRecord{
		RecordMeta: core.NewRecordMeta("tool.result"),
		RunID:      runID,
		Turn:       turn,
		Handle:     handle,
		Tool:       tool,
		Outcome:    outcome,
		Text:       "done",
	}
}

// runSettled returns a run's settle record.
func runSettled(runID string) *core.RunSettledRecord {
	return &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      runID,
		Reason:     core.ReasonEndTurn,
		Detail:     core.SettleDetail{Source: "model"},
		SettledAt:  "2026-10-20T00:00:02Z",
	}
}

// runWaiting returns a run's waiting record.
func runWaiting(runID, deadline string) *core.RunWaitingRecord {
	return &core.RunWaitingRecord{
		RecordMeta: core.NewRecordMeta("run.waiting"),
		RunID:      runID,
		Turn:       1,
		Deadline:   deadline,
	}
}

// note returns a message record that names no run, so it leaves no
// pending work a load's recovery would resolve.
func note(text string) *core.MessageRecord {
	return &core.MessageRecord{
		RecordMeta: core.NewRecordMeta("message"),
		Turn:       1,
		Role:       "assistant",
		Content: []core.ContentBlock{
			{Kind: core.ContentText, Text: text},
		},
	}
}

// recordNames returns the names of some records, in order.
func recordNames(recs []core.Record) []string {
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.Meta().Record)
	}
	return out
}

// createSession creates a logged session on store.
func createSession(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.Create(context.Background(), createdRecord(id)); err != nil {
		t.Fatalf("Create(%q): %v", id, err)
	}
}

// recordSeqs returns the sequence numbers the stored record lines carry.
func recordSeqs(t *testing.T, lines [][]byte) []int64 {
	t.Helper()
	out := make([]int64, 0, len(lines))
	for _, line := range lines {
		var envelope struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			t.Fatalf("decoding a stored record line: %v", err)
		}
		out = append(out, envelope.Seq)
	}
	return out
}

// serviceRecords reads a session's records from the service directly.
func serviceRecords(t *testing.T, svc *testService, id string) [][]byte {
	t.Helper()
	lines, err := svc.service.ReadRecordsFrom(context.Background(), id, 1)
	if err != nil {
		t.Fatalf("reading the service records: %v", err)
	}
	return lines
}

// openLease returns the open session's lease.
func openLease(t *testing.T, s *Store) *remoteLease {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		t.Fatal("the store has no open session")
	}
	return s.open.lease
}

// setTickHooks installs the lease's tick hooks.
func setTickHooks(lease *remoteLease, before, after func()) {
	lease.mu.Lock()
	lease.tickHook = before
	lease.afterTick = after
	lease.mu.Unlock()
}

// setCheckHook installs the lease's CheckHeld test hook.
func setCheckHook(lease *remoteLease, hook func()) {
	lease.mu.Lock()
	lease.checkHook = hook
	lease.mu.Unlock()
}

// setWatchHook installs the lease's watchDeadline test hook.
func setWatchHook(lease *remoteLease, hook func()) {
	lease.mu.Lock()
	lease.watchHook = hook
	lease.mu.Unlock()
}

// waitClosed waits for a channel to close, failing after a hang guard.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitValue waits for a channel value, failing after a hang guard.
func waitValue[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// requireLeaseLost fails unless err is the lost lease.
func requireLeaseLost(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("error = %v, want the lost lease", err)
	}
}

// requireCode fails unless err is a store error with code.
func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want code %q", code)
	}
	got, ok := session.CodeOf(err)
	if !ok || got != code {
		t.Fatalf("error = %v (code %q), want code %q", err, got, code)
	}
}
