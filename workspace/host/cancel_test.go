//go:build linux

package host_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/protocol"
)

func postHostCancel(t *testing.T, client *http.Client, base, callID string) (int, string) {
	t.Helper()
	body, err := protocol.Encode(protocol.CancelRequest{CallID: callID}, protocol.MaxRequestBytes)
	if err != nil {
		t.Fatalf("encoding cancel: %v", err)
	}
	resp, data := rawDo(t, client, base, http.MethodPost, protocol.RouteCancel, body, validAuth())
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, ""
	}
	return resp.StatusCode, decodeError(t, data).Message
}

func dialHostAddress(t *testing.T, address string) net.Conn {
	t.Helper()
	parsed, err := protocol.ParseAddress(address)
	if err != nil {
		t.Fatalf("ParseAddress(%q): %v", address, err)
	}
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial(parsed.Scheme, parsed.Target)
	if err != nil {
		return nil
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func probeHostDial(address string) error {
	parsed, err := protocol.ParseAddress(address)
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).Dial(parsed.Scheme, parsed.Target)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func TestClientDisconnectKillsInFlightProcesses(t *testing.T) {
	h, root, caller := containmentCaller(t)
	writeContainmentHelper(t, root)
	cleanup := registerTokenCleanup(t)

	fields := helperCallFields(t, caller, "sh ./helper.sh parent .")
	body, err := fields.body()
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	conn := dialHostAddress(t, h.Addr())
	if conn == nil {
		t.Fatal("dialing the host failed")
	}
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("setting the connection deadline: %v", err)
	}
	request := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: workspace\r\nAuthorization: %s\r\nContent-Type: %s\r\nAccept: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		protocol.RouteCall, validAuth(), protocol.ContentTypeJSON, protocol.ContentTypeJSON, len(body))
	if _, err := conn.Write(append([]byte(request), body...)); err != nil {
		t.Fatalf("writing the raw call request: %v", err)
	}

	rec := awaitReadyRecord(t, root)
	tokens := helperTokens(t, root, rec, cleanup)

	// Close the connection without sending /v1/cancel. The host derives the
	// call context from the request context, so connection loss cancels it.
	if err := conn.Close(); err != nil {
		t.Fatalf("closing the raw connection: %v", err)
	}
	waitTokensGone(t, tokens)

	// The host stays usable after the disconnected call.
	info, _ := json.Marshal(protocol.InfoRequest{Version: protocol.Version})
	resp, data := rawDo(t, caller.client, caller.base, http.MethodGet, protocol.RouteInfo, info, validAuth())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("host info after disconnect status = %d, body %s", resp.StatusCode, data)
	}
}

