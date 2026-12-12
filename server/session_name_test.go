package server_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestASessionIsCreatedNamedAndLoadedNamed covers the factory's name path:
// a create records the name, a rename writes another record, and a load
// reports the latest one.
func TestASessionIsCreatedNamedAndLoadedNamed(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	dir := t.TempDir()

	sess, info, err := srv.Create(ctx, protocol.CreateParams{
		Mode:       "logged",
		SessionDir: dir,
		Name:       "first look",
	}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if got := sess.Name(); got != "first look" {
		t.Errorf("the created session is named %q, want first look", got)
	}
	if info.Name != "first look" {
		t.Errorf("the create result names the session %q, want first look", info.Name)
	}
	if err := sess.SetName(ctx, "second look"); err != nil {
		t.Fatalf("renaming the session: %v", err)
	}
	if got := sess.LiveState().Session.Name; got != "second look" {
		t.Errorf("the live state names the session %q, want second look", got)
	}
	id := sess.ID()
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}

	loaded, loadInfo, err := srv.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: dir}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	defer func() {
		if err := loaded.Close(); err != nil {
			t.Errorf("closing the loaded session: %v", err)
		}
		if err := loadInfo.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()
	if got := loaded.Name(); got != "second look" {
		t.Errorf("the loaded session is named %q, want second look", got)
	}
	if loadInfo.Name != "second look" {
		t.Errorf("the load result names the session %q, want second look", loadInfo.Name)
	}
	if err := loaded.SetName(ctx, ""); err != nil {
		t.Fatalf("clearing the name: %v", err)
	}
	if got := loaded.Name(); got != "" {
		t.Errorf("the cleared session is named %q, want no name", got)
	}
}

// TestACreateRefusesABadName covers the validation's place: a name the log
// cannot hold fails the create before a session exists, and the failure is
// the invalid-input one the wire reports as invalid params.
func TestACreateRefusesABadName(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t, servedSettings(t, search.Name, `{"chat": "chat-model"}`))
	for _, name := range []string{"two\nlines", "bell\x07"} {
		_, _, err := srv.Create(ctx, protocol.CreateParams{
			Mode:       "logged",
			SessionDir: t.TempDir(),
			Name:       name,
		}, wire.FactoryEnv{Client: silentClient{}})
		var invalid *core.ErrInvalidInput
		if !errors.As(err, &invalid) {
			t.Errorf("the name %q failed with %v, want the invalid-input failure", name, err)
		}
	}
}
