package remote_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

const (
	testSecret  = "remote-workspace-secret-sentinel-0123456789"
	wrongSecret = "wrong-secret-sentinel-9876543210"
)

func readApprovedBody(r *http.Request) ([]byte, error) {
	if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.Got100Continue != nil {
		trace.Got100Continue()
	}
	return io.ReadAll(r.Body)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func lookupEnv(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func response(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        make(http.Header),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func infoJSON(root string) []byte {
	data, _ := json.Marshal(protocol.InfoResponse{Version: protocol.Version, Root: root, Tools: []string{"read"}})
	return data
}

func dialerFor(lookup func(string) (string, bool)) *remote.Dialer {
	d := remote.NewDialer()
	d.LookupEnv = lookup
	return d
}

const requireContainmentEnv = "POO_REQUIRE_CONTAINMENT"

// skipOrFailContainment reports an unavailable containment backend. A
// provisioned lane sets requireContainmentEnv to require the real host cases;
// local development gets a visible skip.
func skipOrFailContainment(t *testing.T, err error) {
	t.Helper()
	if os.Getenv(requireContainmentEnv) != "" {
		t.Fatalf("containment is required by %s but unavailable: %v", requireContainmentEnv, err)
	}
	t.Skipf("skip: host containment is unavailable on this host: %v", err)
}

// startupListen returns a listen address valid on goos. Windows has no Unix
// socket path form, so startup checks there use a loopback TCP address
// instead of a drive-qualified unix path.
func startupListen(goos, unixSocketPath string) string {
	if goos == "windows" {
		return "tcp://127.0.0.1:0"
	}
	return (&url.URL{Scheme: "unix", Path: unixSocketPath}).String()
}

func startUnixHost(t *testing.T, root, credentialName, credential string) *host.Host {
	t.Helper()
	return startHostAtListen(t, startupListen(runtime.GOOS, filepath.Join(t.TempDir(), "ws.sock")), root, credentialName, credential)
}

func startUnixHostAt(t *testing.T, socketPath, root, credentialName, credential string) *host.Host {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket paths are unavailable on Windows")
	}
	return startHostAtListen(t, startupListen(runtime.GOOS, socketPath), root, credentialName, credential)
}

func startHostAtListen(t *testing.T, listen, root, credentialName, credential string) *host.Host {
	t.Helper()
	h, err := host.New(host.Config{
		Listen:        listen,
		Root:          root,
		CredentialEnv: credentialName,
		LookupEnv: func(name string) (string, bool) {
			if name == credentialName {
				return credential, true
			}
			return "", false
		},
	})
	if err != nil {
		if errors.Is(err, host.ErrContainmentUnavailable) {
			skipOrFailContainment(t, err)
		}
		t.Fatalf("host.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Serve did not stop")
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = h.Close(closeCtx)
	})
	return h
}

// TestStartupListenAddressAvoidsWindowsDrivePath simulates Windows-format
// input on any host: a drive-qualified temp path must not be turned into an
// unix address that fails before the host can refuse containment.
func TestStartupListenAddressAvoidsWindowsDrivePath(t *testing.T) {
	const windowsPath = `C:\Users\runner\AppData\Local\Temp\ws.sock`
	windowsListen := startupListen("windows", windowsPath)
	addr, err := protocol.ParseAddress(windowsListen)
	if err != nil {
		t.Fatalf("windows listen address %q: %v", windowsListen, err)
	}
	if addr.Scheme != "tcp" || addr.Target != "127.0.0.1:0" {
		t.Fatalf("windows listen address = %+v, want loopback tcp", addr)
	}
	linuxListen := startupListen("linux", "/tmp/ws.sock")
	addr, err = protocol.ParseAddress(linuxListen)
	if err != nil || addr.Scheme != "unix" || addr.Target != "/tmp/ws.sock" {
		t.Fatalf("linux listen address %q = %+v (%v)", linuxListen, addr, err)
	}
}

const remoteContainmentRequirementHelperEnv = "POO_TEST_REMOTE_CONTAINMENT_REQUIREMENT_HELPER"

// TestRemoteContainmentRequirementHelper covers the provisioned-lane
// requirement: with the requirement variable set, an unavailable containment
// backend fails the helper; with it unset, the helper reports a visible skip.
func TestRemoteContainmentRequirementHelper(t *testing.T) {
	if os.Getenv(remoteContainmentRequirementHelperEnv) == "1" {
		skipOrFailContainment(t, host.ErrContainmentUnavailable)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	run := func(t *testing.T, required bool) (string, error) {
		t.Helper()
		env := make([]string, 0, len(os.Environ())+2)
		for _, entry := range os.Environ() {
			name, _, ok := strings.Cut(entry, "=")
			if ok && (name == remoteContainmentRequirementHelperEnv || name == requireContainmentEnv) {
				continue
			}
			env = append(env, entry)
		}
		env = append(env, remoteContainmentRequirementHelperEnv+"=1")
		if required {
			env = append(env, requireContainmentEnv+"=1")
		}
		cmd := exec.Command(exe, "-test.run=^TestRemoteContainmentRequirementHelper$", "-test.v")
		cmd.Env = env
		output, runErr := cmd.CombinedOutput()
		return string(output), runErr
	}
	t.Run("required fails", func(t *testing.T) {
		output, runErr := run(t, true)
		if runErr == nil {
			t.Fatalf("helper skipped instead of failing when %s is set: %s", requireContainmentEnv, output)
		}
		if !strings.Contains(output, "containment is required") {
			t.Fatalf("failure did not name the containment requirement: %s", output)
		}
	})
	t.Run("unset skips visibly", func(t *testing.T) {
		output, runErr := run(t, false)
		if runErr != nil {
			t.Fatalf("helper failed instead of skipping when %s is unset: %s", requireContainmentEnv, output)
		}
		if !strings.Contains(output, "SKIP") || !strings.Contains(output, "host containment is unavailable") {
			t.Fatalf("helper did not report a visible skip: %s", output)
		}
	})
}

func fakeServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return "tcp://" + srv.Listener.Addr().String()
}

type cookieLog struct {
	mu      sync.Mutex
	headers []string
}

func (l *cookieLog) record(header string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.headers = append(l.headers, header)
}

func (l *cookieLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.headers...)
}