func TestHostShutdownKillsInFlightProcesses(t *testing.T) {
	t.Run("cancels in-flight tree and drains teardown", func(t *testing.T) {
		h, root, caller := containmentCaller(t)
		writeContainmentHelper(t, root)
		cleanup := registerTokenCleanup(t)
		replies := startHostCall(t, caller, helperCallFields(t, caller, "sh ./helper.sh parent ."))
		rec := awaitReadyRecord(t, root)
		tokens := helperTokens(t, root, rec, cleanup)

		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		if err := h.Close(closeCtx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reply := awaitReply(t, replies, 5*time.Second)
		parsed := parseCallReply(t, reply.status, reply.data, reply.err)
		if parsed.status != http.StatusOK || !parsed.result.IsError {
			t.Fatalf("shutdown reply = %+v, want a cancelled tool error", parsed)
		}
		waitTokensGone(t, tokens)

		parsedAddr, err := protocol.ParseAddress(h.Addr())
		if err != nil {
			t.Fatal(err)
		}
		if parsedAddr.Scheme == "unix" {
			if _, err := os.Lstat(parsedAddr.Target); !os.IsNotExist(err) {
				t.Fatalf("owned socket still exists after Close: %v", err)
			}
		}
	})

	t.Run("stops admission before a request starts", func(t *testing.T) {
		root := canonicalDir(t)
		h, addr := startHost(t, hostConfig(t, root))
		client := rawHTTPClient(t, addr)
		base := httpBase(t, addr)
		caller := newCaller(t, client, base, "")

		body, err := callFields{
			Workspace:    "ws",
			Tool:         "read",
			Arguments:    argsJSON(t, map[string]any{"path": "x"}),
			ExpectedRoot: caller.expectedRoot,
			CallID:       "admission",
		}.body()
		if err != nil {
			t.Fatalf("marshal call: %v", err)
		}
		conn := dialHostAddress(t, addr)
		if conn == nil {
			t.Fatal("dialing the host failed")
		}
		if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Fatalf("setting the connection deadline: %v", err)
		}
		header := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: workspace\r\nAuthorization: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
			protocol.RouteCall, validAuth(), protocol.ContentTypeJSON, len(body))
		if _, err := conn.Write([]byte(header)); err != nil {
			t.Fatalf("writing the call headers: %v", err)
		}
		reader := bufio.NewReader(conn)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("reading the interim response: %v", err)
			}
			if strings.Contains(line, "100") {
				for {
					line, err = reader.ReadString('\n')
					if err != nil {
						t.Fatalf("reading the interim headers: %v", err)
					}
					if line == "\r\n" {
						break
					}
				}
				break
			}
		}
		split := len(body) / 2
		if _, err := conn.Write(body[:split]); err != nil {
			t.Fatalf("writing the first half of the call body: %v", err)
		}

		closed := make(chan error, 1)
		go func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer closeCancel()
			closed <- h.Close(closeCtx)
		}()

		// The listener closes when shutdown begins, after admission stopped.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if err := probeHostDial(addr); err != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("host listener stayed open after Close began")
			}
			time.Sleep(5 * time.Millisecond)
		}

		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatalf("refreshing the connection deadline: %v", err)
		}
		if _, err := conn.Write(body[split:]); err != nil {
			t.Fatalf("writing the rest of the call body: %v", err)
		}
		resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
		if err != nil {
			t.Fatalf("reading the refused call response: %v", err)
		}
		data, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("reading the refused call body: %v", readErr)
		}
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("refused call status = %d, want 503, body %s", resp.StatusCode, data)
		}
		if msg := decodeError(t, data).Message; msg != "workspace host: host is shutting down" {
			t.Fatalf("refused call message = %q, want host shutting down", msg)
		}
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not finish after the admitted call was refused")
		}
	})
}

func TestConcurrentRemoteCallsCancelIndependently(t *testing.T) {
	_, root, caller := containmentCaller(t)
	for _, name := range []string{"one", "two"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeContainmentHelper(t, dir)
	}
	cleanupOne := registerTokenCleanup(t)
	cleanupTwo := registerTokenCleanup(t)

	fieldsOne := helperCallFields(t, caller, "sh one/helper.sh parent one", func(f *callFields) { f.CallID = "call-one" })
	fieldsTwo := helperCallFields(t, caller, "sh two/helper.sh parent two", func(f *callFields) { f.CallID = "call-two" })
	repliesOne := startHostCall(t, caller, fieldsOne)
	repliesTwo := startHostCall(t, caller, fieldsTwo)

	recOne := awaitReadyRecord(t, filepath.Join(root, "one"))
	tokensOne := helperTokens(t, filepath.Join(root, "one"), recOne, cleanupOne)
	recTwo := awaitReadyRecord(t, filepath.Join(root, "two"))
	tokensTwo := helperTokens(t, filepath.Join(root, "two"), recTwo, cleanupTwo)

	status, message := postHostCancel(t, caller.client, caller.base, "call-one")
	if status != http.StatusOK {
		t.Fatalf("cancel call-one status = %d, message %q", status, message)
	}
	replyOne := awaitReply(t, repliesOne, 10*time.Second)
	parsedOne := parseCallReply(t, replyOne.status, replyOne.data, replyOne.err)
	if parsedOne.status != http.StatusOK || !parsedOne.result.IsError {
		t.Fatalf("cancelled call reply = %+v, want a cancelled tool error", parsedOne)
	}
	waitTokensGone(t, tokensOne)

	for name, token := range tokensTwo {
		if !tokenLive(token) {
			t.Fatalf("the surviving call's %s descendant died with the cancelled call", name)
		}
	}
	releaseHelper(t, filepath.Join(root, "two"))
	replyTwo := awaitReply(t, repliesTwo, 10*time.Second)
	parsedTwo := parseCallReply(t, replyTwo.status, replyTwo.data, replyTwo.err)
	result := parsedTwo.ok(t)
	if !strings.Contains(result.Text, "partial output before ready") {
		t.Fatalf("surviving call result = %q, want its partial output", result.Text)
	}
	waitTokensGone(t, tokensTwo)
}

