package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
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
	"github.com/sdougbrown/poo/session/remotewire"
)

// readyWriter is a synchronized stderr writer. It keeps what was written
// and signals once the complete listening line has been written. A test
// waits for readiness instead of sleeping.
type readyWriter struct {
	mu      sync.Mutex
	buf     strings.Builder
	ready   chan string
	once    sync.Once
	onReady func(addr string)
}

func newReadyWriter() *readyWriter {
	return newReadyWriterWithHook(nil)
}

func newReadyWriterWithHook(onReady func(addr string)) *readyWriter {
	return &readyWriter{ready: make(chan string, 1), onReady: onReady}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, _ := w.buf.Write(p)
	for _, line := range strings.Split(w.buf.String(), "\n") {
		if addr, ok := strings.CutPrefix(line, "listening on "); ok && addr != "" {
			w.once.Do(func() {
				if w.onReady != nil {
					w.onReady(addr)
				}
				w.ready <- addr
			})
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
		"--credential-env", envName,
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
	if strings.Contains(stderr.String(), "plaintext HTTP exposes") {
		t.Errorf("the loopback service printed the exposure warning: %s", stderr.String())
	}
}

// TestSessionsServeWarnsOnPlaintextOutsideLoopback covers a wildcard
// plaintext listener. The service warns once before the readiness line,
// refuses an unauthenticated request, serves an authenticated one, and
// exits cleanly when cancelled.
func TestSessionsServeWarnsOnPlaintextOutsideLoopback(t *testing.T) {
	const token = "serve-test-token-0b7d"
	const envName = "POO_TEST_SERVE_PLAINTEXT_TOKEN"
	t.Setenv(envName, token)
	dir := t.TempDir()
	inv := parseServeInvocation(t,
		"--listen", "0.0.0.0:0",
		"--credential-env", envName,
		"--session-dir", dir,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := newReadyWriter()
	done := make(chan exit, 1)
	go func() { done <- handleSessionsServe(ctx, inv, io.Discard, stderr) }()

	var addr string
	select {
	case addr = <-stderr.Ready():
	case got := <-done:
		t.Fatalf("the service exited (%d) before readiness: %s", got.code, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("the service never reported readiness: %s", stderr.String())
	}

	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("splitting the listening address %q: %v", addr, err)
	}
	local := net.JoinHostPort("127.0.0.1", port)
	client := &http.Client{Timeout: 5 * time.Second}

	unauthReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+local+"/v1/sessions", nil)
	if err != nil {
		t.Fatalf("building the unauthenticated request: %v", err)
	}
	resp, err := client.Do(unauthReq)
	if err != nil {
		t.Fatalf("sending the unauthenticated request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	authReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+local+"/v1/sessions", nil)
	if err != nil {
		t.Fatalf("building the authenticated request: %v", err)
	}
	authReq.Header.Set(remotewire.AuthorizationHeader, remotewire.BearerPrefix+token)
	resp, err = client.Do(authReq)
	if err != nil {
		t.Fatalf("sending the authenticated request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("authenticated status = %d, want 200", resp.StatusCode)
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

	const warning = "poo sessions serve: warning: plaintext HTTP exposes the bearer token and session data on the network"
	got := stderr.String()
	if strings.Count(got, warning) != 1 {
		t.Errorf("stderr = %q, want exactly one exposure warning", got)
	}
	want := warning + "\nlistening on " + addr + "\n"
	if !strings.Contains(got, want) {
		t.Errorf("stderr = %q, want the warning followed by readiness %q", got, want)
	}
	if strings.Contains(got, token) {
		t.Errorf("the service printed the bearer token: %s", got)
	}
}

// TestSessionsServeRefusesToStartWithoutTheCredentialEnvironment covers the
// startup refusals. A missing, unset or empty credential environment and a
// partial TLS certificate pair both exit with the usage code. Each refusal
// happens before the service listens or opens its database.
func TestSessionsServeRefusesToStartWithoutTheCredentialEnvironment(t *testing.T) {
	t.Run("no credential environment given", func(t *testing.T) {
		dir := t.TempDir()
		settings := filepath.Join(dir, "settings.yaml")
		if err := os.WriteFile(settings, []byte("version: 1\n"), 0o644); err != nil {
			t.Fatalf("writing the settings: %v", err)
		}
		inv := parseServeInvocation(t, "--settings", settings, "--session-dir", dir)
		var stderr strings.Builder
		got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
		if got.code != usageExitCode {
			t.Errorf("exit code = %d, want %d", got.code, usageExitCode)
		}
		want := "poo sessions serve: no credential environment variable: give --credential-env or set session.durable.remote.credential_env\n"
		if stderr.String() != want {
			t.Errorf("stderr = %q, want %q", stderr.String(), want)
		}
		if _, err := os.Stat(filepath.Join(dir, "sessions.db")); !os.IsNotExist(err) {
			t.Errorf("the refused service opened its database: %v", err)
		}
	})

	t.Run("credential environment unset", func(t *testing.T) {
		const envName = "POO_TEST_SERVE_TOKEN_UNSET"
		t.Setenv(envName, "")
		dir := t.TempDir()
		inv := parseServeInvocation(t, "--listen", "127.0.0.1:0", "--credential-env", envName, "--session-dir", dir)
		var stderr strings.Builder
		got := handleSessionsServe(context.Background(), inv, io.Discard, &stderr)
		if got.code != usageExitCode {
			t.Errorf("exit code = %d, want %d", got.code, usageExitCode)
		}
		want := "poo sessions serve: the credential environment variable " + envName + " is unset or empty\n"
		if stderr.String() != want {
			t.Errorf("stderr = %q, want %q", stderr.String(), want)
		}
		if _, err := os.Stat(filepath.Join(dir, "sessions.db")); !os.IsNotExist(err) {
			t.Errorf("the refused service opened its database: %v", err)
		}
	})

	t.Run("credential environment from settings unset", func(t *testing.T) {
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
		inv := parseServeInvocation(t, "--listen", "127.0.0.1:0", "--credential-env", envName,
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
			inv := parseServeInvocation(t, "--listen", "127.0.0.1:0", "--credential-env", envName, tc.flag, filepath.Join(dir, tc.path), "--session-dir", dir)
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

// TestSessionsServeServesTLSWithTheMaterialPreparedBeforeReadiness covers
// the readiness boundary. The certificate files disappear as the listening
// line is written, after the service prepared its serving configuration
// and announced readiness. The service must keep serving the certificate
// it loaded before readiness instead of reopening the files.
func TestSessionsServeServesTLSWithTheMaterialPreparedBeforeReadiness(t *testing.T) {
	const token = "serve-test-token-tls-7c2e"
	const envName = "POO_TEST_SERVE_TLS_TOKEN"
	t.Setenv(envName, token)
	dir := t.TempDir()
	certPath, keyPath, roots := writeServeTestCertificate(t)
	inv := parseServeInvocation(t,
		"--listen", "127.0.0.1:0",
		"--credential-env", envName,
		"--tls-cert", certPath,
		"--tls-key", keyPath,
		"--session-dir", dir,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := newReadyWriterWithHook(func(string) {
		if err := os.Remove(certPath); err != nil {
			t.Errorf("removing the prepared certificate: %v", err)
		}
		if err := os.Remove(keyPath); err != nil {
			t.Errorf("removing the prepared key: %v", err)
		}
	})
	done := make(chan exit, 1)
	go func() { done <- handleSessionsServe(ctx, inv, io.Discard, stderr) }()

	var addr string
	select {
	case addr = <-stderr.Ready():
	case <-time.After(10 * time.Second):
		t.Fatalf("the service never reported readiness: %s", stderr.String())
	}

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		Timeout:   5 * time.Second,
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+addr+"/v1/sessions", nil)
	if err != nil {
		t.Fatalf("building the HTTPS request: %v", err)
	}
	req.Header.Set(remotewire.AuthorizationHeader, remotewire.BearerPrefix+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTPS request after readiness failed: %v; stderr: %s", err, stderr.String())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("HTTPS status after readiness = %d, want 200; stderr: %s", resp.StatusCode, stderr.String())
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
	if strings.Contains(stderr.String(), "plaintext HTTP exposes") {
		t.Errorf("the TLS service printed the exposure warning: %s", stderr.String())
	}
}

func writeServeTestCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a test key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "sessions serve test"},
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

func parseServeInvocation(t *testing.T, extra ...string) clicontract.Invocation {
	t.Helper()
	args := append([]string{"sessions", "serve"}, extra...)
	inv, err := clicontract.Parse(pooApp(io.Discard), args)
	if err != nil {
		t.Fatalf("parsing %v: %v", args, err)
	}
	return inv
}