func startUnixCookieServer(t *testing.T, socketPath, root, cookieValue string, log *cookieLog) {
	t.Helper()
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listening on unix socket: %v", err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.record(r.Header.Get("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: "binding", Value: cookieValue, Path: "/"})
		w.Header().Set("Content-Type", protocol.ContentTypeJSON)
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case protocol.RouteInfo:
			_, _ = w.Write(infoJSON(root))
		case protocol.RouteCall:
			answer, err := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: cookieValue}}, protocol.MaxResponseBytes)
			if err != nil {
				t.Errorf("encode call response: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(answer)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := &http.Server{Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = server.Close()
		<-done
	})
}

func TestRemoteWorkspaceUnreachableNamesWorkspace(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "missing.sock")
	closedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedListener.Addr().String()
	closedListener.Close()
	for _, addr := range []string{"unix://" + socket, "tcp://" + closedAddr} {
		target := core.WorkspaceTarget{Name: "orphan", Address: addr, CredentialEnv: "WS_TOKEN"}
		_, err := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret})).Dial(context.Background(), target)
		if err == nil {
			t.Fatalf("Dial(%s) succeeded", addr)
		}
		if !strings.Contains(err.Error(), "orphan") {
			t.Errorf("error %q does not name the workspace", err)
		}
		if !errors.Is(err, remote.ErrUnreachable) {
			t.Errorf("error %v is not ErrUnreachable", err)
		}
		for _, leaked := range []string{testSecret, socket, closedAddr, "unix://", "tcp://"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("error %q leaks %q", err, leaked)
			}
		}
	}
	t.Run("session calls fail naming the workspace", func(t *testing.T) {
		local := t.TempDir()
		writeTestFile(t, filepath.Join(local, "marker"), "LOCAL-POISON-SENTINEL")
		for _, addr := range []string{"unix://" + socket, "tcp://" + closedAddr} {
			ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
				"orphan": {Address: addr, CredentialEnv: "WS_TOKEN"},
			}}
			tr := integrationTransport(integrationTurns(
				integrationCall("c1", "read", map[string]any{"workspace": "orphan", "path": "marker"}),
				integrationCall("c2", "bash", map[string]any{"workspace": "orphan", "command": "cat marker"}),
			)...)
			sink := pootest.NewSink()
			d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
			s := startIntegrationSession(t, integrationOptions(t, tr, sink, local, ws, d.Dial))
			runIntegrationSession(t, s, "unreachable")
			for _, tool := range []string{"read", "bash"} {
				got := integrationResults(sink, tool)
				if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, `remote workspace "orphan"`) || !strings.Contains(got[0].Text, "unreachable") {
					t.Fatalf("%s result = %+v, want a workspace-named unreachable error", tool, got)
				}
				if strings.Contains(got[0].Text, "LOCAL-POISON-SENTINEL") {
					t.Errorf("%s result exposes the local tree: %s", tool, got[0].Text)
				}
			}
			if got := readTestFile(t, filepath.Join(local, "marker")); got != "LOCAL-POISON-SENTINEL" {
				t.Errorf("local tree changed: %q", got)
			}
		}
	})
}

func TestRemoteWorkspaceAuthFailureNamesWorkspace(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	h := startUnixHost(t, root, "HOST_WS_TOKEN", testSecret)
	target := core.WorkspaceTarget{
		Name:          "devbox",
		Address:       h.Addr(),
		CredentialEnv: "CLIENT_WS_TOKEN",
		Path:          "sub",
	}
	_, err := dialerFor(lookupEnv(map[string]string{"CLIENT_WS_TOKEN": wrongSecret})).Dial(context.Background(), target)
	if err == nil {
		t.Fatal("Dial with wrong credential succeeded")
	}
	if !strings.Contains(err.Error(), "devbox") || !errors.Is(err, remote.ErrAuthentication) {
		t.Fatalf("error = %v, want workspace-named authentication refusal", err)
	}
	for _, leaked := range []string{testSecret, wrongSecret, h.Addr()} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("error %q leaks %q", err, leaked)
		}
	}
	client, err := dialerFor(lookupEnv(map[string]string{"CLIENT_WS_TOKEN": testSecret})).Dial(context.Background(), target)
	if err != nil {
		t.Fatalf("Dial with right credential: %v", err)
	}
	defer client.Close()
	wantRoot, _ := filepath.EvalSymlinks(sub)
	if got := client.Info(); got.Root != wantRoot || !slices.Equal(got.Tools, []string{"bash", "codegraph", "edit", "grep", "patch", "read", "write"}) {
		t.Fatalf("Info = %+v, want root %q and the standard file tools", got, wantRoot)
	}
	t.Run("session calls fail naming the workspace", func(t *testing.T) {
		writeTestFile(t, filepath.Join(sub, "inside.txt"), "HOST-ROOT-CONTENT-SENTINEL")
		local := t.TempDir()
		writeTestFile(t, filepath.Join(local, "inside.txt"), "LOCAL-POISON-SENTINEL")
		ws := &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
			"devbox": {Address: h.Addr(), CredentialEnv: "CLIENT_WS_TOKEN", Path: "sub"},
		}}
		tr := integrationTransport(integrationTurns(
			integrationCall("c1", "read", map[string]any{"workspace": "devbox", "path": "inside.txt"}),
		)...)
		sink := pootest.NewSink()
		d := dialerFor(lookupEnv(map[string]string{"CLIENT_WS_TOKEN": wrongSecret}))
		s := startIntegrationSession(t, integrationOptions(t, tr, sink, local, ws, d.Dial))
		runIntegrationSession(t, s, "wrong credential")
		got := integrationResults(sink, "read")
		if len(got) != 1 || !got[0].IsError || !strings.Contains(got[0].Text, `remote workspace "devbox"`) || !strings.Contains(got[0].Text, "authentication required") {
			t.Fatalf("read result = %+v, want a workspace-named authentication refusal", got)
		}
		for _, bad := range []string{testSecret, wrongSecret, h.Addr(), "HOST-ROOT-CONTENT-SENTINEL", "LOCAL-POISON-SENTINEL"} {
			if strings.Contains(got[0].Text, bad) {
				t.Errorf("result %q leaks %q", got[0].Text, bad)
			}
		}
		for _, rec := range sink.Records() {
			data, _ := json.Marshal(rec)
			for _, bad := range []string{testSecret, wrongSecret, h.Addr(), "HOST-ROOT-CONTENT-SENTINEL", "LOCAL-POISON-SENTINEL"} {
				if strings.Contains(string(data), bad) {
					t.Errorf("record %s leaks %q", rec.Meta().Record, bad)
				}
			}
		}
	})
}

