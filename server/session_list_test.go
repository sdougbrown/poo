package server_test

import (
	"context"
	"path/filepath"
	"sort"
	"testing"

	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAListPagesTheStoresSessions covers session/list: pages walk the
// store newest id first, the cursor is the last id of the page, and the
// rows carry the name and the open flag.
func TestAListPagesTheStoresSessions(t *testing.T) {
	ctx := context.Background()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	dir := t.TempDir()
	settings.Session.Dir = &dir
	srv := newServer(t, settings)

	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		sess, info, err := srv.Create(ctx, protocol.CreateParams{
			Mode: "logged",
			Name: name,
		}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("creating the session %q: %v", name, err)
		}
		ids = append(ids, sess.ID())
		if err := sess.Close(); err != nil {
			t.Fatalf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Fatalf("releasing the store: %v", err)
		}
	}
	sort.Strings(ids)

	first, err := srv.ListSessions(ctx, protocol.ListParams{Limit: 2})
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(first.Sessions) != 2 || !first.HasMore {
		t.Fatalf("the first page holds %d rows has_more=%v, want 2 and true", len(first.Sessions), first.HasMore)
	}
	if got := first.Sessions[0].SessionID; got != ids[2] {
		t.Errorf("the first row is %q, want the newest %q", got, ids[2])
	}
	if got := first.Sessions[0].Name; got != "three" {
		t.Errorf("the first row is named %q, want three", got)
	}
	if first.Sessions[0].Mode != "logged" || first.Sessions[0].WorkingDir == "" {
		t.Errorf("the row is %+v, want the session's mode and working directory", first.Sessions[0])
	}
	if first.Sessions[0].Open {
		t.Error("a closed session is listed as open")
	}

	second, err := srv.ListSessions(ctx, protocol.ListParams{Limit: 2, Before: first.Sessions[1].SessionID})
	if err != nil {
		t.Fatalf("listing the second page: %v", err)
	}
	if len(second.Sessions) != 1 || second.HasMore {
		t.Fatalf("the second page holds %d rows has_more=%v, want 1 and false", len(second.Sessions), second.HasMore)
	}
	if got := second.Sessions[0].SessionID; got != ids[0] {
		t.Errorf("the second page starts at %q, want the oldest %q", got, ids[0])
	}

	if _, err := srv.ListSessions(ctx, protocol.ListParams{Limit: -1}); err == nil {
		t.Error("a negative limit was accepted")
	}
}

// TestAListOfAMissingStoreIsEmpty covers the directory that does not
// exist yet: the list is empty, and it creates nothing.
func TestAListOfAMissingStoreIsEmpty(t *testing.T) {
	ctx := context.Background()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	missing := filepath.Join(t.TempDir(), "not-there")
	settings.Session.Dir = &missing
	srv := newServer(t, settings)
	got, err := srv.ListSessions(ctx, protocol.ListParams{})
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(got.Sessions) != 0 || got.HasMore {
		t.Errorf("the missing store listed %+v, want an empty page", got)
	}
}
