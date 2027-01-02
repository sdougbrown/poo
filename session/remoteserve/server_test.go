package remoteserve

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
	"github.com/sdougbrown/poo/session/sqlite"
)

const testBearerToken = "test-bearer-token-8f3c9a1e"

// countingBackend wraps another Backend, counts every operation and
// returns fail from every operation when it is set.
type countingBackend struct {
	Backend
	mu    sync.Mutex
	calls int
	fail  error
}

func (b *countingBackend) record() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	return b.fail
}

func (b *countingBackend) Calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *countingBackend) SetFail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = err
}

func (b *countingBackend) Create(ctx context.Context, header []byte, ownerID string, pid int, host string, ttl time.Duration) (string, time.Time, string, error) {
	if err := b.record(); err != nil {
		return "", time.Time{}, "", err
	}
	if b.Backend == nil {
		return "", time.Time{}, "", nil
	}
	return b.Backend.Create(ctx, header, ownerID, pid, host, ttl)
}

func (b *countingBackend) Acquire(ctx context.Context, id, ownerID string, pid int, host string, ttl time.Duration) (string, time.Time, string, error) {
	if err := b.record(); err != nil {
		return "", time.Time{}, "", err
	}
	if b.Backend == nil {
		return "", time.Time{}, "", nil
	}
	return b.Backend.Acquire(ctx, id, ownerID, pid, host, ttl)
}

func (b *countingBackend) Renew(ctx context.Context, id, token string, ttl time.Duration) (time.Time, error) {
	if err := b.record(); err != nil {
		return time.Time{}, err
	}
	if b.Backend == nil {
		return time.Time{}, nil
	}
	return b.Backend.Renew(ctx, id, token, ttl)
}

func (b *countingBackend) Release(ctx context.Context, id, token string) error {
	if err := b.record(); err != nil {
		return err
	}
	if b.Backend == nil {
		return nil
	}
	return b.Backend.Release(ctx, id, token)
}

func (b *countingBackend) AppendBatch(ctx context.Context, id, token, batchID string, firstSeq int64, lines [][]byte) (int64, error) {
	if err := b.record(); err != nil {
		return 0, err
	}
	if b.Backend == nil {
		return 0, nil
	}
	return b.Backend.AppendBatch(ctx, id, token, batchID, firstSeq, lines)
}

func (b *countingBackend) ReadRecordsFrom(ctx context.Context, id string, fromSeq int64) ([][]byte, error) {
	if err := b.record(); err != nil {
		return nil, err
	}
	if b.Backend == nil {
		return nil, nil
	}
	return b.Backend.ReadRecordsFrom(ctx, id, fromSeq)
}

func (b *countingBackend) Metadata(ctx context.Context, id string) (session.Metadata, error) {
	if err := b.record(); err != nil {
		return session.Metadata{}, err
	}
	if b.Backend == nil {
		return session.Metadata{}, nil
	}
	return b.Backend.Metadata(ctx, id)
}

func (b *countingBackend) List(ctx context.Context) ([]session.Listing, error) {
	if err := b.record(); err != nil {
		return nil, err
	}
	if b.Backend == nil {
		return nil, nil
	}
	return b.Backend.List(ctx)
}

func (b *countingBackend) Prune(ctx context.Context, policy session.Policy) (*session.PruneResult, error) {
	if err := b.record(); err != nil {
		return nil, err
	}
	if b.Backend == nil {
		return nil, nil
	}
	return b.Backend.Prune(ctx, policy)
}

func (b *countingBackend) Fork(ctx context.Context, id string, atSeq int64, build core.BuildInfo) (session.Metadata, error) {
	if err := b.record(); err != nil {
		return session.Metadata{}, err
	}
	if b.Backend == nil {
		return session.Metadata{}, nil
	}
	return b.Backend.Fork(ctx, id, atSeq, build)
}

func (b *countingBackend) Discard(ctx context.Context, id string) error {
	if err := b.record(); err != nil {
		return err
	}
	if b.Backend == nil {
		return nil
	}
	return b.Backend.Discard(ctx, id)
}