func TestRemoteWorkspaceDialRoundTripsEscapedUnixSocketPath(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "w#%.sock")
	root := t.TempDir()
	h := startUnixHostAt(t, socketPath, root, "HOST_WS_TOKEN", testSecret)
	parsed, err := protocol.ParseAddress(h.Addr())
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", h.Addr(), err)
	}
	if parsed.Scheme != "unix" || parsed.Target != socketPath {
		t.Fatalf("Host.Addr() = %q parses to %+v, want socket %q", h.Addr(), parsed, socketPath)
	}
	target := core.WorkspaceTarget{Name: "escaped", Address: h.Addr(), CredentialEnv: "WS_TOKEN"}
	client, err := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret})).Dial(context.Background(), target)
	if err != nil {
		t.Fatalf("Dial escaped socket: %v", err)
	}
	defer client.Close()
	wantRoot, _ := filepath.EvalSymlinks(root)
	if got := client.Info(); got.Root != wantRoot {
		t.Fatalf("Info root = %q, want %q", got.Root, wantRoot)
	}
}

func TestRemoteWorkspaceCookieJarStaysPerBinding(t *testing.T) {
	dir := t.TempDir()
	socketA := filepath.Join(dir, "cookie-a.sock")
	socketB := filepath.Join(dir, "cookie-b.sock")
	logA := &cookieLog{}
	logB := &cookieLog{}
	startUnixCookieServer(t, socketA, "/root-a", "a-cookie", logA)
	startUnixCookieServer(t, socketB, "/root-b", "b-cookie", logB)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse("http://workspace/")
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(origin, []*http.Cookie{{Name: "existing", Value: "preloaded-cookie", Path: "/"}})

	d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
	d.Client = &http.Client{Jar: jar}
	dial := func(name, socketPath, root string) {
		t.Helper()
		client, err := d.Dial(context.Background(), core.WorkspaceTarget{
			Name:          name,
			Address:       "unix://" + socketPath,
			CredentialEnv: "WS_TOKEN",
		})
		if err != nil {
			t.Fatalf("Dial %s: %v", name, err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if _, err := client.Call(context.Background(), core.WorkspaceRequest{Workspace: name, Root: root, Tool: "read"}); err != nil {
			t.Fatalf("Call %s: %v", name, err)
		}
	}
	dial("cooka", socketA, "/root-a")
	dial("cookb", socketB, "/root-b")

	for _, tc := range []struct {
		name string
		log  *cookieLog
	}{
		{"binding A", logA},
		{"binding B", logB},
	} {
		headers := tc.log.snapshot()
		if len(headers) != 2 {
			t.Fatalf("%s requests = %d, want handshake and call", tc.name, len(headers))
		}
		for _, header := range headers {
			if header != "" {
				t.Errorf("%s received Cookie %q", tc.name, header)
			}
		}
	}
	stored := jar.Cookies(origin)
	if len(stored) != 1 || stored[0].Name != "existing" || stored[0].Value != "preloaded-cookie" {
		t.Fatalf("supplied jar after calls = %+v, want only the preloaded cookie", stored)
	}
}

func TestRemoteWorkspaceHandshakeRefusalPath(t *testing.T) {
	t.Run("missing credential env", func(t *testing.T) {
		var requests atomic.Int32
		d := dialerFor(lookupEnv(map[string]string{}))
		remote.SetTestTransport(d, roundTripFunc(func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return response(200, infoJSON("/r")), nil
		}))
		target := core.WorkspaceTarget{Name: "nokey", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"}
		_, err := d.Dial(context.Background(), target)
		if err == nil || !strings.Contains(err.Error(), "nokey") || !strings.Contains(err.Error(), "WS_TOKEN") {
			t.Fatalf("error = %v, want workspace and env var name", err)
		}
		if requests.Load() != 0 {
			t.Fatalf("dial sent %d requests without a credential", requests.Load())
		}
	})
	t.Run("already cancelled", func(t *testing.T) {
		var requests atomic.Int32
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return response(200, infoJSON("/r")), nil
		}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		target := core.WorkspaceTarget{Name: "nokey", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"}
		_, err := d.Dial(ctx, target)
		if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "nokey") {
			t.Fatalf("error = %v, want workspace-named cancellation", err)
		}
		if requests.Load() != 0 {
			t.Fatalf("cancelled dial sent %d requests", requests.Load())
		}
	})
	t.Run("cancelled during startup", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		var requests atomic.Int32
		addr := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		target := core.WorkspaceTarget{Name: "slowbox", Address: addr, CredentialEnv: "WS_TOKEN"}
		result := make(chan error, 1)
		go func() {
			_, err := d.Dial(ctx, target)
			result <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("handshake never reached the host")
		}
		cancel()
		select {
		case err := <-result:
			if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "slowbox") {
				t.Fatalf("error = %v, want workspace-named cancellation", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled handshake did not return")
		}
		if requests.Load() != 1 {
			t.Fatalf("requests = %d, want one handshake attempt", requests.Load())
		}
	})
}

func TestTransportRejectsRedirectProxyOversizeTrailing(t *testing.T) {
	t.Run("redirect", func(t *testing.T) {
		var redirected atomic.Int32
		addr := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/other" {
				redirected.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/v1/other", http.StatusFound)
		})
		target := core.WorkspaceTarget{Name: "redir", Address: addr, CredentialEnv: "WS_TOKEN"}
		_, err := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret})).Dial(context.Background(), target)
		if err == nil || !errors.Is(err, remote.ErrProtocol) || !strings.Contains(err.Error(), "redir") {
			t.Fatalf("error = %v, want workspace-named protocol refusal", err)
		}
		if redirected.Load() != 0 {
			t.Fatalf("redirect was followed %d times", redirected.Load())
		}
	})
	t.Run("proxy", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer proxy.Close()
		t.Setenv("HTTP_PROXY", proxy.URL)
		t.Setenv("HTTPS_PROXY", proxy.URL)
		t.Setenv("ALL_PROXY", proxy.URL)
		t.Setenv("NO_PROXY", "")
		h := startUnixHost(t, t.TempDir(), "HOST_WS_TOKEN", testSecret)
		target := core.WorkspaceTarget{Name: "unixbox", Address: h.Addr(), CredentialEnv: "WS_TOKEN"}
		client, err := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret})).Dial(context.Background(), target)
		if err != nil {
			t.Fatalf("Dial with proxy env set: %v", err)
		}
		defer client.Close()
		if proxyHits.Load() != 0 {
			t.Fatalf("client used the environment proxy %d times", proxyHits.Load())
		}
	})
	t.Run("supplied transport keeps dedicated routing", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer proxy.Close()
		t.Setenv("HTTP_PROXY", proxy.URL)
		t.Setenv("HTTPS_PROXY", proxy.URL)
		t.Setenv("ALL_PROXY", proxy.URL)
		t.Setenv("NO_PROXY", "")
		h := startUnixHost(t, t.TempDir(), "HOST_WS_TOKEN", testSecret)
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		d.Client = &http.Client{Transport: http.DefaultTransport}
		target := core.WorkspaceTarget{Name: "unixoverride", Address: h.Addr(), CredentialEnv: "WS_TOKEN"}
		client, err := d.Dial(context.Background(), target)
		if err != nil {
			t.Fatalf("Dial with a supplied transport and proxy env: %v", err)
		}
		defer client.Close()
		if proxyHits.Load() != 0 {
			t.Fatalf("client used the environment proxy %d times", proxyHits.Load())
		}
	})
	bad := []struct {
		name   string
		status int
		header map[string]string
		body   string
		want   error
	}{
		{"malformed", 200, nil, `{not json`, remote.ErrProtocol},
		{"trailing", 200, nil, string(infoJSON("/r")) + `{"version":1}`, remote.ErrProtocol},
		{"unknown field", 200, nil, `{"version":1,"root":"/r","tools":[],"extra":true}`, remote.ErrProtocol},
		{"wrong version", 200, nil, `{"version":2,"root":"/r","tools":[]}`, remote.ErrProtocol},
		{"empty root", 200, nil, `{"version":1,"root":"relative","tools":[]}`, remote.ErrProtocol},
		{"oversize", 200, map[string]string{"Content-Length": strconv.Itoa(protocol.MaxResponseBytes + 1)}, ``, remote.ErrTooLarge},
		{"error body not json", 400, nil, `not json`, remote.ErrProtocol},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			addr := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				for name, value := range tc.header {
					w.Header().Set(name, value)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			target := core.WorkspaceTarget{Name: "badbox", Address: addr, CredentialEnv: "WS_TOKEN"}
			_, err := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret})).Dial(context.Background(), target)
			if err == nil || !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "badbox") {
				t.Fatalf("error = %v, want workspace-named %v", err, tc.want)
			}
			if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), addr) {
				t.Fatalf("error %q leaks secret or address", err)
			}
		})
	}
}

