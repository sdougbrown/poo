package host_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
)

const testCredential = "host-secret-credential-sentinel-0123456789"

type fakePrepared struct{}

func (fakePrepared) Summary() string { return "fake" }

type fakeTool struct {
	prepared atomic.Int32
	called   atomic.Int32
}

func (f *fakeTool) Spec() core.ToolSpec { return core.ToolSpec{Name: "fake"} }
func (f *fakeTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	f.prepared.Add(1)
	return fakePrepared{}, nil
}
func (f *fakeTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	f.called.Add(1)
	return core.ToolResult{}, nil
}

func envLookup(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func validAuth() string { return protocol.AuthorizationHeader(testCredential) }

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

// platformListenAddress returns a listen address valid on goos. Windows has
// no Unix socket path form, so startup checks there use a loopback TCP
// address instead of a drive-qualified unix path.
func platformListenAddress(goos, unixSocketPath string) string {
	if goos == "windows" {
		return "tcp://127.0.0.1:0"
	}
	return "unix://" + unixSocketPath
}

// platformListen returns a valid startup listen address and, on platforms
// with Unix sockets, the socket path a no-listener assertion can check.
func platformListen(t *testing.T) (listen, socket string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return platformListenAddress(runtime.GOOS, ""), ""
	}
	socket = filepath.Join(t.TempDir(), "ws.sock")
	return platformListenAddress(runtime.GOOS, socket), socket
}

func startHost(t *testing.T, cfg host.Config) (*host.Host, string) {
	t.Helper()
	if cfg.Listen == "" {
		listen, _ := platformListen(t)
		cfg.Listen = listen
	}
	if cfg.Root == "" {
		cfg.Root = t.TempDir()
	}
	if cfg.CredentialEnv == "" {
		cfg.CredentialEnv = "POO_TEST_WORKSPACE_TOKEN"
	}
	if cfg.LookupEnv == nil {
		cfg.LookupEnv = envLookup(map[string]string{cfg.CredentialEnv: testCredential})
	}
	h, err := host.New(cfg)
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
	return h, h.Addr()
}

func httpBase(t *testing.T, addrStr string) string {
	t.Helper()
	addr, err := protocol.ParseAddress(addrStr)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", addrStr, err)
	}
	if addr.Scheme == "unix" {
		return "http://workspace"
	}
	return "http://" + addr.Target
}

func rawHTTPClient(t *testing.T, addrStr string) *http.Client {
	t.Helper()
	addr, err := protocol.ParseAddress(addrStr)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", addrStr, err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			if addr.Scheme == "unix" {
				return dialer.DialContext(ctx, "unix", addr.Target)
			}
			return dialer.DialContext(ctx, "tcp", addr.Target)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func rawDo(t *testing.T, client *http.Client, base, method, route string, body []byte, auth ...string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+route, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for _, value := range auth {
		req.Header.Add(protocol.HeaderAuthorization, value)
	}
	if body != nil {
		req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, route, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	return resp, data
}

func decodeError(t *testing.T, data []byte) protocol.ErrorResponse {
	t.Helper()
	var out protocol.ErrorResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &out); err != nil {
		t.Fatalf("decoding error response %q: %v", data, err)
	}
	return out
}

func TestHostRefusesToStartWithoutCredentialEnv(t *testing.T) {
	cases := []struct {
		name    string
		envName string
		lookup  func(string) (string, bool)
	}{
		{"unset", "POO_WS_TOKEN", func(string) (string, bool) { return "", false }},
		{"empty", "POO_WS_TOKEN", func(string) (string, bool) { return "", true }},
		{"missing name", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listen, socket := platformListen(t)
			_, err := host.New(host.Config{
				Listen:        listen,
				Root:          t.TempDir(),
				CredentialEnv: tc.envName,
				LookupEnv:     tc.lookup,
			})
			if err == nil {
				t.Fatal("host started without a credential")
			}
			if tc.envName != "" && !strings.Contains(err.Error(), tc.envName) {
				t.Fatalf("error %q does not name env var %q", err, tc.envName)
			}
			if socket != "" {
				if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
					t.Fatalf("socket exists after failed startup: %v", statErr)
				}
			}
		})
	}
}