func newTestServer(t *testing.T, backend Backend, opts ...Option) *Server {
	t.Helper()
	srv, err := New(backend, testBearerToken, opts...)
	if err != nil {
		t.Fatalf("building the service: %v", err)
	}
	return srv
}

func newSQLiteService(t *testing.T) *sqlite.Service {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	svc, err := sqlite.NewService(path)
	if err != nil {
		t.Fatalf("opening the SQLite service: %v", err)
	}
	t.Cleanup(func() { svc.Close() })
	return svc
}

// headerLine returns an encoded session.created line for id.
func headerLine(t *testing.T, id string) []byte {
	t.Helper()
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         string(session.ModeLogged),
			CreatedAt:    "2026-12-31T00:00:00Z",
			WorkingDir:   "/tmp",
			Tools:        []core.ToolInfo{{Name: "bash", Class: core.ClassSideEffecting}},
			Build:        core.BuildInfo{Name: "poo", Version: "test"},
			Model:        core.SessionModel{ModelID: "m"},
			ContextLimit: 32768,
			ToolsMode:    "native",
		},
	}
	core.Stamp(created, 1, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
	return encodeRecordLine(t, created)
}

// encodeRecordLine encodes rec after stamping its sequence and time.
func encodeRecordLine(t *testing.T, rec core.Record) []byte {
	t.Helper()
	line, err := session.NewCodec().Encode(rec)
	if err != nil {
		t.Fatalf("encoding %s: %v", rec.Meta().Record, err)
	}
	return line
}

// namedLine returns an encoded session.named line at seq.
func namedLine(t *testing.T, seq int64, name string) []byte {
	t.Helper()
	rec := &core.SessionNamedRecord{
		RecordMeta: core.NewRecordMeta("session.named"),
		Name:       name,
		NamedAt:    "2026-12-31T00:00:01Z",
	}
	core.Stamp(rec, seq, time.Date(2026, 12, 31, 0, 0, 1, 0, time.UTC))
	return encodeRecordLine(t, rec)
}

// doRequest sends one HTTP request and returns its status and body.
func doRequest(t *testing.T, client *http.Client, method, url string, body []byte, authHeader string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("building %s %s: %v", method, url, err)
	}
	if authHeader != "" {
		req.Header.Set(remotewire.AuthorizationHeader, authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the response to %s %s: %v", method, url, err)
	}
	return resp.StatusCode, data
}

// bearer returns the configured authorization header value.
func bearer() string {
	return remotewire.BearerPrefix + testBearerToken
}

func decodeEnvelope(t *testing.T, body []byte) remotewire.Envelope {
	t.Helper()
	var env remotewire.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decoding envelope %s: %v", body, err)
	}
	return env
}

// callOK sends an authenticated request with a JSON body and decodes its
// result.
func callOK(t *testing.T, client *http.Client, method, url string, body, out any) {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			t.Fatalf("marshalling request body: %v", err)
		}
	}
	status, respBody := doRequest(t, client, method, url, payload, bearer())
	env := decodeEnvelope(t, respBody)
	if status != http.StatusOK || !env.OK || env.Error != nil {
		t.Fatalf("%s %s: status %d body %s", method, url, status, respBody)
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			t.Fatalf("decoding result of %s %s from %s: %v", method, url, env.Result, err)
		}
	}
}

// logCapture collects log lines for tests.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(&c.buf, "%s %s", r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&c.buf, " %s=%v", a.Key, a.Value)
		return true
	})
	fmt.Fprintln(&c.buf)
	return nil
}

func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// closeNotifyListener signals when the server closes its listener.
type closeNotifyListener struct {
	net.Listener
	closed chan struct{}
	once   sync.Once
}

