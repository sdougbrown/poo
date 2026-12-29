package websocket_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/sdougbrown/poo/wire/conformance"
)

func TestWebSocketConformance(t *testing.T) {
	name := "readonly"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../conformance/testdata/readonly")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the conformance binary: %v\n%s", err, out)
	}
	report := conformance.Run(t, conformance.Target{
		Binary:  binary,
		Args:    []string{"--websocket"},
		Profile: "search",
		Env:     []string{"POO_READONLY_ID=conformance"},
		Connect: connect,
	})
	for _, name := range []string{"prompt and stream", "failures", "slow client"} {
		if !slices.Contains(report.Run, name) {
			t.Errorf("conformance did not run %q", name)
		}
	}
}

func connect(t *testing.T, stdout io.Reader) conformance.Connection {
	t.Helper()
	if pipe, ok := stdout.(*os.File); ok {
		_ = pipe.SetReadDeadline(time.Now().Add(10 * time.Second))
	}
	addr, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("reading the WebSocket address: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tr := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err == nil {
			// Limit the receive window so the slow-client flows fill it.
			_ = c.(*net.TCPConn).SetReadBuffer(4096)
		}
		return c, err
	}}
	c, _, err := ws.Dial(ctx, strings.TrimSpace(addr), &ws.DialOptions{HTTPClient: &http.Client{Transport: tr}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(16 << 20)
	auth := `{"jsonrpc":"2.0","id":"auth","method":"poo/authenticate","params":{"scheme":"token","credentials":"conformance"}}`
	if err := c.Write(ctx, ws.MessageText, []byte(auth)); err != nil {
		_ = c.CloseNow()
		t.Fatal(err)
	}
	kind, reply, err := c.Read(ctx)
	if err != nil || kind != ws.MessageText || string(reply) != `{"jsonrpc":"2.0","id":"auth","result":{}}` {
		_ = c.CloseNow()
		t.Fatalf("auth response = %s (%v)", reply, err)
	}
	return wsConn{ctx: t.Context(), Conn: c}
}

type wsConn struct {
	ctx context.Context
	*ws.Conn
}

func (c wsConn) ReadMessage() ([]byte, error) {
	kind, msg, err := c.Read(c.ctx)
	if err == nil && kind != ws.MessageText {
		return nil, io.ErrUnexpectedEOF
	}
	return msg, err
}

func (c wsConn) WriteMessage(msg []byte) error {
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	return c.Write(ctx, ws.MessageText, msg)
}

func (c wsConn) Close() error { return c.Conn.Close(ws.StatusNormalClosure, "") }