func TestHostRejectsDuplicateActiveCallID(t *testing.T) {
	_, root, caller := containmentCaller(t)
	writeContainmentHelper(t, root)
	cleanup := registerTokenCleanup(t)

	first := helperCallFields(t, caller, "sh ./helper.sh parent .", func(f *callFields) { f.CallID = "dup-call" })
	replies := startHostCall(t, caller, first)
	rec := awaitReadyRecord(t, root)
	tokens := helperTokens(t, root, rec, cleanup)

	second := helperCallFields(t, caller, "printf second > second.txt", func(f *callFields) { f.CallID = "dup-call" })
	reply := postCall(t, caller.client, caller.base, second)
	if reply.status != http.StatusConflict {
		t.Fatalf("duplicate call id status = %d, want 409, body %s", reply.status, reply.data)
	}
	if reply.message != "workspace host: call id is already active" {
		t.Fatalf("duplicate call id message = %q", reply.message)
	}
	if _, err := os.Stat(filepath.Join(root, "second.txt")); !os.IsNotExist(err) {
		t.Fatalf("the duplicate call ran a tool: %v", err)
	}
	if !tokenLive(tokens["parent"]) {
		t.Fatal("the first call died when its duplicate was refused")
	}

	releaseHelper(t, root)
	firstReply := awaitReply(t, replies, 10*time.Second)
	result := parseCallReply(t, firstReply.status, firstReply.data, firstReply.err).ok(t)
	if !strings.Contains(result.Text, "partial output before ready") {
		t.Fatalf("first call result = %q", result.Text)
	}
	waitTokensGone(t, tokens)

	deadline := time.Now().Add(5 * time.Second)
	for {
		status, _ := postHostCancel(t, caller.client, caller.base, "dup-call")
		if status == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the completed call stayed registered: cancel status %d", status)
		}
		time.Sleep(5 * time.Millisecond)
	}

	third := helperCallFields(t, caller, "printf third > third.txt", func(f *callFields) { f.CallID = "dup-call" })
	thirdReply := postCall(t, caller.client, caller.base, third)
	parseCallReply(t, thirdReply.status, thirdReply.data, nil).ok(t)
	if got := mustRead(t, filepath.Join(root, "third.txt")); got != "third" {
		t.Fatalf("call after release wrote %q, want third", got)
	}
}