func (l *closeNotifyListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

// taggedListener is a non-comparable net.Listener value: embedding a
// net.Listener in a struct with a slice field makes the struct type
// non-comparable.
type taggedListener struct {
	net.Listener
	Tags []string
}

// fakeListener is a non-loopback TCP listener that never accepts.
type fakeListener struct {
	addr    net.Addr
	closed  chan struct{}
	once    sync.Once
	accepts atomic.Int32
}

func newFakeListener(addr net.Addr) *fakeListener {
	return &fakeListener{addr: addr, closed: make(chan struct{})}
}

func (l *fakeListener) Accept() (net.Conn, error) {
	l.accepts.Add(1)
	return nil, errors.New("the fake listener does not accept")
}

func (l *fakeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *fakeListener) Addr() net.Addr { return l.addr }

func TestTheWireLeaseClampMatchesTheSQLiteService(t *testing.T) {
	if sqlite.MaxServiceLeaseTTL != remotewire.MaxServiceLeaseTTL {
		t.Fatalf("sqlite.MaxServiceLeaseTTL = %s, want remotewire.MaxServiceLeaseTTL = %s", sqlite.MaxServiceLeaseTTL, remotewire.MaxServiceLeaseTTL)
	}
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "sessions.db")
	service, err := sqlite.NewService(path, sqlite.WithServiceClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("opening the SQLite service: %v", err)
	}
	t.Cleanup(func() { service.Close() })

	for i, tc := range []struct {
		name string
		ttl  time.Duration
	}{
		{"negative", -time.Second},
		{"zero", 0},
		{"one millisecond", time.Millisecond},
		{"below default", session.DefaultLeaseTTL - time.Millisecond},
		{"default", session.DefaultLeaseTTL},
		{"at maximum", sqlite.MaxServiceLeaseTTL},
		{"above maximum", sqlite.MaxServiceLeaseTTL + time.Second},
		{"duration maximum", time.Duration(math.MaxInt64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("ttl-%d", i)
			token, expiresAt, _, err := service.Create(context.Background(), headerLine(t, id), "owner", 1, "host", tc.ttl)
			if err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			if token == "" {
				t.Fatal("the create returned no lease token")
			}
			got := expiresAt.Sub(now)
			want := remotewire.ClampLeaseTTL(tc.ttl)
			if got != want {
				t.Fatalf("the SQLite service granted %s for a requested %s, want the wire clamp %s", got, tc.ttl, want)
			}
		})
	}
}

// gatedListBackend blocks List until release and ignores request
// cancellation.
type gatedListBackend struct {
	Backend
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *gatedListBackend) List(ctx context.Context) ([]session.Listing, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return nil, nil
}

// panickingBackend panics with value from List.
type panickingBackend struct {
	Backend
	value any
}

func (b *panickingBackend) List(ctx context.Context) ([]session.Listing, error) {
	panic(b.value)
}

// failingAcceptListener accepts one connection, waits for ready, then
// fails every later accept with err.
type failingAcceptListener struct {
	net.Listener
	accepted atomic.Int32
	ready    <-chan struct{}
	err      error
}

func (l *failingAcceptListener) Accept() (net.Conn, error) {
	if l.accepted.Add(1) == 1 {
		return l.Listener.Accept()
	}
	<-l.ready
	return nil, l.err
}