func TestHostStartupFailures(t *testing.T) {
	t.Run("invalid address", func(t *testing.T) {
		_, err := host.New(host.Config{
			Listen:        "http://127.0.0.1:1",
			Root:          t.TempDir(),
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host started with an invalid address")
		}
	})
	t.Run("relative root", func(t *testing.T) {
		listen, _ := platformListen(t)
		_, err := host.New(host.Config{
			Listen:        listen,
			Root:          "relative",
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host started with a relative root")
		}
	})
	t.Run("missing root", func(t *testing.T) {
		listen, _ := platformListen(t)
		_, err := host.New(host.Config{
			Listen:        listen,
			Root:          filepath.Join(t.TempDir(), "missing"),
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host started with a missing root")
		}
	})
	t.Run("root is a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		listen, _ := platformListen(t)
		_, err := host.New(host.Config{
			Listen:        listen,
			Root:          file,
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host started with a file as root")
		}
	})
	t.Run("existing unix path is left alone", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket paths are unavailable on Windows")
		}
		path := filepath.Join(t.TempDir(), "ws.sock")
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := host.New(host.Config{
			Listen:        "unix://" + path,
			Root:          t.TempDir(),
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host replaced an existing unix path")
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || string(data) != "keep" {
			t.Fatalf("existing path changed: %q, %v", data, readErr)
		}
	})
	t.Run("malformed protected path glob", func(t *testing.T) {
		for _, glob := range []string{"relative/path", "[", "bad\x00glob"} {
			listen, socket := platformListen(t)
			_, err := host.New(host.Config{
				Listen:         listen,
				Root:           t.TempDir(),
				CredentialEnv:  "TOKEN",
				LookupEnv:      envLookup(map[string]string{"TOKEN": testCredential}),
				ProtectedPaths: []string{glob},
			})
			if err == nil {
				t.Fatalf("host started with malformed protected glob %q", glob)
			}
			if socket != "" {
				if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
					t.Fatalf("socket exists after malformed policy startup failure: %v", statErr)
				}
			}
		}
	})
	t.Run("tcp listen collision", func(t *testing.T) {
		foreign, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer foreign.Close()
		_, err = host.New(host.Config{
			Listen:        "tcp://" + foreign.Addr().String(),
			Root:          t.TempDir(),
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host bound an occupied tcp address")
		}
	})
}

func TestHostServesTCP(t *testing.T) {
	_, addr := startHost(t, host.Config{
		Listen:        "tcp://127.0.0.1:0",
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
	})
	if !strings.HasPrefix(addr, "tcp://") {
		t.Fatalf("Addr = %q, want tcp://", addr)
	}
	client := rawHTTPClient(t, addr)
	body, _ := json.Marshal(protocol.InfoRequest{Version: protocol.Version})
	resp, data := rawDo(t, client, httpBase(t, addr), http.MethodGet, protocol.RouteInfo, body, validAuth())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.StatusCode, data)
	}
	var info protocol.InfoResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &info); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if info.Root == "" || !slices.Equal(info.Tools, []string{"bash", "codegraph", "edit", "grep", "patch", "read", "write"}) {
		t.Fatalf("info = %+v", info)
	}
}