func TestHostServiceUnderContainmentCancellation(t *testing.T) {
	_, root, caller := containmentCaller(t)
	writeContainmentHelper(t, root)
	cleanup := registerTokenCleanup(t)

	fields := helperCallFields(t, caller, "nohup sh ./helper.sh parent .", func(f *callFields) {
		f.CallID = "service-call"
		f.Call = &protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j1", Service: true}
		f.Settings = &protocol.Settings{BashTimeoutNS: 1}
	})
	replies := startHostCall(t, caller, fields)
	rec := awaitReadyRecord(t, root)
	tokens := helperTokens(t, root, rec, cleanup)
	if log := mustRead(t, filepath.Join(root, "nohup.out")); !strings.Contains(log, "partial output before ready") {
		t.Fatalf("service log = %q, want the service output", log)
	}

	status, message := postHostCancel(t, caller.client, caller.base, "service-call")
	if status != http.StatusOK {
		t.Fatalf("cancel service status = %d, message %q", status, message)
	}
	reply := awaitReply(t, replies, 10*time.Second)
	parsed := parseCallReply(t, reply.status, reply.data, reply.err)
	if parsed.status != http.StatusOK || !parsed.result.IsError {
		t.Fatalf("cancelled service reply = %+v, want a cancelled tool error", parsed)
	}
	waitTokensGone(t, tokens)
}

// TestHostCancelsCallRegisteredAfterCancel covers the registration race: a
// cancel for a call still in transit arrives before the call registers, so
// the cancel answers 404. The pending call must not run when its body
// completes, while a healthy call with another id still runs.
func TestHostCancelsCallRegisteredAfterCancel(t *testing.T) {
	root := canonicalDir(t)
	tool := &fakeTool{}
	cfg := hostConfig(t, root)
	cfg.Tools = map[string]core.Tool{"fake": tool}
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	body, err := callFields{
		Workspace:    "ws",
		Tool:         "fake",
		Arguments:    argsJSON(t, map[string]any{}),
		ExpectedRoot: caller.expectedRoot,
		CallID:       "late-call",
	}.body()
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	conn := dialHostAddress(t, addr)
	if conn == nil {
		t.Fatal("dialing the host failed")
	}
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("setting the connection deadline: %v", err)
	}
	header := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: workspace\r\nAuthorization: %s\r\nContent-Type: %s\r\nAccept: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		protocol.RouteCall, validAuth(), protocol.ContentTypeJSON, protocol.ContentTypeJSON, len(body))
	if _, err := conn.Write([]byte(header)); err != nil {
		t.Fatalf("writing the call headers: %v", err)
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the interim response: %v", err)
		}
		if strings.Contains(line, "100") {
			for {
				line, err = reader.ReadString('\n')
				if err != nil {
					t.Fatalf("reading the interim headers: %v", err)
				}
				if line == "\r\n" {
					break
				}
			}
			break
		}
	}
	split := len(body) / 2
	if _, err := conn.Write(body[:split]); err != nil {
		t.Fatalf("writing the first half of the call body: %v", err)
	}
	status, message := postHostCancel(t, caller.client, caller.base, "late-call")
	if status != http.StatusNotFound || message != "workspace host: call not found" {
		t.Fatalf("cancel before registration = %d %q, want 404 call not found", status, message)
	}
	if _, err := conn.Write(body[split:]); err != nil {
		t.Fatalf("writing the rest of the call body: %v", err)
	}
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("reading the late call response: %v", err)
	}
	data, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("reading the late call body: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("late call status = %d, want 200; body %s", resp.StatusCode, data)
	}
	var answer protocol.CallResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
		t.Fatalf("decoding the late call reply %q: %v", data, err)
	}
	if !answer.Result.IsError {
		t.Fatalf("late call result = %+v, want a cancelled error result", answer.Result)
	}
	if tool.prepared.Load() != 0 || tool.called.Load() != 0 {
		t.Fatalf("a call cancelled before registration ran: prepared=%d called=%d", tool.prepared.Load(), tool.called.Load())
	}
	if status, _ := postHostCancel(t, caller.client, caller.base, "late-call"); status != http.StatusNotFound {
		t.Fatalf("repeated cancel after the late call = %d, want 404", status)
	}
	caller.call("fake", map[string]any{}, func(f *callFields) { f.CallID = "healthy-call" }).ok(t)
	if tool.called.Load() != 1 {
		t.Fatalf("healthy call count = %d, want 1", tool.called.Load())
	}
}