func TestServeCleansUpWhenTheListenerFails(t *testing.T) {
	type answer struct {
		status int
		body   []byte
		err    error
	}
	startRequest := func(t *testing.T, addr string, answered chan<- answer) {
		t.Helper()
		go func() {
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+remotewire.SessionsPath, nil)
			if err != nil {
				answered <- answer{err: err}
				return
			}
			req.Header.Set(remotewire.AuthorizationHeader, bearer())
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				answered <- answer{err: err}
				return
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			answered <- answer{status: resp.StatusCode, body: body, err: readErr}
		}()
	}

	t.Run("drains an active request before returning the serving error", func(t *testing.T) {
		gated := &gatedListBackend{entered: make(chan struct{}), release: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gated.release) }) }
		t.Cleanup(release)
		srv := newTestServer(t, gated)
		raw, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		wantErr := errors.New("injected listener failure")
		ln := &failingAcceptListener{Listener: raw, ready: gated.entered, err: wantErr}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()
		answered := make(chan answer, 1)
		startRequest(t, ln.Addr().String(), answered)
		select {
		case <-gated.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never reached the backend")
		}
		select {
		case err := <-serveDone:
			t.Fatalf("Serve returned %v while an accepted request was still active", err)
		case <-time.After(100 * time.Millisecond):
		}
		release()
		got := <-answered
		if got.err != nil {
			t.Fatalf("the active request failed during the drain: %v", got.err)
		}
		if got.status != http.StatusOK {
			t.Fatalf("the active request returned status %d body %s, want 200", got.status, got.body)
		}
		if env := decodeEnvelope(t, got.body); !env.OK {
			t.Fatalf("the active request returned failure envelope %s", got.body)
		}
		select {
		case err := <-serveDone:
			if !errors.Is(err, wantErr) {
				t.Fatalf("Serve returned %v, want the original serving error %v", err, wantErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve did not return after the drain completed")
		}
	})

	t.Run("force closes after the teardown bound", func(t *testing.T) {
		gated := &gatedListBackend{entered: make(chan struct{}), release: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(gated.release) }) }
		t.Cleanup(release)
		srv := newTestServer(t, gated)
		srv.shutdownTimeout = 100 * time.Millisecond
		raw, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		wantErr := errors.New("injected listener failure")
		ln := &failingAcceptListener{Listener: raw, ready: gated.entered, err: wantErr}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()
		answered := make(chan answer, 1)
		startRequest(t, ln.Addr().String(), answered)
		select {
		case <-gated.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never reached the backend")
		}
		select {
		case err := <-serveDone:
			t.Fatalf("Serve returned %v without waiting for the teardown bound", err)
		case <-time.After(40 * time.Millisecond):
		}
		select {
		case err := <-serveDone:
			if !errors.Is(err, wantErr) {
				t.Fatalf("Serve returned %v, want the original serving error %v", err, wantErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve did not return after the teardown bound")
		}
		select {
		case got := <-answered:
			if got.err == nil {
				t.Fatalf("the accepted connection still produced a response: status %d body %s", got.status, got.body)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the accepted connection was not closed by the force-close teardown")
		}
	})
}

// gatedServingError pauses net/http's Accept-error handling after the
// shutdown check and before returning the error to the serving caller.
type gatedServingError struct {
	err     error
	checked chan struct{}
	release chan struct{}
}

func (e *gatedServingError) Error() string { return e.err.Error() }

func (e *gatedServingError) Unwrap() error { return e.err }

func (e *gatedServingError) Timeout() bool { return false }

func (e *gatedServingError) Temporary() bool {
	close(e.checked)
	<-e.release
	return false
}

// coordinatedFailureListener accepts one connection, fails every later
// accept with err, and signals when the server closes the listener.
type coordinatedFailureListener struct {
	net.Listener
	accepts   atomic.Int32
	closed    chan struct{}
	closeOnce sync.Once
	err       error
}

func (l *coordinatedFailureListener) Accept() (net.Conn, error) {
	if l.accepts.Add(1) == 1 {
		return l.Listener.Accept()
	}
	return nil, l.err
}

func (l *coordinatedFailureListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

func TestServePreservesTheServingErrorOverCancellationTeardownFailure(t *testing.T) {
	gated := &gatedListBackend{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gated.release) }) }
	t.Cleanup(release)
	srv := newTestServer(t, gated)
	srv.shutdownTimeout = 100 * time.Millisecond

	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	wantErr := errors.New("injected serving failure")
	gate := &gatedServingError{err: wantErr, checked: make(chan struct{}), release: make(chan struct{})}
	ln := &coordinatedFailureListener{Listener: raw, closed: make(chan struct{}), err: gate}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()

	answered := make(chan struct{}, 1)
	go func() {
		defer func() { answered <- struct{}{} }()
		req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+remotewire.SessionsPath, nil)
		if err != nil {
			return
		}
		req.Header.Set(remotewire.AuthorizationHeader, bearer())
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the backend")
	}
	select {
	case <-gate.checked:
	case <-time.After(5 * time.Second):
		t.Fatal("the serving loop did not reach the listener failure")
	}

	cancel()
	select {
	case <-ln.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not start shutdown")
	}
	close(gate.release)

	select {
	case err := <-serveDone:
		if !errors.Is(err, wantErr) {
			t.Fatalf("Serve returned %v, want the injected serving failure %v", err, wantErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the teardown bound")
	}
	release()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the gated request did not finish")
	}
}

