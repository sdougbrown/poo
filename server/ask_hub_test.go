package server_test

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// askWait bounds how long a test waits for an ask. The server's ask
// budget is shorter, so an ask that never reaches a client has already
// fallen back by then.
const askWait = 5 * time.Second

// hubClient is one client of a hub server: a real wire.Serve on its own
// pipes, over a shared hub, with a real client connection reading it.
type hubClient struct {
	conn *client.Conn
	// in is the client's end of the request stream.
	in *io.PipeWriter
	// done carries the server's return.
	done chan error
	// closed reports that the connection's own end was closed.
	closed bool
}

// startHubClient starts a connection to the hub and performs the
// handshake with the capability the caller names.
func startHubClient(t *testing.T, srv *server.Server, hub *wire.Hub, answers bool) *hubClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &hubClient{in: inW, done: make(chan error, 1)}
	go func() {
		c.done <- wire.Serve(wire.Options{
			In:      inR,
			Out:     outW,
			Factory: srv,
			Hub:     hub,
			Bounds:  wire.Bounds{AskBudget: 2 * time.Second},
			Build:   protocol.Build{Name: "poo-test", Version: "0.0.1"},
		})
		_ = outW.Close()
	}()
	c.conn = client.Start(outR, inW)
	t.Cleanup(func() {
		c.leave(t)
		_ = outR.Close()
	})
	if err := c.conn.Call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "poo-test",
			Version: "0.0.1",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: answers,
			},
		},
	}, nil); err != nil {
		t.Fatalf("the handshake failed: %v", err)
	}
	return c
}

// create opens a session on the connection and returns its id.
func (c *hubClient) create(t *testing.T, dir string) string {
	t.Helper()
	var info protocol.SessionInfo
	if err := c.conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{
		Mode:       "logged",
		WorkingDir: dir,
		SessionDir: dir,
	}, &info); err != nil {
		t.Fatalf("session/create failed: %v", err)
	}
	if info.SessionID == "" {
		t.Fatal("session/create named no session")
	}
	return info.SessionID
}

// leave closes the connection and waits for the server's side to end.
func (c *hubClient) leave(t *testing.T) {
	t.Helper()
	if c.closed {
		return
	}
	c.closed = true
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		t.Error("wire.Serve did not exit after the client closed")
	}
}

// TestASecondSessionsCreateDoesNotDisableTheFirstSessionsAsks covers the
// hub's session routing: an ask must reach its own session's attached
// client, whatever session was opened last.
//
// Two connections serve the same hub, and each opens its own session.
// The first connection declared permission_answers, so the first
// session's asks can be answered there. Opening the second session must
// neither disable the first session's ask nor route it to the second
// session's client.
func TestASecondSessionsCreateDoesNotDisableTheFirstSessionsAsks(t *testing.T) {
	tests := []struct {
		name string
		// second says a second connection opens a second session.
		second bool
		// answers is what the second connection declares.
		answers bool
		// leave says the second connection is closed after its session
		// is opened.
		leave bool
		close bool
	}{
		{name: "one session"},
		{name: "second client cannot answer", second: true},
		{name: "second client answers", second: true, answers: true},
		{name: "second client leaves", second: true, answers: true, leave: true},
		{name: "second session closes", second: true, answers: true, close: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := wire.NewHub()
			t.Cleanup(func() {
				_ = hub.Close()
				_ = hub.Wait(context.Background())
			})
			dir := t.TempDir()
			srv := servingAskingSessions(t, dir)

			first := startHubClient(t, srv, hub, true)
			firstID := first.create(t, dir)
			if tt.second {
				second := startHubClient(t, srv, hub, tt.answers)
				secondID := second.create(t, dir)
				if tt.close {
					if err := second.conn.Call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: secondID}, nil); err != nil {
						t.Fatalf("session/close failed: %v", err)
					}
				}
				if tt.leave {
					// The second connection ends; its session stays
					// on the hub.
					second.leave(t)
				}
			}

			// A run in the first session calls the side-effecting tool,
			// which the profile's policy asks about. The prompt's answer
			// arrives when the run starts, so the ask is what the test
			// waits for.
			if err := first.conn.Call(protocol.MethodRunPrompt, protocol.PromptParams{
				SessionID: firstID,
				Text:      "call the tool",
			}, nil); err != nil {
				t.Fatalf("run/prompt failed: %v", err)
			}
			ask, ok := awaitAsk(first.conn, askWait)
			if !ok {
				t.Fatal("no permission ask reached the first session's own client after the second session was opened")
			}
			if ask.Params.SessionID != firstID {
				t.Fatalf("the ask names session %q, want the first session %q", ask.Params.SessionID, firstID)
			}
			if err := first.conn.Answer(ask.ID, protocol.AskResult{Decision: protocol.DecisionAllow}); err != nil {
				t.Fatalf("answering the ask: %v", err)
			}
			if !sawToolResult(first.conn, askWait) {
				t.Fatal("the tool the session's own client allowed did not run")
			}
		})
	}
}

// awaitAsk waits for a permission ask on the connection.
func awaitAsk(conn *client.Conn, d time.Duration) (client.Ask, bool) {
	select {
	case ask, ok := <-conn.Asks():
		return ask, ok
	case <-time.After(d):
		return client.Ask{}, false
	}
}

// servingAskingSessions builds a server whose one profile asks about the
// side-effecting tool, with a scripted transport that calls it once.
func servingAskingSessions(t *testing.T, dir string) *server.Server {
	t.Helper()
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "test", Arguments: json.RawMessage(`{}`)}}},
		pootest.Turn{Text: "done", Finish: "stop"},
	)
	srv, err := server.New(server.Options{
		Settings:       servedSettings(t, askingProfile.Name, `{"chat": "chat-model"}`),
		WorkingDir:     dir,
		DefaultProfile: askingProfile.Name,
		Profiles:       []profile.Profile{askingProfile},
		Tools: map[string]config.ToolFactory{
			"test": func(config.ToolOptions) core.Tool { return servedTool{} },
		},
		SessionTools: func(r *config.Runtime) error {
			r.Options.Transport = transport
			return nil
		},
		Build: core.BuildInfo{Name: "poo-test", Version: "0.0.1"},
	})
	if err != nil {
		t.Fatalf("building the server: %v", err)
	}
	return srv
}

// sawToolResult reports whether the connection read a successful tool
// result before the deadline.
func sawToolResult(conn *client.Conn, d time.Duration) bool {
	deadline := time.After(d)
	for {
		select {
		case evt, ok := <-conn.Events():
			if !ok {
				return false
			}
			if evt.Type == string(core.EventToolResult) {
				outcome, _ := evt.Payload["outcome"].(string)
				return outcome == string(core.OutcomeOK)
			}
		case <-deadline:
			return false
		}
	}
}
