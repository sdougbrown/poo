package wire

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

func openingForTest(t *testing.T, srv *server) *session {
	t.Helper()
	sess, err := core.New(core.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.hub.Close()
		_ = srv.hub.Wait(context.Background())
	})
	return srv.newEntry(sess, &Info{})
}

func TestOldDeliveryCannotFollowReplayOnTheSameConnection(t *testing.T) {
	srv := newServer(Options{Hub: NewHub()})
	entry := openingForTest(t, srv)
	srv.register(entry)
	old := srv.attachmentOf(entry)
	targets, event, _ := entry.numberEvent(protocol.Event{Type: "test"}, true)
	params := json.RawMessage(`{"session_id":"s1"}`)
	if _, err := srv.sessionDetach(params); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.sessionAttach(protocol.Request{Method: protocol.MethodSessionAttach, Params: params}); err != nil {
		t.Fatal(err)
	}
	if err := announceEvent(srv, targets, entry, event); err != nil {
		t.Fatal(err)
	}
	if queued, _ := srv.offerLiveState(old, 1); queued {
		t.Error("a retired pump queued a hint after reattach")
	}
	srv.out.close()
	line, ok := srv.out.pop()
	var replay protocol.Notification
	if !ok || json.Unmarshal(line, &replay) != nil || replay.Method != protocol.MethodEvent {
		t.Fatalf("missing replay: %s", line)
	}
	if line, ok := srv.out.pop(); ok {
		t.Fatalf("old attachment delivered after replay: %s", line)
	}
}

func TestLoadCannotReattachAnOpeningClosedAfterLookup(t *testing.T) {
	owner := newServer(Options{Hub: NewHub()})
	other := newServer(Options{Hub: owner.hub})
	entry := openingForTest(t, owner)
	owner.register(entry)
	if err := owner.closeSession(entry, sourceCancelClose); err != nil {
		t.Fatal(err)
	}
	req := protocol.Request{Method: protocol.MethodSessionLoad, ID: json.RawMessage(`1`)}
	if _, err := other.joinSession(req, entry, 0); err == nil || err.Data.Code != protocol.DataSessionClosed {
		t.Fatalf("load of the retired opening: %v", err)
	}
	if _, err := other.lookup(entry.id); err == nil || err.Data.Code != protocol.DataSessionNotFound {
		t.Fatal("the retired opening still shadows a reload")
	}
}

func TestHubConnectionRejectsJoinsAfterEOF(t *testing.T) {
	owner := newServer(Options{Hub: NewHub()})
	other := newServer(Options{Hub: owner.hub})
	entry := openingForTest(t, owner)
	owner.register(entry)
	other.detachAll(sourceCancelClose)
	req := protocol.Request{Method: protocol.MethodSessionAttach, Params: json.RawMessage(`{"session_id":"s1"}`)}
	if _, err := other.sessionAttach(req); err == nil || other.servesAttachment(entry) {
		t.Error("an attach dispatched before EOF reopened the connection")
	}
	late := openingForTest(t, other)
	released := false
	late.info.Release = func() error { released = true; return nil }
	if _, err := other.answerNewSession(protocol.Request{}, late, &observer{srv: other}); err == nil || !released {
		t.Error("a factory returning after EOF left a registered opening")
	}
	if got, _ := owner.hub.sessionByID(entry.id); got != entry {
		t.Error("the late opening displaced another connection's session")
	}
}

type conflictingResult struct{ Extension }

func (conflictingResult) ResultFields(string) map[string]any {
	return map[string]any{"session_id": "collision"}
}

func TestFailedOpeningResultStillRecordsEventsForReconnect(t *testing.T) {
	srv := newServer(Options{Hub: NewHub()})
	srv.extension = conflictingResult{}
	entry := openingForTest(t, srv)
	obs := &observer{srv: srv}
	req := protocol.Request{Method: protocol.MethodSessionCreate, ID: json.RawMessage(`1`)}
	if _, err := srv.answerNewSession(req, entry, obs); err == nil || err.Data.Code != protocol.DataInternalError {
		t.Fatalf("opening response: %v", err)
	}
	if err := obs.Observe(core.Event{Name: core.EventFeedStarted, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	other := newServer(Options{Hub: srv.hub})
	req = protocol.Request{Method: protocol.MethodSessionAttach, ID: json.RawMessage(`2`), Params: json.RawMessage(`{"session_id":"s1"}`)}
	if _, err := other.sessionAttach(req); err != nil {
		t.Fatal(err)
	}
	line, _ := other.out.pop()
	var note protocol.Notification
	if json.Unmarshal(line, &note) != nil || note.Method != protocol.MethodEvent {
		t.Fatalf("reconnect missed the opening's event: %s", line)
	}
}

// Teardown also retires an attachment whose pump has not started.
func TestDetachAllRetiresUnstartedPumps(t *testing.T) {
	hub := NewHub()
	srv := newServer(Options{Hub: hub})
	srv.liveState = true

	entry := openingForTest(t, srv)
	srv.register(entry)
	att := srv.attachmentOf(entry)
	if att == nil {
		t.Fatal("the opening holds no attachment")
	}

	// No pump was started; the teardown marks the retirement anyway.
	srv.detachAll("test")
	select {
	case <-att.live.retiring:
	default:
		t.Fatal("the teardown never marked the unstarted pump retired")
	}
}

// A hub connection's teardown retires every live-state pump it started:
// detachAll ends the attachments, and a pump that outlived its
// attachment would wait forever on a session that lives on in the hub.
func TestDetachAllRetiresTheLivePumps(t *testing.T) {
	hub := NewHub()
	srv := newServer(Options{Hub: hub})
	srv.liveState = true

	entry := openingForTest(t, srv)
	srv.register(entry)
	srv.startLivePump(entry)
	att := srv.attachmentOf(entry)
	if att == nil {
		t.Fatal("the opening holds no attachment")
	}

	srv.detachAll("test")

	select {
	case <-att.live.retiring:
	case <-time.After(closeSignalCap):
		t.Fatal("the live pump was never retired")
	}
	select {
	case <-att.live.pumped:
	case <-time.After(closeSignalCap):
		t.Fatal("the live pump never ended")
	}
}