func TestHostRefusesUnauthenticatedConnection(t *testing.T) {
	tool := &fakeTool{}
	_, addr := startHost(t, host.Config{
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		Tools:         map[string]core.Tool{"read": tool},
	})
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, protocol.RouteInfo, []byte(`{"version":1}`)},
		{http.MethodPost, protocol.RouteCall, []byte(`{"version":1,"call_id":"c1","workspace":"ws","tool":"read"}`)},
		{http.MethodPost, protocol.RouteCancel, []byte(`{"call_id":"c1"}`)},
	}
	authCases := [][]string{
		nil,
		{"Token " + testCredential},
		{"Bearer "},
		{"Bearer short"},
		{"Bearer " + strings.Repeat("x", len(testCredential))},
		{validAuth(), validAuth()},
		{validAuth(), "Bearer wrong"},
	}
	for _, route := range routes {
		for _, auth := range authCases {
			resp, data := rawDo(t, client, base, route.method, route.path, route.body, auth...)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s auth %q: status = %d, body %s", route.method, route.path, auth, resp.StatusCode, data)
				continue
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, protocol.ContentTypeJSON) {
				t.Errorf("Content-Type = %q", ct)
			}
			msg := decodeError(t, data)
			if msg.Message != "workspace host: authentication required" {
				t.Errorf("message = %q", msg.Message)
			}
			if bytes.Contains(data, []byte(testCredential)) || strings.Contains(string(data), "short") {
				t.Errorf("error response leaked a credential: %s", data)
			}
		}
	}
	resp, _ := rawDo(t, client, base, http.MethodGet, "/v1/unknown", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated unknown route status = %d, want 401", resp.StatusCode)
	}
	if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
		t.Fatalf("tool ran for refused requests: prepared=%d called=%d", tool.prepared.Load(), tool.called.Load())
	}
}

func TestHostInfoEffectiveRootPathCases(t *testing.T) {
	root := t.TempDir()
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	other := filepath.Join(root, "other")
	for _, dir := range []string{sub, other} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("sub", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	tools := map[string]core.Tool{"write": &fakeTool{}, "read": &fakeTool{}, "exec": &fakeTool{}}
	_, addr := startHost(t, host.Config{Root: root, CredentialEnv: "TOKEN", LookupEnv: envLookup(map[string]string{"TOKEN": testCredential}), Tools: tools})
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)

	info := func(path string, wantStatus int) (protocol.InfoResponse, []byte) {
		t.Helper()
		body, _ := json.Marshal(protocol.InfoRequest{Version: protocol.Version, Path: path})
		resp, data := rawDo(t, client, base, http.MethodGet, protocol.RouteInfo, body, validAuth())
		if resp.StatusCode != wantStatus {
			t.Fatalf("path %q: status = %d, want %d, body %s", path, resp.StatusCode, wantStatus, data)
		}
		if wantStatus != http.StatusOK {
			if strings.Contains(string(data), canonicalRoot) || strings.Contains(string(data), outside) {
				t.Fatalf("path %q: error leaked a host path: %s", path, data)
			}
			return protocol.InfoResponse{}, data
		}
		var out protocol.InfoResponse
		if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &out); err != nil {
			t.Fatalf("path %q: decode info: %v", path, err)
		}
		return out, data
	}

	got, _ := info("", http.StatusOK)
	if got.Root != canonicalRoot {
		t.Errorf("empty path root = %q, want %q", got.Root, canonicalRoot)
	}
	if !slices.Equal(got.Tools, []string{"exec", "read", "write"}) {
		t.Errorf("tools = %v, want sorted linked names", got.Tools)
	}
	for path, want := range map[string]string{
		"sub":                      sub,
		"other":                    other,
		filepath.Join(root, "sub"): sub,
		"link":                     sub,
	} {
		got, _ := info(path, http.StatusOK)
		wantCanonical, _ := filepath.EvalSymlinks(want)
		if got.Root != wantCanonical {
			t.Errorf("path %q root = %q, want %q", path, got.Root, wantCanonical)
		}
	}
	for _, path := range []string{
		"missing",
		"file.txt",
		"../" + filepath.Base(outside),
		filepath.Join(outside),
		"escape",
		"bad\x00path",
	} {
		info(path, http.StatusBadRequest)
	}
	if err := os.Symlink("sub", filepath.Join(root, "swap")); err != nil {
		t.Fatal(err)
	}
	got, _ = info("swap", http.StatusOK)
	subCanonical, _ := filepath.EvalSymlinks(sub)
	otherCanonical, _ := filepath.EvalSymlinks(other)
	if got.Root != subCanonical {
		t.Fatalf("swap before replace root = %q, want %q", got.Root, subCanonical)
	}
	if err := os.Remove(filepath.Join(root, "swap")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(root, "swap")); err != nil {
		t.Fatal(err)
	}
	got, _ = info("swap", http.StatusOK)
	if got.Root != otherCanonical {
		t.Fatalf("swap after replace root = %q, want %q", got.Root, otherCanonical)
	}
	becomes := filepath.Join(root, "becomes")
	if err := os.Mkdir(becomes, 0o700); err != nil {
		t.Fatal(err)
	}
	becomesCanonical, _ := filepath.EvalSymlinks(becomes)
	got, _ = info("becomes", http.StatusOK)
	if got.Root != becomesCanonical {
		t.Fatalf("becomes root = %q, want %q", got.Root, becomesCanonical)
	}
	if err := os.Remove(becomes); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(becomes, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	info("becomes", http.StatusBadRequest)
	first, _ := info("sub", http.StatusOK)
	second, _ := info("other", http.StatusOK)
	if first.Root == second.Root || first.Root == canonicalRoot || second.Root == canonicalRoot {
		t.Fatalf("two bindings collapsed: %q, %q, host root %q", first.Root, second.Root, canonicalRoot)
	}
}