func TestServeDoesNotLogRawHandlerPanics(t *testing.T) {
	capture := &logCapture{}
	credential := "panic-credential-7b41e6"
	rawDetail := "panic-raw-storage-detail-9c2f"
	backend := &panickingBackend{value: errors.New(credential + ": " + rawDetail)}
	srv := newTestServer(t, backend, WithLogger(slog.New(capture)))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()

	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+remotewire.SessionsPath, nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	req.Header.Set(remotewire.AuthorizationHeader, bearer())
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the panicking handler returned a response")
	}

	logged := capture.String()
	for _, secret := range []string{credential, rawDetail} {
		if strings.Contains(logged, secret) {
			t.Fatalf("the service log carries raw panic text %q: %s", secret, logged)
		}
	}
	if !strings.Contains(logged, "remoteserve: handler panicked") {
		t.Fatalf("the panic was not classified in the service log: %q", logged)
	}

	cancel()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned %v after cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

func TestGeneralOptionsIsRefusedWithoutTheBearerToken(t *testing.T) {
	backend := &countingBackend{}
	srv := newTestServer(t, backend)
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx, raw, "", "") }()

	conn, err := net.DialTimeout("tcp", raw.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dialling the service: %v", err)
	}
	request := "OPTIONS * HTTP/1.1\r\nHost: " + raw.Addr().String() + "\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		conn.Close()
		t.Fatalf("writing the OPTIONS request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodOptions})
	if err != nil {
		conn.Close()
		t.Fatalf("reading the OPTIONS response: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	conn.Close()
	if readErr != nil {
		t.Fatalf("reading the OPTIONS body: %v", readErr)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("OPTIONS * returned status %d body %s, want 401", resp.StatusCode, body)
	}
	env := decodeEnvelope(t, body)
	if env.OK || env.Error == nil || env.Error.Code != remotewire.CodeUnauthorized {
		t.Fatalf("OPTIONS * returned envelope %s, want unauthorized", body)
	}
	if got := backend.Calls(); got != 0 {
		t.Fatalf("OPTIONS * made %d backend calls, want 0", got)
	}
	cancel()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned %v after cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

func TestNewRefusesAnUnusableConfiguration(t *testing.T) {
	var typedNil *sqlite.Service
	for _, tc := range []struct {
		name    string
		backend Backend
		token   string
	}{
		{"nil backend", nil, testBearerToken},
		{"typed nil backend", typedNil, testBearerToken},
		{"empty token", &countingBackend{}, ""},
		{"blank token", &countingBackend{}, "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := New(tc.backend, tc.token)
			if err == nil || srv != nil {
				t.Fatalf("New returned server %v and error %v, want a refusal", srv, err)
			}
		})
	}
}

// writeTestCertificate writes a self-signed certificate for 127.0.0.1
// and localhost.
func writeTestCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a test key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "remoteserve test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("creating a test certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshalling the test key: %v", err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("writing the test certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("writing the test key: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("the test certificate did not load into a root pool")
	}
	return certPath, keyPath, roots
}

func TestServePreparedUsesTheMaterialPreparedBeforeServing(t *testing.T) {
	srv := newTestServer(t, &countingBackend{})
	certPath, keyPath, roots := writeTestCertificate(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	cfg, err := PrepareServe(ln, certPath, keyPath)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("PrepareServe: %v", err)
	}
	if err := os.Remove(certPath); err != nil {
		t.Fatalf("removing the prepared certificate: %v", err)
	}
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("removing the prepared key: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ServePrepared(ctx, ln, cfg) }()
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		Timeout:   5 * time.Second,
	}
	status, body := doRequest(t, client, http.MethodGet, "https://"+ln.Addr().String()+"/v1/sessions", nil, bearer())
	env := decodeEnvelope(t, body)
	if status != http.StatusOK || !env.OK {
		t.Fatalf("HTTPS request returned status %d body %s, want a success", status, body)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServePrepared returned %v after cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServePrepared did not return after cancellation")
	}
}

func TestServePreparedRefusesAListenerItDidNotPrepare(t *testing.T) {
	t.Run("plaintext configuration is refused on a different listener", func(t *testing.T) {
		srv := newTestServer(t, &countingBackend{})
		prepared, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		t.Cleanup(func() { _ = prepared.Close() })
		cfg, err := PrepareServe(prepared, "", "")
		if err != nil {
			t.Fatalf("PrepareServe: %v", err)
		}
		other := newFakeListener(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 8443})
		err = srv.ServePrepared(context.Background(), other, cfg)
		if err == nil {
			t.Fatal("ServePrepared returned nil for a listener PrepareServe did not validate")
		}
		if !strings.Contains(err.Error(), "different listener") {
			t.Fatalf("ServePrepared error = %q, want a mismatched-listener refusal", err)
		}
		if got := other.accepts.Load(); got != 0 {
			t.Fatalf("the mismatched listener accepted %d connections before the refusal, want 0", got)
		}
		select {
		case <-other.closed:
		default:
			t.Fatal("ServePrepared did not close the refused listener")
		}
	})

	t.Run("TLS configuration is refused on a different listener", func(t *testing.T) {
		srv := newTestServer(t, &countingBackend{})
		certPath, keyPath, _ := writeTestCertificate(t)
		prepared, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		t.Cleanup(func() { _ = prepared.Close() })
		cfg, err := PrepareServe(prepared, certPath, keyPath)
		if err != nil {
			t.Fatalf("PrepareServe: %v", err)
		}
		other := newFakeListener(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8443})
		err = srv.ServePrepared(context.Background(), other, cfg)
		if err == nil {
			t.Fatal("ServePrepared returned nil for a listener PrepareServe did not validate")
		}
		if !strings.Contains(err.Error(), "different listener") {
			t.Fatalf("ServePrepared error = %q, want a mismatched-listener refusal", err)
		}
		if got := other.accepts.Load(); got != 0 {
			t.Fatalf("the mismatched listener accepted %d connections before the refusal, want 0", got)
		}
		select {
		case <-other.closed:
		default:
			t.Fatal("ServePrepared did not close the refused listener")
		}
	})
}