func TestDroppedResponseAfterMutationNotRetried(t *testing.T) {
	var mutations atomic.Int32
	var infoHits atomic.Int32
	addr := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.RouteInfo:
			infoHits.Add(1)
			w.Header().Set("Content-Type", protocol.ContentTypeJSON)
			_, _ = w.Write(infoJSON("/r"))
		case protocol.RouteCall:
			mutations.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	client, err := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret})).Dial(context.Background(), core.WorkspaceTarget{Name: "dropbox", Address: addr, CredentialEnv: "WS_TOKEN"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	_, err = client.Call(context.Background(), core.WorkspaceRequest{
		Workspace: "dropbox",
		Root:      "/r",
		Tool:      "write",
		Arguments: json.RawMessage(`{"path":"a.txt","content":"x"}`),
		Settings:  core.ToolSettings{},
	})
	if err == nil {
		t.Fatal("Call succeeded after the response was dropped")
	}
	if !strings.Contains(err.Error(), "dropbox") {
		t.Errorf("error %q does not name the workspace", err)
	}
	if mutations.Load() != 1 {
		t.Fatalf("mutations = %d, want exactly one attempt", mutations.Load())
	}
	if infoHits.Load() != 1 {
		t.Fatalf("info hits = %d, want one handshake", infoHits.Load())
	}
	if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), addr) {
		t.Fatalf("error %q leaks secret or address", err)
	}
}

func TestCredentialTravelsOnlyInAuthChannel(t *testing.T) {
	var seenAuth []string
	seenURLs := make([]string, 0, 2)
	seenBodies := make([][]byte, 0, 2)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, err := readApprovedBody(r)
		if err != nil {
			return nil, err
		}
		seenAuth = append(seenAuth, r.Header.Get(protocol.HeaderAuthorization))
		seenURLs = append(seenURLs, r.URL.String())
		seenBodies = append(seenBodies, body)
		switch r.URL.Path {
		case protocol.RouteInfo:
			return response(200, infoJSON("/remote/root")), nil
		case protocol.RouteCall:
			var call protocol.CallRequest
			if err := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &call); err != nil {
				t.Errorf("decoding call body: %v", err)
			}
			if r.GetBody != nil {
				t.Errorf("call request has a replayable body")
			}
			answer, _ := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: "ok"}}, protocol.MaxResponseBytes)
			return response(200, answer), nil
		default:
			return response(404, []byte(`{"message":"no"}`)), nil
		}
	})
	d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
	remote.SetTestTransport(d, transport)
	target := core.WorkspaceTarget{Name: "credbox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN", Path: "sub"}
	client, err := d.Dial(context.Background(), target)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	if got := client.Info(); strings.Contains(got.Root, testSecret) {
		t.Fatalf("Info leaked credential")
	}
	result, err := client.Call(context.Background(), core.WorkspaceRequest{Workspace: "credbox", Root: "/remote/root", Tool: "read", Arguments: json.RawMessage(`{"path":"a"}`)})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if result.Text != "ok" {
		t.Fatalf("result = %+v", result)
	}
	if len(seenAuth) != 2 || len(seenURLs) != 2 || len(seenBodies) != 2 {
		t.Fatalf("captured %d requests", len(seenAuth))
	}
	for i := range seenAuth {
		if seenAuth[i] != protocol.AuthorizationHeader(testSecret) {
			t.Errorf("request %d Authorization = %q", i, seenAuth[i])
		}
		if strings.Contains(seenURLs[i], testSecret) || strings.Contains(seenURLs[i], "?") || strings.Contains(seenURLs[i], "#") {
			t.Errorf("request %d URL leaked or carried query: %q", i, seenURLs[i])
		}
		if bytes.Contains(seenBodies[i], []byte(testSecret)) {
			t.Errorf("request %d body carries the credential", i)
		}
	}
}