func TestHostInfoRequestValidation(t *testing.T) {
	_, addr := startHost(t, host.Config{CredentialEnv: "TOKEN", LookupEnv: envLookup(map[string]string{"TOKEN": testCredential})})
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	resp, data := rawDo(t, client, base, http.MethodPost, protocol.RouteInfo, []byte(`{"version":1}`), validAuth())
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodGet {
		t.Errorf("wrong method: status=%d allow=%q body=%s", resp.StatusCode, resp.Header.Get("Allow"), data)
	}
	for _, tc := range []struct {
		name   string
		body   []byte
		status int
	}{
		{"wrong version", []byte(`{"version":2}`), http.StatusBadRequest},
		{"unknown field", []byte(`{"version":1,"extra":true}`), http.StatusBadRequest},
		{"trailing json", []byte(`{"version":1}{"version":1}`), http.StatusBadRequest},
		{"empty", nil, http.StatusBadRequest},
		{"oversize", bytes.Repeat([]byte(" "), protocol.MaxRequestBytes+1), http.StatusRequestEntityTooLarge},
	} {
		resp, data := rawDo(t, client, base, http.MethodGet, protocol.RouteInfo, tc.body, validAuth())
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status = %d, want %d, body %s", tc.name, resp.StatusCode, tc.status, data)
		}
	}
	resp, _ = rawDo(t, client, base, http.MethodGet, "/v1/unknown", []byte(`{}`), validAuth())
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown route status = %d, want 404", resp.StatusCode)
	}
}

