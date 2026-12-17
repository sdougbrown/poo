package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAModelsChangedWakeRereadsTheCatalog covers the hostless mode's catalog
// change: the server replaced the catalog with one its own probe found, and the
// interface reads it again without asking the endpoints to probe, so the model a
// picker offers is the one the server holds now.
func TestAModelsChangedWakeRereadsTheCatalog(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), models: []protocol.ModelInfo{
		{Name: "gemma4", Ops: []string{"chat"}},
	}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	server.setModels([]protocol.ModelInfo{
		{Name: "gemma4", Ops: []string{"chat"}},
		{Name: "fresh", Ops: []string{"chat"}},
	})
	server.notifyModelsChanged()

	cmd := feed(m, modelsWakeMsg{})
	if cmd == nil {
		t.Fatal("the catalog change asked for no read")
	}
	// The wake asks for two things: the next read off the connection, and the
	// catalog. Only the second answers a message this test wants, and the
	// first parks on the connection's next notification.
	m.Update(nextCatalogRead(t, cmd))

	if _, ok := m.state.Catalog["fresh"]; !ok {
		t.Fatalf("the reread did not reach the state: %+v", m.state.Catalog)
	}
	server.mu.Lock()
	refreshes := server.modelRefreshes
	server.mu.Unlock()
	if refreshes != 0 {
		t.Errorf("the reread asked the endpoints to probe %d time(s), want none", refreshes)
	}

	press(t, m, "ctrl+p")
	typeText(t, m, "model")
	press(t, m, "enter")
	if frame := screenText(m); !strings.Contains(frame, "fresh") {
		t.Errorf("the picker does not offer the reread's model:\n%s", frame)
	}
}

// TestAHostIgnoresTheModelsChangedWake covers the state's one answer in host
// mode: the catalog the frame draws arrives through the view's updates, so the
// wake reads nothing — a read would be a second, competing answer to what the
// catalog holds.
func TestAHostIgnoresTheModelsChangedWake(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: hostSnapshot(state, nil)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	server.mu.Lock()
	before := server.modelAsks
	server.mu.Unlock()
	cmd := feed(m, modelsWakeMsg{})
	server.notifyModelsChanged()
	next := make(chan tea.Msg, 1)
	go func() { next <- cmd() }()
	select {
	case msg := <-next:
		if _, ok := msg.(modelsWakeMsg); !ok {
			t.Fatalf("host command returned %T instead of waiting for the next notification", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host missed the next notification")
	}

	server.mu.Lock()
	defer server.mu.Unlock()
	if server.modelAsks != before {
		t.Errorf("the host-mode wake read the catalog %d time(s)", server.modelAsks-before)
	}
}

// TestAStartupCatalogChangeShowsTheServerCatalog covers a change announced while
// the session was opening: the catalog the interface holds afterwards is the one
// the server lists, and no probe was made for it.
func TestAStartupCatalogChangeShowsTheServerCatalog(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), changedAtStartup: []protocol.ModelInfo{
		{Name: "gemma4", Ops: []string{"chat"}},
		{Name: "fresh", Ops: []string{"chat"}},
	}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	if _, ok := m.state.Catalog["fresh"]; !ok {
		t.Errorf("the interface does not hold the server's catalog: %+v", m.state.Catalog)
	}
	server.mu.Lock()
	refreshes := server.modelRefreshes
	server.mu.Unlock()
	if refreshes != 0 {
		t.Errorf("the interface asked the endpoints to probe %d time(s), want none", refreshes)
	}
}

// nextCatalogRead runs a command and its batch until the catalog read's answer
// comes back, and returns it.
func nextCatalogRead(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	pending := []tea.Cmd{cmd}
	deadline := time.After(10 * time.Second)
	for len(pending) > 0 {
		next := pending[0]
		pending = pending[1:]
		done := make(chan tea.Msg, 1)
		go func() { done <- next() }()
		select {
		case msg := <-done:
			switch msg := msg.(type) {
			case tea.BatchMsg:
				pending = append(pending, msg...)
			case catalogReadMsg:
				return msg
			}
		case <-deadline:
			t.Fatal("the catalog read never answered")
		}
	}
	t.Fatal("the catalog read asked for nothing")
	return nil
}