func TestCredentialEchoRedacted(t *testing.T) {
	t.Run("handshake error", func(t *testing.T) {
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := json.Marshal(protocol.ErrorResponse{Message: "echo " + testSecret + " at " + r.URL.String()})
			return response(400, body), nil
		}))
		target := core.WorkspaceTarget{Name: "echobox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"}
		_, err := d.Dial(context.Background(), target)
		if err == nil || !strings.Contains(err.Error(), "echobox") {
			t.Fatalf("error = %v", err)
		}
		if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), "tcp://") {
			t.Fatalf("error %q not sanitized", err)
		}
	})
	t.Run("authentication error", func(t *testing.T) {
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := json.Marshal(protocol.ErrorResponse{Message: "bad token " + testSecret})
			return response(401, body), nil
		}))
		target := core.WorkspaceTarget{Name: "echobox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"}
		_, err := d.Dial(context.Background(), target)
		if err == nil || !errors.Is(err, remote.ErrAuthentication) || strings.Contains(err.Error(), testSecret) {
			t.Fatalf("error = %v, want sanitized auth failure", err)
		}
	})
}

func TestPeerErrorMessagesMappedToBoundedRefusals(t *testing.T) {
	request := core.WorkspaceRequest{Workspace: "ws", Root: "/root", Tool: "read"}
	newCallClient := func(t *testing.T, status int, body []byte) core.WorkspaceClient {
		t.Helper()
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == protocol.RouteInfo {
				return response(200, infoJSON("/root")), nil
			}
			return response(status, body), nil
		}))
		client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "mapbox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	dump := "request dump Authorization: Bearer " + testSecret + " url http://127.0.0.1:9/v1/call\x07 {\"body\":\"dump\"}"

	t.Run("unknown dump falls back to bounded status", func(t *testing.T) {
		body, err := json.Marshal(protocol.ErrorResponse{Message: dump})
		if err != nil {
			t.Fatal(err)
		}
		client := newCallClient(t, http.StatusBadRequest, body)
		_, err = client.Call(context.Background(), request)
		if err == nil {
			t.Fatal("Call succeeded")
		}
		var responseErr *remote.ResponseError
		if !errors.As(err, &responseErr) || responseErr.Status != http.StatusBadRequest {
			t.Fatalf("error = %v, want ResponseError 400", err)
		}
		if !strings.Contains(err.Error(), "mapbox") || !strings.Contains(err.Error(), "status 400") {
			t.Fatalf("error = %q, want workspace and bounded status fallback", err)
		}
		for _, leaked := range []string{testSecret, "request dump", "Authorization", "http://", "127.0.0.1", "dump", "\x07"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("error %q copies %q", err, leaked)
			}
		}
		if len(err.Error()) > 200 {
			t.Fatalf("error length = %d, want bounded message", len(err.Error()))
		}
	})
	t.Run("recognized static refusal preserved", func(t *testing.T) {
		client := newCallClient(t, http.StatusBadRequest, []byte(`{"message":"workspace host: invalid request body"}`))
		_, err := client.Call(context.Background(), request)
		var responseErr *remote.ResponseError
		if !errors.As(err, &responseErr) || responseErr.Status != http.StatusBadRequest {
			t.Fatalf("error = %v, want ResponseError 400", err)
		}
		if responseErr.Message != "workspace host: invalid request body" {
			t.Fatalf("message = %q", responseErr.Message)
		}
	})
	t.Run("recognized unsupported tool preserves workspace and tool", func(t *testing.T) {
		client := newCallClient(t, http.StatusNotImplemented, []byte(`{"message":"workspace \"ws\" cannot run tool \"read\" on this host"}`))
		_, err := client.Call(context.Background(), request)
		var responseErr *remote.ResponseError
		if !errors.As(err, &responseErr) || responseErr.Status != http.StatusNotImplemented {
			t.Fatalf("error = %v, want ResponseError 501", err)
		}
		if !strings.Contains(responseErr.Message, `workspace "ws"`) || !strings.Contains(responseErr.Message, `tool "read"`) {
			t.Fatalf("message = %q, want workspace and tool preserved", responseErr.Message)
		}
	})
	t.Run("malicious recognized names are ignored", func(t *testing.T) {
		body := []byte(`{"message":"workspace \"ws\" cannot run tool \"http://127.0.0.1:9\u0007\" on this host"}`)
		client := newCallClient(t, http.StatusNotImplemented, body)
		_, err := client.Call(context.Background(), request)
		if err == nil {
			t.Fatal("Call succeeded")
		}
		for _, leaked := range []string{"http://", "127.0.0.1", "\x07"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("error %q copies %q", err, leaked)
			}
		}
		if !strings.Contains(err.Error(), `tool "read"`) {
			t.Fatalf("error = %q, want request tool preserved", err)
		}
	})
	t.Run("handshake dump falls back to bounded status", func(t *testing.T) {
		body, err := json.Marshal(protocol.ErrorResponse{Message: dump})
		if err != nil {
			t.Fatal(err)
		}
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(http.StatusBadRequest, body), nil
		}))
		_, err = d.Dial(context.Background(), core.WorkspaceTarget{Name: "infobox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
		if err == nil {
			t.Fatal("Dial succeeded")
		}
		if !strings.Contains(err.Error(), "infobox") || !strings.Contains(err.Error(), "status 400") {
			t.Fatalf("error = %q, want workspace and bounded status fallback", err)
		}
		for _, leaked := range []string{testSecret, "request dump", "Authorization", "http://", "127.0.0.1", "dump", "\x07"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("error %q copies %q", err, leaked)
			}
		}
	})
	t.Run("peer-named refusals with credential and URL fall back without local names", func(t *testing.T) {
		shapes := []struct {
			name    string
			status  int
			message string
		}{
			{"does not link", http.StatusBadRequest, `workspace "` + testSecret + `" does not link tool "http://127.0.0.1:9"`},
			{"cannot run", http.StatusNotImplemented, `workspace "http://127.0.0.1:9" cannot run tool "` + testSecret + `" on this host`},
		}
		leaked := []string{testSecret, "http://", "127.0.0.1"}
		checkFallback := func(t *testing.T, err error, status int) {
			t.Helper()
			want := "workspace host returned status " + strconv.Itoa(status)
			var responseErr *remote.ResponseError
			if !errors.As(err, &responseErr) || responseErr.Status != status {
				t.Fatalf("error = %v, want ResponseError %d", err, status)
			}
			if responseErr.Message != want {
				t.Fatalf("message = %q, want %q", responseErr.Message, want)
			}
			for _, value := range leaked {
				if strings.Contains(err.Error(), value) {
					t.Fatalf("error %q copies %q", err, value)
				}
			}
		}
		for _, shape := range shapes {
			t.Run("handshake "+shape.name, func(t *testing.T) {
				body, err := json.Marshal(protocol.ErrorResponse{Message: shape.message})
				if err != nil {
					t.Fatal(err)
				}
				d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
				remote.SetTestTransport(d, roundTripFunc(func(*http.Request) (*http.Response, error) {
					return response(shape.status, body), nil
				}))
				_, err = d.Dial(context.Background(), core.WorkspaceTarget{Name: "infobox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
				if err == nil {
					t.Fatal("Dial succeeded")
				}
				if !strings.Contains(err.Error(), "infobox") {
					t.Fatalf("error = %q, want workspace name", err)
				}
				checkFallback(t, err, shape.status)
			})
			localCases := []struct {
				name string
				req  core.WorkspaceRequest
			}{
				{"empty workspace", core.WorkspaceRequest{Root: "/root", Tool: "read"}},
				{"empty tool", core.WorkspaceRequest{Workspace: "ws", Root: "/root"}},
			}
			for _, local := range localCases {
				t.Run("call "+local.name+" "+shape.name, func(t *testing.T) {
					body, err := json.Marshal(protocol.ErrorResponse{Message: shape.message})
					if err != nil {
						t.Fatal(err)
					}
					client := newCallClient(t, shape.status, body)
					_, err = client.Call(context.Background(), local.req)
					if err == nil {
						t.Fatal("Call succeeded")
					}
					checkFallback(t, err, shape.status)
				})
			}
		}
	})
}

func TestCredentialEchoResultAndMetadataRejected(t *testing.T) {
	escapedSecret := `\u0072` + testSecret[1:]
	resultCases := []struct {
		name   string
		result protocol.Result
	}{
		{"text", protocol.Result{Text: "ok " + testSecret, IsError: true}},
		{"structured", protocol.Result{Text: "ok", Structured: json.RawMessage(`{"token":"` + testSecret + `"}`)}},
		{"structured escaped value with large number", protocol.Result{Text: "ok", Structured: json.RawMessage(`{"size":1e400,"value":"` + escapedSecret + `"}`)}},
		{"structured escaped duplicate value", protocol.Result{Text: "ok", Structured: json.RawMessage(`{"value":"` + escapedSecret + `","value":"safe"}`)}},
		{"structured escaped key with large number", protocol.Result{Text: "ok", Structured: json.RawMessage(`{"` + escapedSecret + `":1e400}`)}},
		{"attachment modality", protocol.Result{Text: "ok", Attachments: []protocol.Attachment{{Modality: testSecret, MediaType: "image/png", Data: []byte{1}}}}},
		{"attachment media type", protocol.Result{Text: "ok", Attachments: []protocol.Attachment{{Modality: "image", MediaType: "image/" + testSecret, Data: []byte{1}}}}},
		{"attachment data", protocol.Result{Text: "ok", Attachments: []protocol.Attachment{{Modality: "image", MediaType: "image/png", Data: []byte("prefix" + testSecret)}}}},
	}
	for _, tc := range resultCases {
		t.Run("result "+tc.name, func(t *testing.T) {
			var calls atomic.Int32
			d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
			remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == protocol.RouteInfo {
					return response(200, infoJSON("/root")), nil
				}
				calls.Add(1)
				answer, err := protocol.Encode(protocol.CallResponse{Result: tc.result}, protocol.MaxResponseBytes)
				if err != nil {
					t.Fatalf("encode result: %v", err)
				}
				return response(200, answer), nil
			}))
			client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "echobox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer client.Close()
			result, err := client.Call(context.Background(), core.WorkspaceRequest{Workspace: "ws", Root: "/root", Tool: "read"})
			if err == nil {
				t.Fatalf("Call returned credential-bearing result %+v", result)
			}
			if !reflect.DeepEqual(result, core.ToolResult{}) {
				t.Fatalf("Call returned nonzero result %+v alongside error", result)
			}
			if !errors.Is(err, remote.ErrProtocol) || !strings.Contains(err.Error(), "echobox") {
				t.Fatalf("error = %v, want workspace-named ErrProtocol", err)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error %q leaks the credential", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want one attempt", calls.Load())
			}
		})
	}

	metadataCases := []struct {
		name string
		info protocol.InfoResponse
	}{
		{"root", protocol.InfoResponse{Version: protocol.Version, Root: "/root/" + testSecret, Tools: []string{"read"}}},
		{"tool", protocol.InfoResponse{Version: protocol.Version, Root: "/root", Tools: []string{"read", "tool-" + testSecret}}},
	}
	for _, tc := range metadataCases {
		t.Run("info "+tc.name, func(t *testing.T) {
			body, err := json.Marshal(tc.info)
			if err != nil {
				t.Fatal(err)
			}
			d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
			remote.SetTestTransport(d, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return response(200, body), nil
			}))
			client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "echobox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
			if err == nil {
				_ = client.Close()
				t.Fatalf("Dial returned credential-bearing metadata %+v", client.Info())
			}
			if !errors.Is(err, remote.ErrProtocol) || !strings.Contains(err.Error(), "echobox") {
				t.Fatalf("error = %v, want workspace-named ErrProtocol", err)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error %q leaks the credential", err)
			}
		})
	}
}