func TestHostCallRequestValidation(t *testing.T) {
	tool := &fakeTool{}
	_, linkedAddr := startHost(t, host.Config{
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		Tools:         map[string]core.Tool{"read": tool},
	})
	linked := rawHTTPClient(t, linkedAddr)
	linkedBase := httpBase(t, linkedAddr)
	root := handshakeRoot(t, linked, linkedBase, "").Root

	for _, tc := range []struct {
		name   string
		body   []byte
		status int
	}{
		{"missing workspace", []byte(`{"version":1,"call_id":"c1","tool":"read"}`), http.StatusBadRequest},
		{"missing tool", []byte(`{"version":1,"call_id":"c1","workspace":"ws"}`), http.StatusBadRequest},
		{"wrong version", []byte(`{"version":2,"call_id":"c1","workspace":"ws","tool":"read"}`), http.StatusBadRequest},
		{"unknown field", []byte(`{"version":1,"call_id":"c1","workspace":"ws","tool":"read","x":1}`), http.StatusBadRequest},
		{"trailing json", []byte(`{"version":1,"call_id":"c1","workspace":"ws","tool":"read"}{}`), http.StatusBadRequest},
		{"missing expected root", []byte(`{"version":1,"call_id":"c1","workspace":"ws","tool":"read"}`), http.StatusBadRequest},
		{"oversize", bytes.Repeat([]byte(" "), protocol.MaxRequestBytes+1), http.StatusRequestEntityTooLarge},
	} {
		resp, data := rawDo(t, linked, linkedBase, http.MethodPost, protocol.RouteCall, tc.body, validAuth())
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status = %d, want %d, body %s", tc.name, resp.StatusCode, tc.status, data)
		}
	}
	resp, data := rawDo(t, linked, linkedBase, http.MethodGet, protocol.RouteCall, nil, validAuth())
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET call: status = %d, want 405, body %s", resp.StatusCode, data)
	}
	if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
		t.Fatalf("invalid requests executed the tool: prepared=%d called=%d", tool.prepared.Load(), tool.called.Load())
	}

	_, emptyAddr := startHost(t, host.Config{
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		Tools:         map[string]core.Tool{},
	})
	empty := rawHTTPClient(t, emptyAddr)
	unlinkedBody := []byte(`{"version":1,"call_id":"c1","workspace":"ws","tool":"read","arguments":{"path":"a"}}`)
	resp, data = rawDo(t, empty, httpBase(t, emptyAddr), http.MethodPost, protocol.RouteCall, unlinkedBody, validAuth())
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unlinked call status = %d, want 400, body %s", resp.StatusCode, data)
	}
	msg := decodeError(t, data).Message
	if !strings.Contains(msg, "ws") || !strings.Contains(msg, "read") {
		t.Fatalf("unlinked refusal %q does not name workspace and tool", msg)
	}

	validBody, err := json.Marshal(map[string]any{
		"version":       protocol.Version,
		"call_id":       "c1",
		"workspace":     "ws",
		"tool":          "read",
		"arguments":     map[string]any{"path": "a"},
		"expected_root": root,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, data = rawDo(t, linked, linkedBase, http.MethodPost, protocol.RouteCall, validBody, validAuth())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("linked call status = %d, want 200, body %s", resp.StatusCode, data)
	}
	if tool.prepared.Load() != 1 || tool.called.Load() != 1 {
		t.Fatalf("linked call counts: prepared=%d called=%d, want 1 and 1", tool.prepared.Load(), tool.called.Load())
	}
}

func TestUnauthenticatedCancelRejected(t *testing.T) {
	tool := &fakeTool{}
	_, addr := startHost(t, host.Config{
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		Tools:         map[string]core.Tool{"read": tool},
	})
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	body := []byte(`{"call_id":"call-1"}`)
	for _, auth := range [][]string{nil, {"Bearer wrong"}, {"Bearer short"}} {
		resp, data := rawDo(t, client, base, http.MethodPost, protocol.RouteCancel, body, auth...)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("cancel auth %q: status = %d, body %s", auth, resp.StatusCode, data)
		}
		if got := decodeError(t, data).Message; got != "workspace host: authentication required" {
			t.Errorf("cancel auth %q: message = %q", auth, got)
		}
	}
	resp, data := rawDo(t, client, base, http.MethodPost, protocol.RouteCancel, body, validAuth())
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("authenticated unknown cancel status = %d, want 404, body %s", resp.StatusCode, data)
	}
	if tool.called.Load() != 0 {
		t.Fatal("cancel ran a tool")
	}
}

