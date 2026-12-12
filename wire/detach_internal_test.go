package wire

import (
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// The teardown marks every pump retired unconditionally: an attach
// still running when the connection ends can pass a retirement that
// waited for started and start a pump of its own after, so the mark
// does not depend on the pump having started.
func TestDetachAllRetiresUnstartedPumps(t *testing.T) {
	hub := NewHub()
	srv := newServer(Options{Hub: hub})
	srv.liveState = true

	sess, err := core.New(core.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newHubSession(sess, nil, hub, replayBudget{}, time.Minute)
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

	sess, err := core.New(core.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newHubSession(sess, nil, hub, replayBudget{}, time.Minute)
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