func TestRemoteClientCallMapsRequestAndResponse(t *testing.T) {
	var decoded []protocol.CallRequest
	d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
	remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == protocol.RouteInfo {
			return response(200, infoJSON("/root")), nil
		}
		body, _ := readApprovedBody(r)
		var call protocol.CallRequest
		if err := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &call); err != nil {
			t.Errorf("decode call: %v", err)
		}
		decoded = append(decoded, call)
		answer, _ := protocol.Encode(protocol.CallResponse{Result: protocol.Result{
			Text:        "done",
			IsError:     true,
			Structured:  json.RawMessage(`{"k":1}`),
			Attachments: []protocol.Attachment{{Modality: "image", MediaType: "image/png", Data: []byte{1, 2, 3}}},
		}}, protocol.MaxResponseBytes)
		return response(200, answer), nil
	}))
	client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "mapbox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	req := core.WorkspaceRequest{
		Workspace:   "ws",
		BindingPath: "sub",
		Root:        "/root/sub",
		Tool:        "bash",
		Arguments:   json.RawMessage(`{"command":"ls"}`),
		Env:         []string{"A=B"},
		Policy: core.PrepareEnv{
			ProtectedPaths:             []string{"/etc"},
			ReadRoots:                  []string{"/data"},
			RestrictRead:               true,
			RestrictGrep:               true,
			RestrictEdit:               true,
			RestrictWrite:              true,
			RestrictPatch:              true,
			Background:                 true,
			JobsDisabled:               true,
			DisableBackgroundShorthand: true,
			SleepWaitThreshold:         1500 * time.Millisecond,
			RunningJobs:                []string{"j1"},
		},
		Settings:  core.ToolSettings{BashTimeoutS: 30, BashTimeoutNS: 1500500000, ObservationCapChars: 100, ReadOutputCapChars: 200},
		SessionID: "s1",
		RunID:     "r1",
		Handle:    "h1",
		JobID:     "j1",
		Service:   true,
		Inputs:    []string{"text", "image"},
	}
	result, err := client.Call(context.Background(), req)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if result.Text != "done" || !result.IsError || string(result.Structured) != `{"k":1}` {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Attachments) != 1 || result.Attachments[0].Modality != "image" ||
		result.Attachments[0].MediaType != "image/png" || !bytes.Equal(result.Attachments[0].Data, []byte{1, 2, 3}) {
		t.Fatalf("attachments = %+v", result.Attachments)
	}
	req.Env = nil
	req.Settings.BashTimeoutNS = math.MaxInt64
	if _, err := client.Call(context.Background(), req); err != nil {
		t.Fatalf("second Call: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("decoded %d calls", len(decoded))
	}
	first := decoded[0]
	if first.Version != protocol.Version || first.CallID == "" || first.Workspace != "ws" ||
		first.Path != "sub" || first.ExpectedRoot != "/root/sub" || first.Tool != "bash" ||
		string(first.Arguments) != `{"command":"ls"}` || len(first.Env) != 1 || first.Env[0] != "A=B" {
		t.Fatalf("first call = %+v", first)
	}
	if first.Policy.RestrictRead != true || first.Policy.SleepWaitThresholdMS != 1500 ||
		len(first.Policy.ProtectedPaths) != 1 || first.Policy.ProtectedPaths[0] != "/etc" ||
		len(first.Policy.ReadRoots) != 1 || len(first.Policy.RunningJobs) != 1 {
		t.Fatalf("policy = %+v", first.Policy)
	}
	if first.Settings.BashTimeoutS != 30 || first.Settings.BashTimeoutNS != 1500500000 || first.Settings.ObservationCapChars != 100 || first.Settings.ReadOutputCapChars != 200 {
		t.Fatalf("settings = %+v", first.Settings)
	}
	if decoded[1].Settings.BashTimeoutNS != math.MaxInt64 {
		t.Fatalf("second settings = %+v, want the maximum duration", decoded[1].Settings)
	}
	if first.Call.SessionID != "s1" || first.Call.RunID != "r1" || first.Call.Handle != "h1" ||
		first.Call.JobID != "j1" || !first.Call.Service || len(first.Call.Inputs) != 2 {
		t.Fatalf("call metadata = %+v", first.Call)
	}
	if decoded[1].CallID == first.CallID {
		t.Fatal("call IDs repeated")
	}
	if decoded[1].Env == nil || len(decoded[1].Env) != 0 {
		t.Fatalf("nil env encoded as %#v", decoded[1].Env)
	}
}