func TestCloseForcesStalledBodyOnFallbackDeadline(t *testing.T) {
	h, addr := startHost(t, host.Config{
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
	})
	parsed, err := protocol.ParseAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	host.SetCloseTimeoutForTest(h, 200*time.Millisecond)
	conn, err := net.DialTimeout("unix", parsed.Target, 5*time.Second)
	if err != nil {
		t.Fatalf("dial socket: %v", err)
	}
	defer conn.Close()
	request := "GET " + protocol.RouteInfo + " HTTP/1.1\r\n" +
		"Host: workspace\r\n" +
		"Authorization: " + validAuth() + "\r\n" +
		"Content-Type: " + protocol.ContentTypeJSON + "\r\n" +
		"Content-Length: 100\r\n" +
		"Expect: 100-continue\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write stalled request: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading interim response: %v", err)
		}
		if strings.Contains(line, "100") {
			for {
				line, err = reader.ReadString('\n')
				if err != nil {
					t.Fatalf("reading interim headers: %v", err)
				}
				if line == "\r\n" {
					break
				}
			}
			break
		}
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- h.Close(context.Background()) }()
	var closeErr error
	select {
	case closeErr = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close(context.Background()) did not return after the fallback deadline")
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("Close error = %v, want DeadlineExceeded after force close", closeErr)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %v", elapsed)
	}
	if _, err := os.Lstat(parsed.Target); !os.IsNotExist(err) {
		t.Fatalf("socket still exists after forced close: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(1 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	if _, err := reader.Read(buf); err == nil {
		t.Fatal("stalled connection still open after Close")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("stalled connection still open after Close (read timed out)")
	}
}

func TestHostAddrEscapesUnixSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket paths are unavailable on Windows")
	}
	socketPath := filepath.Join(t.TempDir(), "w#%.sock")
	listen := (&url.URL{Scheme: "unix", Path: socketPath}).String()
	_, addr := startHost(t, host.Config{
		Listen:        listen,
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
	})
	if addr == "unix://"+socketPath {
		t.Fatalf("Addr = %q does not escape the socket path", addr)
	}
	parsed, err := protocol.ParseAddress(addr)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", addr, err)
	}
	if parsed.Scheme != "unix" || parsed.Target != socketPath {
		t.Fatalf("parsed Addr = %+v, want unix target %q", parsed, socketPath)
	}
	client := rawHTTPClient(t, addr)
	body, _ := json.Marshal(protocol.InfoRequest{Version: protocol.Version})
	resp, data := rawDo(t, client, httpBase(t, addr), http.MethodGet, protocol.RouteInfo, body, validAuth())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("escaped socket info status = %d, body %s", resp.StatusCode, data)
	}
}

func TestSocketCleanupWithoutForeignUnlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket cleanup is unavailable on Windows")
	}
	t.Run("own socket removed", func(t *testing.T) {
		h, addr := startHost(t, host.Config{CredentialEnv: "TOKEN", LookupEnv: envLookup(map[string]string{"TOKEN": testCredential})})
		parsed, err := protocol.ParseAddress(addr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(parsed.Target); err != nil {
			t.Fatalf("socket missing before close: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := os.Lstat(parsed.Target); !os.IsNotExist(err) {
			t.Fatalf("socket still exists after Close: %v", err)
		}
	})
	t.Run("existing foreign socket untouched", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "foreign.sock")
		foreign, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer foreign.Close()
		if ul, ok := foreign.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		_, err = host.New(host.Config{
			Listen:        "unix://" + path,
			Root:          t.TempDir(),
			CredentialEnv: "TOKEN",
			LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
		})
		if err == nil {
			t.Fatal("host started on an existing foreign socket")
		}
		info, statErr := os.Lstat(path)
		if statErr != nil || info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("foreign socket removed or changed: %v, %v", info, statErr)
		}
	})
	t.Run("replaced socket untouched", func(t *testing.T) {
		h, addr := startHost(t, host.Config{CredentialEnv: "TOKEN", LookupEnv: envLookup(map[string]string{"TOKEN": testCredential})})
		parsed, err := protocol.ParseAddress(addr)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(parsed.Target); err != nil {
			t.Fatal(err)
		}
		foreign, err := net.Listen("unix", parsed.Target)
		if err != nil {
			t.Fatal(err)
		}
		if ul, ok := foreign.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		foreignInfo, err := os.Lstat(parsed.Target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			foreign.Close()
			os.Remove(parsed.Target)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		current, statErr := os.Lstat(parsed.Target)
		if statErr != nil {
			t.Fatalf("foreign socket removed: %v", statErr)
		}
		if current.Mode()&os.ModeSocket == 0 || !os.SameFile(current, foreignInfo) {
			t.Fatalf("path no longer holds the foreign socket")
		}
	})
}
