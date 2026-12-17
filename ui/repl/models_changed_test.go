package repl

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// waitModelsAsks waits until the client has made want models/list calls. The
// wait blocks on the server's own signal, so it ends on the request's arrival
// instead of a poll.
func waitModelsAsks(t *testing.T, server *fakeServer, want int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		changed := server.changed()
		server.mu.Lock()
		got := server.modelsAsks
		server.mu.Unlock()
		if got >= want {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("the client made %d models/list calls, want %d", got, want)
		}
	}
}

// TestASessionWithoutACatalogChangeReadsTheListOnce covers the reads the repl
// already made: a session the server never says changed makes one listing, so
// the notification is what adds a read and nothing polls for one.
func TestASessionWithoutACatalogChangeReadsTheListOnce(t *testing.T) {
	server := &fakeServer{t: t}
	startReplServer(t, "/model\n/quit\n", server)

	server.mu.Lock()
	defer server.mu.Unlock()
	if server.modelsAsks != 1 {
		t.Errorf("the client made %d models/list calls, want the opening's one", server.modelsAsks)
	}
	if server.refreshes != 0 {
		t.Errorf("the client asked the endpoints to probe %d time(s), want none", server.refreshes)
	}
}

// TestAModelsChangedDuringStartupShowsTheServerCatalog covers the notification
// the server queues behind the handshake answer: the probe its own startup
// discovery ran replaced the catalog while the repl was opening, so the listing
// the repl ends up with is the server's, and no probe was made for it.
func TestAModelsChangedDuringStartupShowsTheServerCatalog(t *testing.T) {
	server := &fakeServer{t: t, changedAtStartup: []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
		{name: "fresh", modelID: "fresh", window: 8192, levels: []string{"off"}, ops: []string{"chat"}},
	}}

	out, typeLine, code := startTypedRepl(t, server)
	typeLine("/model\n")
	waitFor(t, out, "fresh")

	server.mu.Lock()
	refreshes := server.refreshes
	server.mu.Unlock()
	if refreshes != 0 {
		t.Errorf("the client asked the endpoints to probe %d time(s), want none", refreshes)
	}

	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}
}

// TestAModelsChangedAfterStartupRereadsTheCatalog covers the notification a
// running session receives: the repl reads the catalog once more, without
// asking the endpoints to probe again, and what the read named is what the
// listing offers.
func TestAModelsChangedAfterStartupRereadsTheCatalog(t *testing.T) {
	server := &fakeServer{t: t}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
	}

	out, typeLine, code := startTypedRepl(t, server)
	waitModelsAsks(t, server, 1)

	server.notifyModelsChanged([]fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
		{name: "fresh", modelID: "fresh", window: 8192, levels: []string{"off"}, ops: []string{"chat"}},
	})
	waitModelsAsks(t, server, 2)
	typeLine("/model\n")
	waitFor(t, out, "fresh")

	server.mu.Lock()
	refreshes := server.refreshes
	server.mu.Unlock()
	if refreshes != 0 {
		t.Errorf("the reread asked the endpoints to probe %d time(s), want none", refreshes)
	}

	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}
}

// TestAModelsChangedRereadReplacesTheCatalog covers the reread's shape: the
// answer replaces the held catalog rather than merging into it, so a model the
// server dropped stops being one a session can switch to.
func TestAModelsChangedRereadReplacesTheCatalog(t *testing.T) {
	server := &fakeServer{t: t}
	server.models = []fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
		{name: "gone", modelID: "gone", window: 8192, levels: []string{"off"}, ops: []string{"chat"}},
	}

	out, typeLine, code := startTypedRepl(t, server)
	waitModelsAsks(t, server, 1)

	server.notifyModelsChanged([]fakeModel{
		{name: "gemma4", modelID: "gemma4", window: 262144, levels: []string{"off", "low", "high"}},
	})
	waitModelsAsks(t, server, 2)
	typeLine("/model\n")
	waitFor(t, out, "1. gemma4")

	if drawn := ansi.Strip(out.String()); strings.Contains(drawn, "gone") {
		t.Errorf("the reread kept a model the server dropped:\n%s", drawn)
	}

	typeLine("/quit\n")
	if got := <-code; got != 0 {
		t.Fatalf("the repl exited %d, want 0", got)
	}
}