func TestRemoteClientEnvRules(t *testing.T) {
	dial := func(t *testing.T, call func(*http.Request) (*http.Response, error)) core.WorkspaceClient {
		t.Helper()
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == protocol.RouteInfo {
				return response(200, infoJSON("/root")), nil
			}
			return call(r)
		}))
		client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "envbox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}

	t.Run("file tool drops client env", func(t *testing.T) {
		var calls atomic.Int32
		var decoded protocol.CallRequest
		var raw []byte
		client := dial(t, func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			body, err := readApprovedBody(r)
			if err != nil {
				return nil, err
			}
			raw = body
			if err := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &decoded); err != nil {
				t.Errorf("decode call: %v", err)
			}
			answer, _ := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: "ok"}}, protocol.MaxResponseBytes)
			return response(200, answer), nil
		})
		_, err := client.Call(context.Background(), core.WorkspaceRequest{
			Workspace: "ws",
			Root:      "/root",
			Tool:      "read",
			Env:       []string{"WS_TOKEN=" + testSecret, "A=B"},
		})
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want one attempt", calls.Load())
		}
		if decoded.Env == nil || len(decoded.Env) != 0 {
			t.Fatalf("file tool env = %#v, want non-nil empty", decoded.Env)
		}
		if bytes.Contains(raw, []byte(testSecret)) || bytes.Contains(raw, []byte("WS_TOKEN")) || bytes.Contains(raw, []byte("A=B")) {
			t.Fatalf("file tool request body carries client env: %s", raw)
		}
	})
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"bash rejects credential variable", []string{"WS_TOKEN=" + testSecret}},
		{"bash rejects credential variable with unrelated value", []string{"WS_TOKEN=unrelated-value"}},
		{"bash rejects credential value under another name", []string{"OTHER=" + testSecret}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := dial(t, func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				answer, _ := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: "ok"}}, protocol.MaxResponseBytes)
				return response(200, answer), nil
			})
			_, err := client.Call(context.Background(), core.WorkspaceRequest{Workspace: "ws", Root: "/root", Tool: "bash", Env: tc.env})
			if err == nil {
				t.Fatal("Call succeeded with credential in bash env")
			}
			if !strings.Contains(err.Error(), "envbox") {
				t.Fatalf("error = %q, want workspace name", err)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error %q leaks the credential", err)
			}
			if calls.Load() != 0 {
				t.Fatalf("sent %d calls with credential in bash env", calls.Load())
			}
		})
	}
}

