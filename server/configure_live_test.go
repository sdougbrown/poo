package server_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestConfigurePublishesOnce covers a combined model and reasoning change
// through server.Configure: the session publishes exactly one new live-state
// revision, and no reader ever observes the intermediate reset level.
func TestConfigurePublishesOnce(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t, reasonedSettings(t))
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing store: %v", err)
		}
	}()

	if _, err := srv.Configure(ctx, sess, protocol.ConfigureParams{Reasoning: "high"}); err != nil {
		t.Fatalf("setting initial reasoning high: %v", err)
	}
	before := sess.LiveState()

	// Watch every revision published while Configure runs so an intermediate
	// reset to "off" cannot slip past unnoticed.
	stop := make(chan struct{})
	seen := make(chan []poo.LiveState, 1)
	go func() {
		var states []poo.LiveState
		for {
			rev, ch := sess.LiveStateChanged()
			if rev > before.Rev {
				snap := sess.LiveState()
				if len(states) == 0 || states[len(states)-1].Rev != snap.Rev {
					states = append(states, snap)
				}
			}
			select {
			case <-ch:
			case <-stop:
				seen <- states
				return
			}
		}
	}()

	configured, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models:    &protocol.ModelRoles{Chat: "sharp-model"},
		Reasoning: "medium",
	})
	if err != nil {
		close(stop)
		<-seen
		t.Fatalf("combined configure failed: %v", err)
	}
	close(stop)
	observed := <-seen

	after := sess.LiveState()
	if after.Rev != before.Rev+1 {
		t.Fatalf("combined configure advanced rev from %d to %d, want %d (exactly one revision)",
			before.Rev, after.Rev, before.Rev+1)
	}
	if configured.Models.Chat != "sharp-model" || configured.Reasoning != "medium" {
		t.Errorf("configure result = %+v, want chat=sharp-model reasoning=medium", configured)
	}
	if after.Model.Chat != "sharp-model" || after.Model.Reasoning != "medium" {
		t.Errorf("live state model = %+v, want chat=sharp-model reasoning=medium", after.Model)
	}
	for _, snap := range observed {
		if snap.Model.Reasoning == "off" {
			t.Errorf("observed intermediate reset reasoning %q at rev %d", snap.Model.Reasoning, snap.Rev)
		}
	}

	// A no-op configure publishes no new revision.
	if _, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models:    &protocol.ModelRoles{Chat: "sharp-model"},
		Reasoning: "medium",
	}); err != nil {
		t.Fatalf("no-op configure failed: %v", err)
	}
	if got := sess.LiveState().Rev; got != after.Rev {
		t.Errorf("no-op configure advanced rev from %d to %d", after.Rev, got)
	}
}

// TestServerConfigurePartialFailurePublishesAppliedPrefix covers D7 through
// server.Configure: when chat is valid and decider fails preparation, the chat
// switch stays applied, models_changed is emitted, the error is returned, and
// exactly one revision is published.
func TestServerConfigurePartialFailurePublishesAppliedPrefix(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t, reasonedSettings(t))
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: t.TempDir(),
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing store: %v", err)
		}
	}()

	before := sess.LiveState()
	_, err = srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{
			Chat:    "sharp-model",
			Decider: "no-such-decider",
		},
		Reasoning: "medium",
	})
	if err == nil {
		t.Fatal("server.Configure succeeded with unknown decider, want error")
	}
	after := sess.LiveState()
	if after.Rev != before.Rev+1 {
		t.Errorf("rev = %d, want %d (exactly one revision)", after.Rev, before.Rev+1)
	}
	if after.Model.Chat != "sharp-model" {
		t.Errorf("model.chat = %q, want sharp-model", after.Model.Chat)
	}
	var changed int
	for _, ev := range sess.Events() {
		if ev.Name == poo.EventModelsChanged {
			changed++
		}
	}
	if changed != 1 {
		t.Errorf("models_changed events = %d, want 1", changed)
	}
}
