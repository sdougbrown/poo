package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDefaultServerSocket(t *testing.T) {
	root := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	abs := func(parts ...string) string {
		return filepath.Join(append([]string{root}, parts...)...)
	}
	home := abs("home", "test")
	env := map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"XDG_RUNTIME_DIR": abs("run", "test"),
		EnvServer:         "unix://" + abs("env"),
	}
	lookup := func(key string) (string, bool) { v, ok := env[key]; return v, ok }
	check := func(configured, want string) {
		t.Helper()
		if got, err := DefaultServerSocket(lookup, configured); err != nil || got != want {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	}
	configured := abs("configured")
	check(configured, abs("env"))
	env[EnvServer] = ""
	check(configured, configured)
	fallback := filepath.Join(home, ".local", "state", "poo", "server.sock")
	if runtime.GOOS == "linux" {
		check("", filepath.Join(abs("run", "test"), "poo", "server.sock"))
	} else {
		check("", fallback)
	}
	env["XDG_RUNTIME_DIR"] = "relative"
	check("", fallback)
	env[EnvServer] = "bad"
	if _, err := DefaultServerSocket(lookup, configured); err == nil {
		t.Fatal("invalid override ignored")
	}
}

func TestValidateSocketPath(t *testing.T) {
	root := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	sep := string(filepath.Separator)
	abs := func(parts ...string) string {
		return filepath.Join(append([]string{root}, parts...)...)
	}
	tooLong := root + strings.Repeat("x", MaxUnixSocketPathLen-len(root)+1)
	for _, raw := range []string{
		"", "relative", "unix://relative",
		root + "a" + sep + ".." + sep + "b",
		root + "a" + sep + "..",
		root + "a" + sep + ".. " + sep + "b",
		root + "a" + sep + "..." + sep + "b",
		root + "a" + sep + ". " + sep + "b",
		`C:\dir\.. \escape.sock`,
		`C:\dir\...\escape.sock`,
		root + "a\x00b",
		tooLong,
	} {
		if _, err := ValidateSocketPath(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, path := range []string{abs("run", "s"), abs("run", "a..b"), root + strings.Repeat("é", (MaxUnixSocketPathLen-len(root))/2)} {
		if got, err := ValidateSocketPath("unix://" + path); err != nil || got != path {
			t.Errorf("got %q, %v; want %q", got, err, path)
		}
	}
}

func socketPath(t *testing.T) string {
	t.Helper()
	// Keep the test name out of the path: sun_path has a fixed byte limit.
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func listenSocket(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func TestDialErrors(t *testing.T) {
	path := socketPath(t)
	check := func(ctx context.Context, want error) {
		t.Helper()
		_, _, wait, err := Dial(ctx, path)
		if err == nil {
			wait()
		}
		if !errors.Is(err, want) {
			t.Errorf("got %v, want %v", err, want)
		}
	}
	check(t.Context(), ErrServerNotRunning)
	ln := listenSocket(t, path)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(ctx, context.Canceled)
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	check(t.Context(), ErrServerNotRunning)
}

func TestDialHalfClose(t *testing.T) {
	path := socketPath(t)
	ln := listenSocket(t, path)
	w, r, wait, err := Dial(t.Context(), "unix://"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer wait()
	peer, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c := Start(r, w)
	done := make(chan error, 1)
	var result string
	go func() { done <- c.Call("ping", nil, &result) }()
	var req struct {
		ID     json.RawMessage
		Method string
	}
	input := bufio.NewReader(peer)
	line, err := input.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(line, &req); err != nil || req.Method != "ping" {
		t.Fatalf("request %+v: %v", req, err)
	}
	for range 2 {
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Reply only after EOF, so a full close would lose the response.
	if _, err := input.ReadByte(); err != io.EOF {
		t.Fatalf("expected EOF: %v", err)
	}
	if _, err := fmt.Fprintf(peer, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":\"pong\"}\n", req.ID); err != nil {
		t.Fatal(err)
	}
	if err := peer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || result != "pong" {
			t.Fatalf("response %q: %v", result, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no reply after half-close")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- wait() }()
	if err := wait(); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}