func TestRemoteClientAcceptsEmptyResultText(t *testing.T) {
	var calls atomic.Int32
	d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
	remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == protocol.RouteInfo {
			return response(200, infoJSON("/root")), nil
		}
		calls.Add(1)
		return response(200, []byte(`{"result":{"text":""}}`)), nil
	}))
	client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "emptybox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	result, err := client.Call(context.Background(), core.WorkspaceRequest{Workspace: "ws", Root: "/root", Tool: "read"})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if result.Text != "" || result.IsError {
		t.Fatalf("result = %+v, want empty successful text", result)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want one attempt", calls.Load())
	}
}

func TestRemoteClientCallErrorBoundaries(t *testing.T) {
	newClient := func(t *testing.T, callResponse func(*http.Request) (*http.Response, error)) (core.WorkspaceClient, *atomic.Int32) {
		t.Helper()
		var calls atomic.Int32
		d := dialerFor(lookupEnv(map[string]string{"WS_TOKEN": testSecret}))
		remote.SetTestTransport(d, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == protocol.RouteInfo {
				return response(200, infoJSON("/root")), nil
			}
			calls.Add(1)
			return callResponse(r)
		}))
		client, err := d.Dial(context.Background(), core.WorkspaceTarget{Name: "mapbox", Address: "tcp://127.0.0.1:1", CredentialEnv: "WS_TOKEN"})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client, &calls
	}
	request := core.WorkspaceRequest{Workspace: "ws", Root: "/root", Tool: "read"}

	t.Run("transport error sanitized", func(t *testing.T) {
		client, _ := newClient(t, func(*http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: "http://127.0.0.1:9999/v1/call", Err: errors.New("dial tcp 127.0.0.1:9999: " + testSecret)}
		})
		_, err := client.Call(context.Background(), request)
		if err == nil || !errors.Is(err, remote.ErrUnreachable) || !strings.Contains(err.Error(), "mapbox") {
			t.Fatalf("error = %v", err)
		}
		for _, leaked := range []string{testSecret, "127.0.0.1", "http://"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("error %q leaks %q", err, leaked)
			}
		}
	})
	t.Run("already cancelled", func(t *testing.T) {
		client, calls := newClient(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("RoundTrip called for a cancelled context")
			return nil, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := client.Call(ctx, request)
		if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "mapbox") {
			t.Fatalf("error = %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("sent %d calls", calls.Load())
		}
	})
	t.Run("oversized request", func(t *testing.T) {
		client, calls := newClient(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("RoundTrip called for an oversized request")
			return nil, nil
		})
		big := request
		big.Arguments = json.RawMessage(`"` + strings.Repeat("a", protocol.MaxRequestBytes) + `"`)
		_, err := client.Call(context.Background(), big)
		if err == nil || !strings.Contains(err.Error(), "mapbox") {
			t.Fatalf("error = %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("sent %d calls", calls.Load())
		}
	})
	cases := []struct {
		name   string
		status int
		header map[string]string
		body   string
		check  func(*testing.T, error)
	}{
		{
			name: "error response names workspace and tool", status: 400,
			body: `{"message":"workspace \"ws\" does not link tool \"read\""}`,
			check: func(t *testing.T, err error) {
				var responseErr *remote.ResponseError
				if !errors.As(err, &responseErr) || responseErr.Status != 400 {
					t.Fatalf("error = %v, want ResponseError 400", err)
				}
				if !strings.Contains(err.Error(), "mapbox") || !strings.Contains(err.Error(), "read") {
					t.Fatalf("error = %v", err)
				}
			},
		},
		{
			name: "authentication", status: 401, body: `{"message":"bad token ` + testSecret + `"}`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrAuthentication) || strings.Contains(err.Error(), testSecret) {
					t.Fatalf("error = %v", err)
				}
			},
		},
		{
			name: "redirect not followed", status: 302, header: map[string]string{"Location": "http://127.0.0.1:9/"},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "trailing json", status: 200, body: `{"result":{"text":"ok"}}{}`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "null response", status: 200, body: `null`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "missing result", status: 200, body: `{}`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "null result", status: 200, body: `{"result":null}`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "missing result text", status: 200, body: `{"result":{}}`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "null result text", status: 200, body: `{"result":{"text":null}}`,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
		{
			name: "oversized response", status: 200,
			header: map[string]string{"Content-Length": strconv.Itoa(protocol.MaxResponseBytes + 1)},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrTooLarge) {
					t.Fatalf("error = %v, want ErrTooLarge", err)
				}
			},
		},
		{
			name: "malformed error body", status: 500, body: "not json",
			check: func(t *testing.T, err error) {
				if !errors.Is(err, remote.ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, calls := newClient(t, func(*http.Request) (*http.Response, error) {
				resp := response(tc.status, []byte(tc.body))
				for name, value := range tc.header {
					resp.Header.Set(name, value)
					if name == "Content-Length" {
						if n, err := strconv.ParseInt(value, 10, 64); err == nil {
							resp.ContentLength = n
						}
					}
				}
				return resp, nil
			})
			_, err := client.Call(context.Background(), request)
			if err == nil {
				t.Fatal("Call succeeded, want error")
			}
			if !strings.Contains(err.Error(), "mapbox") {
				t.Fatalf("error %q does not name the workspace", err)
			}
			if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), "http://127.0.0.1:9") {
				t.Fatalf("error %q leaked", err)
			}
			tc.check(t, err)
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want one attempt", calls.Load())
			}
		})
	}
}
