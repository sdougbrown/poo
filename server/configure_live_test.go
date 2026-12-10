package server_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/core"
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

	configured, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models:    &protocol.ModelRoles{Chat: "sharp-model"},
		Reasoning: "medium",
	})
	if err != nil {
		t.Fatalf("combined configure failed: %v", err)
	}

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
	if !errors.Is(err, core.ErrUnknownModel) {
		t.Fatalf("server.Configure error = %v, want %v", err, core.ErrUnknownModel)
	}
	after := sess.LiveState()
	if after.Rev != before.Rev+1 {
		t.Errorf("rev = %d, want %d (exactly one revision)", after.Rev, before.Rev+1)
	}
	if after.Model.Chat != "sharp-model" {
		t.Errorf("model.chat = %q, want sharp-model", after.Model.Chat)
	}
	if after.Model.Reasoning != "" {
		t.Errorf("live model.reasoning = %q, want empty (medium must not apply)", after.Model.Reasoning)
	}
	if got := sess.ReasoningLevel(); got != "" {
		t.Errorf("ReasoningLevel() = %q, want empty (medium must not apply)", got)
	}
	var changedEvents []core.Event
	for _, ev := range sess.Events() {
		if ev.Name == core.EventModelsChanged {
			changedEvents = append(changedEvents, ev)
		}
	}
	if len(changedEvents) != 1 {
		t.Fatalf("models_changed events = %d, want 1", len(changedEvents))
	}
	if changedEvents[0].Payload["from"] != "chat-model" || changedEvents[0].Payload["to"] != "sharp-model" {
		t.Errorf("models_changed payload = %+v, want from=chat-model to=sharp-model", changedEvents[0].Payload)
	}
}

// TestServerLoadSetsHistoryBeforeSeq verifies that Server.Load captures
// Info.HistoryBeforeSeq as one past the highest recorded sequence number.
func TestServerLoadSetsHistoryBeforeSeq(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t, reasonedSettings(t))
	if !srv.Capabilities().LiveState {
		t.Fatal("Server.Capabilities().LiveState = false, want true")
	}

	dir := t.TempDir()
	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	sessionID := sess.ID()

	// Write a record beyond session.created so loaded.Records has multiple
	// sequence numbers.
	if _, err := srv.Configure(ctx, sess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{Chat: "sharp-model"},
	}); err != nil {
		t.Fatalf("configuring chat model: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing session: %v", err)
	}
	var firstMax int64
	for _, rec := range info.Records() {
		if seq := rec.Meta().Seq; seq > firstMax {
			firstMax = seq
		}
	}
	if firstMax < 2 {
		t.Fatalf("first opening max seq = %d, want >= 2", firstMax)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing store: %v", err)
	}
	loadedSess, loadInfo, err := srv.Load(ctx, protocol.LoadParams{
		SessionID:  sessionID,
		SessionDir: dir,
	}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("loading session: %v", err)
	}
	defer func() {
		if err := loadedSess.Close(); err != nil {
			t.Errorf("closing loaded session: %v", err)
		}
		if err := loadInfo.Release(); err != nil {
			t.Errorf("releasing loaded store: %v", err)
		}
	}()

	// Append a record in the new opening: HistoryBeforeSeq is the boundary of
	// the opening before it, not one past the records the loaded session holds
	// now.
	if _, err := srv.Configure(ctx, loadedSess, protocol.ConfigureParams{
		Models: &protocol.ModelRoles{Chat: "chat-model"},
	}); err != nil {
		t.Fatalf("configuring loaded session: %v", err)
	}
	if loadInfo.HistoryBeforeSeq != firstMax+1 {
		t.Fatalf("load Info.HistoryBeforeSeq = %d, want %d (firstMax + 1)", loadInfo.HistoryBeforeSeq, firstMax+1)
	}
}