func TestPrepareServePermitsNonLoopbackPlaintext(t *testing.T) {
	srv := newTestServer(t, &countingBackend{})
	ln := newFakeListener(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 8443})
	cfg, err := PrepareServe(ln, "", "")
	if err != nil {
		t.Fatalf("PrepareServe: %v", err)
	}
	if cfg == nil {
		t.Fatal("PrepareServe returned no configuration")
	}
	err = srv.ServePrepared(context.Background(), ln, cfg)
	if err == nil {
		t.Fatal("ServePrepared returned nil, want the listener failure")
	}
	if strings.Contains(err.Error(), "loopback") {
		t.Fatalf("ServePrepared error = %q, want the listener failure, not a transport policy failure", err)
	}
	if got := ln.accepts.Load(); got == 0 {
		t.Fatal("ServePrepared did not reach Accept on the prepared non-loopback plaintext listener")
	}
	select {
	case <-ln.closed:
	default:
		t.Fatal("ServePrepared did not close the failed listener")
	}
}

func TestTheServiceServesTLSWhenConfigured(t *testing.T) {
	t.Run("plaintext fails and HTTPS succeeds", func(t *testing.T) {
		backend := &countingBackend{}
		srv := newTestServer(t, backend)
		certPath, keyPath, roots := writeTestCertificate(t)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- srv.Serve(ctx, ln, certPath, keyPath) }()
		addr := ln.Addr().String()

		tlsClient := &http.Client{
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
			Timeout:   5 * time.Second,
		}
		status, body := doRequest(t, tlsClient, http.MethodGet, "https://"+addr+"/v1/sessions", nil, bearer())
		env := decodeEnvelope(t, body)
		if status != http.StatusOK || !env.OK {
			t.Fatalf("HTTPS request returned status %d body %s, want a success", status, body)
		}

		plainReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/sessions", nil)
		if err != nil {
			t.Fatalf("building the plaintext request: %v", err)
		}
		plainReq.Header.Set(remotewire.AuthorizationHeader, bearer())
		plainClient := &http.Client{Timeout: 5 * time.Second}
		resp, err := plainClient.Do(plainReq)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil && (resp.StatusCode == http.StatusOK || strings.Contains(string(body), `"ok":true`)) {
				t.Fatalf("plaintext request to a TLS service succeeded: %s", body)
			}
		}

		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("Serve returned %v after cancellation, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve did not return after cancellation")
		}
	})

	t.Run("failed TLS startup closes the listener", func(t *testing.T) {
		srv := newTestServer(t, &countingBackend{})
		certPath, keyPath, _ := writeTestCertificate(t)
		badCert := filepath.Join(t.TempDir(), "bad.pem")
		if err := os.WriteFile(badCert, []byte("not a certificate"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name      string
			cert, key string
		}{
			{"malformed certificate", badCert, keyPath},
			{"missing file", filepath.Join(t.TempDir(), "missing.pem"), keyPath},
			{"partial pair with cert only", certPath, ""},
			{"partial pair with key only", "", keyPath},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("listening: %v", err)
				}
				ln := &closeNotifyListener{Listener: raw, closed: make(chan struct{})}
				err = srv.Serve(context.Background(), ln, tc.cert, tc.key)
				if err == nil {
					t.Fatal("Serve returned nil, want a startup failure")
				}
				select {
				case <-ln.closed:
				default:
					t.Fatal("Serve did not close the listener on startup failure")
				}
			})
		}
	})
}

