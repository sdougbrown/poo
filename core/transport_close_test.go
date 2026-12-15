package core_test

import (
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

type sessionCloserTransport struct {
	*pootest.Transport
	mu     sync.Mutex
	closed []string
}

func (t *sessionCloserTransport) CloseSession(id string) error {
	t.mu.Lock()
	t.closed = append(t.closed, id)
	t.mu.Unlock()
	return nil
}

func (t *sessionCloserTransport) closedIDs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.closed...)
}

func newSessionCloser() *sessionCloserTransport {
	return &sessionCloserTransport{Transport: pootest.NewTransport()}
}

func TestCloseClosesTheTransportSession(t *testing.T) {
	tr := newSessionCloser()
	side := newSessionCloser()
	s := newTestSession(t, core.Options{
		Transport:     tr,
		SideTransport: side,
		SideModel:     chatModel("side", 100000),
		Tools:         map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:     []string{"echo"},
		Sink:          &recordingSink{},
		SessionID:     "s1",
		Model:         chatModel("main", 100000),
		SystemPrompt:  "the system prompt",
		WorkingDir:    t.TempDir(),
	})
	if err := s.Close(); err != nil {
		t.Fatalf("closing: %v", err)
	}
	for name, closer := range map[string]*sessionCloserTransport{"main": tr, "side": side} {
		if got := closer.closedIDs(); len(got) != 1 || got[0] != "s1" {
			t.Errorf("%s transport closed sessions %v, want [s1]", name, got)
		}
	}
}

func TestReapplyingTheCurrentModelKeepsTheTransport(t *testing.T) {
	oldTransport := &sessionCloserTransport{Transport: pootest.NewTransport(pootest.Turn{Text: "hello"})}
	freshTransport := &sessionCloserTransport{Transport: pootest.NewTransport(pootest.Turn{Text: "fresh"})}
	model := chatModel("same", 100000)
	s := newTestSession(t, core.Options{
		Transport:    oldTransport,
		Tools:        map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:    []string{"echo"},
		Sink:         &recordingSink{},
		SessionID:    "s1",
		Model:        model,
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})
	if _, err := s.SetModel(model, freshTransport); err != nil {
		t.Fatalf("reapplying the model: %v", err)
	}
	if got := oldTransport.closedIDs(); len(got) != 0 {
		t.Errorf("old transport closed sessions %v, want none", got)
	}
	if got := freshTransport.closedIDs(); len(got) != 0 {
		t.Errorf("fresh transport closed sessions %v, want none", got)
	}
	runSession(t, s, "hello")
	if got := len(oldTransport.Requests()); got != 1 {
		t.Errorf("old transport served %d requests, want 1", got)
	}
	if got := len(freshTransport.Requests()); got != 0 {
		t.Errorf("fresh transport served %d requests, want 0", got)
	}
}

func TestModelSwitchClosesTheReplacedTransportSession(t *testing.T) {
	oldTransport := newSessionCloser()
	nextTransport := newSessionCloser()
	s := newTestSession(t, core.Options{
		Transport:    oldTransport,
		Tools:        map[string]core.Tool{"echo": &echoTool{}},
		ToolOrder:    []string{"echo"},
		Sink:         &recordingSink{},
		SessionID:    "s1",
		Model:        chatModel("old", 100000),
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})
	if _, err := s.SetModel(chatModel("next", 100000), nextTransport); err != nil {
		t.Fatalf("switching models: %v", err)
	}
	if got := oldTransport.closedIDs(); len(got) != 1 || got[0] != "s1" {
		t.Errorf("old transport closed sessions %v, want [s1]", got)
	}
	if got := nextTransport.closedIDs(); len(got) != 0 {
		t.Errorf("new transport closed sessions %v, want none", got)
	}
}
