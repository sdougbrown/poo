package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remote"
)

// readyWriter is a synchronized stderr writer. It keeps what was written
// and signals once the complete listening line has been written. A test
// waits for readiness instead of sleeping.
type readyWriter struct {
	mu    sync.Mutex
	buf   strings.Builder
	ready chan string
	once  sync.Once
}

func newReadyWriter() *readyWriter {
	return &readyWriter{ready: make(chan string, 1)}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, _ := w.buf.Write(p)
	for _, line := range strings.Split(w.buf.String(), "\n") {
		if addr, ok := strings.CutPrefix(line, "listening on "); ok && addr != "" {
			w.once.Do(func() { w.ready <- addr })
			break
		}
	}
	return n, nil
}

func (w *readyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *readyWriter) Ready() <-chan string { return w.ready }

// TestSessionsServeHostsTheSQLiteStoreOverHTTP covers the service
// subcommand. It parses the invocation, listens on an ephemeral port and
// reports readiness. A remote client creates and loads a session through
// the SQLite-backed store. A request without the bearer token is refused,
// and the handler returns after cancellation.
func TestSessionsServeHostsTheSQLiteStoreOverHTTP(t *testing.T) {
	const token = "serve-test-token-5b1a"
	const envName = "POO_TEST_SERVE_TOKEN"
	t.Setenv(envName, token)
	dir := t.TempDir()

	inv, err := clicontract.Parse(pooApp(io.Discard), []string{
		"sessions", "serve",
		"--listen", "127.0.0.1:0",
		"--token-env", envName,
		"--session-dir", dir,
	})
	if err != nil {
		t.Fatalf("parsing the invocation: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := newReadyWriter()
	done := make(chan exit, 1)
	go func() { done <- handleSessionsServe(ctx, inv, io.Discard, stderr) }()

	var addr string
	select {
	case addr = <-stderr.Ready():
	case <-time.After(10 * time.Second):
		t.Fatalf("the service never reported readiness: %s", stderr.String())
	}

	store, err := remote.New("http://"+addr, token,
		remote.WithLeaseOptions(session.LeaseOptions{TTL: 5 * time.Minute, HeartbeatInterval: time.Hour}),
	)
	if err != nil {
		t.Fatalf("opening the remote client: %v", err)
	}
	runCtx := context.Background()
	id, err := store.Create(runCtx, theCreatedRecord("serve-s1", "durable", dir))
	if err != nil {
		t.Fatalf("creating a session through the service: %v", err)
	}
	loaded, err := store.Load(runCtx, id)
	if err != nil {
		t.Fatalf("loading the session through the service: %v", err)
	}
	if loaded.ID != id {
		t.Errorf("loaded session id = %q, want %q", loaded.ID, id)
	}

	req, err := http.NewRequestWithContext(runCtx, http.MethodGet, "http://"+addr+"/v1/sessions", nil)
	if err != nil {
		t.Fatalf("building the unauthenticated request: %v", err)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("sending the unauthenticated request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", resp.StatusCode)
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		t.Errorf("decoding the refusal: %v", err)
	} else if envelope.OK || envelope.Error.Code != "unauthorized" {
		t.Errorf("refusal envelope = %+v, want unauthorized", envelope)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("closing the remote client: %v", err)
	}
	cancel()
	select {
	case got := <-done:
		if got.code != 0 {
			t.Errorf("serve exit code = %d, want 0; stderr: %s", got.code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the service did not return after cancellation: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), token) {
		t.Errorf("the service printed the bearer token: %s", stderr.String())
	}
}

// TestSessionsServeRefusesToStartWithoutTheTokenEnvironment covers the
// startup refusals. An unset or empty token environment and a partial TLS
// certificate pair both exit with the usage code. Each refusal happens
// before the service listens or opens its database.
func TestSessionsServeRefusesToStartWithoutTheTokenEnvironment(t *testing.T) {
	t.Run("token environment unset", func(t *testing.T) {
		const envName = "POO_TEST_SERVE_TOKEN_UNSET"
		t.Setenv(envName, "")
		dir := t.TempDir()
		inv := parseServeInvocation(t, "--listen", "127.0.0.1:0", "--token-env", envName, "--session-dir", dir)
		var stderr strings.Builder
		got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
		if got.code != usageExitCode {
			t.Errorf("exit code = %d, want %d", got.code, usageExitCode)
		}
		want := "poo sessions serve: the token environment variable " + envName + " is unset or empty\n"
		if stderr.String() != want {
			t.Errorf("stderr = %q, want %q", stderr.String(), want)
		}
		if _, err := os.Stat(filepath.Join(dir, "sessions.db")); !os.IsNotExist(err) {
			t.Errorf("the refused service opened its database: %v", err)
		}
	})

	t.Run("token environment from settings unset", func(t *testing.T) {
		const envName = "POO_TEST_SERVE_SETTINGS_TOKEN"
		t.Setenv(envName, "")
		dir := t.TempDir()
		settings := filepath.Join(dir, "settings.yaml")
		if err := os.WriteFile(settings, []byte(remoteSettingsBody("http://127.0.0.1:9", envName)), 0o644); err != nil {
			t.Fatalf("writing the settings: %v", err)
		}
		inv := parseServeInvocation(t, "--settings", settings, "--session-dir", dir)
		var stderr strings.Builder
		got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
		if got.code != usageExitCode {
			t.Errorf("exit code = %d, want %d; stderr: %s", got.code, usageExitCode, stderr.String())
		}
		if !strings.Contains(stderr.String(), envName) || !strings.Contains(stderr.String(), "unset or empty") {
			t.Errorf("stderr = %q, want it to name %s as unset or empty", stderr.String(), envName)
		}
	})

	t.Run("invalid TLS material is refused before readiness", func(t *testing.T) {
		const envName = "POO_TEST_SERVE_TOKEN_BADTLS"
		t.Setenv(envName, "serve-test-token")
		dir := t.TempDir()
		inv := parseServeInvocation(t, "--listen", "127.0.0.1:0", "--token-env", envName,
			"--tls-cert", filepath.Join(dir, "missing-cert.pem"),
			"--tls-key", filepath.Join(dir, "missing-key.pem"),
			"--session-dir", dir)
		var stderr strings.Builder
		got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
		if got.code != operationalExitCode {
			t.Errorf("exit code = %d, want %d", got.code, operationalExitCode)
		}
		if !strings.Contains(stderr.String(), "TLS") {
			t.Errorf("stderr = %q, want it to name the TLS failure", stderr.String())
		}
		if strings.Contains(stderr.String(), "listening on") {
			t.Errorf("the refused service reported readiness: %s", stderr.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "sessions.db")); !os.IsNotExist(err) {
			t.Errorf("the refused service opened its database: %v", err)
		}
	})

	t.Run("non-loopback plaintext is refused", func(t *testing.T) {
		const envName = "POO_TEST_SERVE_TOKEN_PLAINTEXT"
		t.Setenv(envName, "serve-test-token")
		dir := t.TempDir()
		inv := parseServeInvocation(t, "--listen", "0.0.0.0:0", "--token-env", envName, "--session-dir", dir)
		var stderr strings.Builder
		got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
		if got.code != operationalExitCode {
			t.Errorf("exit code = %d, want %d", got.code, operationalExitCode)
		}
		if !strings.Contains(stderr.String(), "loopback only") {
			t.Errorf("stderr = %q, want it to name the loopback rule", stderr.String())
		}
		if strings.Contains(stderr.String(), "listening on") {
			t.Errorf("the refused service reported readiness: %s", stderr.String())
		}
	})

	for _, tc := range []struct {
		name string
		flag string
		path string
	}{
		{name: "tls cert without key", flag: "--tls-cert", path: "cert.pem"},
		{name: "tls key without cert", flag: "--tls-key", path: "key.pem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const envName = "POO_TEST_SERVE_TOKEN_TLS"
			t.Setenv(envName, "serve-test-token")
			dir := t.TempDir()
			inv := parseServeInvocation(t, "--listen", "127.0.0.1:0", "--token-env", envName, tc.flag, filepath.Join(dir, tc.path), "--session-dir", dir)
			var stderr strings.Builder
			got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
			if got.code != usageExitCode {
				t.Errorf("exit code = %d, want %d", got.code, usageExitCode)
			}
			if !strings.Contains(stderr.String(), "--tls-cert") || !strings.Contains(stderr.String(), "--tls-key") {
				t.Errorf("stderr = %q, want it to name both --tls-cert and --tls-key", stderr.String())
			}
			if strings.Contains(stderr.String(), "listening on") {
				t.Errorf("the refused service reported readiness: %s", stderr.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "sessions.db")); !os.IsNotExist(err) {
				t.Errorf("the refused service opened its database: %v", err)
			}
		})
	}
}

func parseServeInvocation(t *testing.T, extra ...string) clicontract.Invocation {
	t.Helper()
	args := append([]string{"sessions", "serve"}, extra...)
	inv, err := clicontract.Parse(pooApp(io.Discard), args)
	if err != nil {
		t.Fatalf("parsing %v: %v", args, err)
	}
	return inv
}