func TestTheServicePermitsPlaintextOnAnyListener(t *testing.T) {
	srv := newTestServer(t, &countingBackend{})

	t.Run("non-loopback plaintext reaches the listener", func(t *testing.T) {
		ln := newFakeListener(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 8443})
		err := srv.Serve(context.Background(), ln, "", "")
		if err == nil {
			t.Fatal("Serve returned nil, want the listener failure")
		}
		if strings.Contains(err.Error(), "loopback") {
			t.Fatalf("Serve error = %q, want the listener failure, not a transport policy failure", err)
		}
		if got := ln.accepts.Load(); got == 0 {
			t.Fatal("Serve did not reach Accept on the non-loopback plaintext listener")
		}
		select {
		case <-ln.closed:
		default:
			t.Fatal("Serve did not close the failed listener")
		}
	})

	t.Run("loopback plaintext is permitted", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listening: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- srv.Serve(ctx, ln, "", "") }()
		client := &http.Client{Timeout: 5 * time.Second}
		status, body := doRequest(t, client, http.MethodGet, "http://"+ln.Addr().String()+"/v1/sessions", nil, bearer())
		env := decodeEnvelope(t, body)
		if status != http.StatusOK || !env.OK {
			t.Fatalf("loopback HTTP returned status %d body %s, want a success", status, body)
		}
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("Serve returned %v after cancellation, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve did not return after cancellation")
		}
	})
}

func TestServeAcceptsANonComparableListenerValue(t *testing.T) {
	srv := newTestServer(t, &countingBackend{})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	ln := taggedListener{Listener: raw, Tags: []string{"tag"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()

	client := &http.Client{Timeout: 5 * time.Second}
	status, body := doRequest(t, client, http.MethodGet, "http://"+ln.Addr().String()+"/v1/sessions", nil, bearer())
	env := decodeEnvelope(t, body)
	if status != http.StatusOK || !env.OK {
		t.Fatalf("loopback HTTP returned status %d body %s, want a success", status, body)
	}

	cancel()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned %v after cancellation, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

// gatedAppendBackend commits a batch and then blocks until release.
type gatedAppendBackend struct {
	Backend
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *gatedAppendBackend) AppendBatch(ctx context.Context, id, token, batchID string, firstSeq int64, lines [][]byte) (int64, error) {
	next, err := b.Backend.AppendBatch(ctx, id, token, batchID, firstSeq, lines)
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return next, err
}

func TestTheServiceDrainsInFlightRequestsOnCancel(t *testing.T) {
	service := newSQLiteService(t)
	gated := &gatedAppendBackend{Backend: service, entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gated.release) }) }
	t.Cleanup(release)
	srv := newTestServer(t, gated)
	handlerServer := httptest.NewServer(srv.Handler())
	t.Cleanup(handlerServer.Close)
	client := &http.Client{Timeout: 5 * time.Second}

	var grant remotewire.LeaseGrant
	callOK(t, client, http.MethodPost, handlerServer.URL+remotewire.SessionsPath, remotewire.CreateRequest{
		LeaseFields: remotewire.LeaseFields{OwnerID: "owner", PID: 1, Host: "host", TTLMS: 60_000},
		Header:      headerLine(t, "s1"),
	}, &grant)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	ln := &closeNotifyListener{Listener: rawLn, closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()
	baseURL := "http://" + ln.Addr().String()

	appendBody, err := json.Marshal(remotewire.AppendRequest{
		Token:    grant.Token,
		BatchID:  "batch-1",
		FirstSeq: 2,
		Records:  [][]byte{namedLine(t, 2, "demo")},
	})
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		status int
		body   []byte
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, baseURL+remotewire.SessionPath("s1", remotewire.AppendSuffix), bytes.NewReader(appendBody))
		if err != nil {
			answered <- answer{err: err}
			return
		}
		req.Header.Set(remotewire.AuthorizationHeader, bearer())
		resp, err := client.Do(req)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		answered <- answer{status: resp.StatusCode, body: body, err: readErr}
	}()

	select {
	case <-gated.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the append never reached the backend")
	}
	cancel()
	select {
	case <-ln.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not start shutdown")
	}
	select {
	case err := <-serveDone:
		t.Fatalf("Serve returned %v while a request was still in flight, want a drain", err)
	default:
	}
	release()
	got := <-answered
	if got.err != nil {
		t.Fatalf("the in-flight request failed during drain: %v", got.err)
	}
	if got.status != http.StatusOK {
		t.Fatalf("the in-flight request returned status %d body %s, want 200", got.status, got.body)
	}
	env := decodeEnvelope(t, got.body)
	if !env.OK {
		t.Fatalf("the in-flight request returned failure envelope %s", got.body)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned %v after the drain completed, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the drain completed")
	}
	records, err := service.ReadRecordsFrom(context.Background(), "s1", 1)
	if err != nil {
		t.Fatalf("reading the committed records: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("the committed session has %d records, want 2", len(records))
	}

	t.Run("force closes after the teardown bound", func(t *testing.T) {
		service := newSQLiteService(t)
		gated := &gatedAppendBackend{Backend: service, entered: make(chan struct{}), release: make(chan struct{})}
		var once sync.Once
		release := func() { once.Do(func() { close(gated.release) }) }
		t.Cleanup(release)
		srv := newTestServer(t, gated)
		srv.shutdownTimeout = 50 * time.Millisecond
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		client := &http.Client{Timeout: 5 * time.Second}
		var grant remotewire.LeaseGrant
		callOK(t, client, http.MethodPost, ts.URL+remotewire.SessionsPath, remotewire.CreateRequest{
			LeaseFields: remotewire.LeaseFields{OwnerID: "owner", PID: 1, Host: "host", TTLMS: 60_000},
			Header:      headerLine(t, "s1"),
		}, &grant)
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ln := &closeNotifyListener{Listener: rawLn, closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ctx, ln, "", "") }()
		appendBody, err := json.Marshal(remotewire.AppendRequest{
			Token:    grant.Token,
			BatchID:  "batch-1",
			FirstSeq: 2,
			Records:  [][]byte{namedLine(t, 2, "demo")},
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			req, err := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+remotewire.SessionPath("s1", remotewire.AppendSuffix), bytes.NewReader(appendBody))
			if err != nil {
				return
			}
			req.Header.Set(remotewire.AuthorizationHeader, bearer())
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
		select {
		case <-gated.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the append never reached the backend")
		}
		cancel()
		select {
		case err := <-serveDone:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Serve returned %v after the teardown bound, want the drain deadline", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Serve did not force-close after the teardown bound")
		}
	})
}
