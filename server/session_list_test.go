package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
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

	// The id is a ULID with no monotonic counter, so ids made in one
	// millisecond sort arbitrarily: the name is read by id, never by
	// creation order.
	names := map[string]string{}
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
		names[sess.ID()] = name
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
	if got, want := first.Sessions[0].Name, names[first.Sessions[0].SessionID]; got != want {
		t.Errorf("the first row is named %q, want %q", got, want)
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

// TestAListInTheEphemeralModeIsRefused covers the mode that serves no
// recorded session: the list says so, as the load does, instead of
// answering an empty page that looks like an empty store.
func TestAListInTheEphemeralModeIsRefused(t *testing.T) {
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	mode := "ephemeral"
	settings.Session.Mode = &mode
	srv := newServer(t, settings)
	_, err := srv.ListSessions(context.Background(), protocol.ListParams{})
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != "unsupported" {
		t.Fatalf("the list in the ephemeral mode failed with %v, want the unsupported refusal", err)
	}
}

// TestAListNamesTheLastSettledRun covers the settle fields a list row
// carries: a session whose run settled names the run, its reason and
// its settle time, and a session that never ran names none — the row's
// JSON omits the empty fields and carries the settled ones.
func TestAListNamesTheLastSettledRun(t *testing.T) {
	ctx := context.Background()
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	dir := t.TempDir()
	settings.Session.Dir = &dir
	srv := newServer(t, settings)

	// The settled session: a real run over the scripted transport,
	// which stops on its own.
	settled, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "logged", Name: "settled"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the settled session: %v", err)
	}
	settledID := settled.ID()
	transport := pootest.NewTransport(pootest.Turn{Text: "done", Finish: "stop"})
	model := core.ModelInfo{
		Name:         "chat-model",
		ModelID:      "chat-model",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		Inputs:       []core.Modality{core.ModalityText},
		ContextLimit: 32768,
		Tools:        core.ToolCalling{Mode: core.ToolsNative},
	}
	if _, err := settled.SetModel(model, transport); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	runID, err := settled.Prompt(ctx, "hi")
	if err != nil {
		t.Fatalf("the prompt failed: %v", err)
	}
	if _, err := settled.Wait(ctx); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if err := settled.Close(); err != nil {
		t.Fatalf("closing the settled session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the settled store: %v", err)
	}

	// The never-settled session: created and closed, with no run.
	plain, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "logged", Name: "plain"}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the plain session: %v", err)
	}
	plainID := plain.ID()
	if err := plain.Close(); err != nil {
		t.Fatalf("closing the plain session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the plain store: %v", err)
	}

	rows, err := srv.ListSessions(ctx, protocol.ListParams{Limit: protocol.DefaultSessionListLimit})
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	byID := map[string]protocol.SessionRow{}
	for _, row := range rows.Sessions {
		byID[row.SessionID] = row
	}
	settledRow, ok := byID[settledID]
	if !ok {
		t.Fatalf("the list holds no row for the settled session")
	}
	plainRow, ok := byID[plainID]
	if !ok {
		t.Fatalf("the list holds no row for the plain session")
	}

	// The settled row names the run, its reason and its settle time.
	if settledRow.LastRunID != runID {
		t.Errorf("the settled row names the run %q, want %q", settledRow.LastRunID, runID)
	}
	if settledRow.LastReason != "end_turn" {
		t.Errorf("the settled row names the reason %q, want end_turn", settledRow.LastReason)
	}
	if settledRow.LastSettledAt == "" {
		t.Error("the settled row names no settle time")
	} else if _, err := time.Parse(time.RFC3339Nano, settledRow.LastSettledAt); err != nil {
		t.Errorf("the settle time %q is not RFC 3339: %v", settledRow.LastSettledAt, err)
	}

	// The never-settled row names none.
	if plainRow.LastRunID != "" {
		t.Errorf("the plain row names the run %q, want none", plainRow.LastRunID)
	}
	if plainRow.LastReason != "" {
		t.Errorf("the plain row names the reason %q, want none", plainRow.LastReason)
	}
	if plainRow.LastSettledAt != "" {
		t.Errorf("the plain row names the time %q, want none", plainRow.LastSettledAt)
	}

	// The wire omits the empty fields and carries the settled ones.
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("encoding the list: %v", err)
	}
	var decoded struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decoding the list: %v", err)
	}
	byJSONID := map[string]map[string]any{}
	for _, row := range decoded.Sessions {
		if id, ok := row["session_id"].(string); ok {
			byJSONID[id] = row
		}
	}
	settledJSON, ok := byJSONID[settledID]
	if !ok {
		t.Fatalf("the encoded list holds no row for the settled session")
	}
	if got := settledJSON["last_run_id"]; got != runID {
		t.Errorf("the encoded settled row names the run %v, want %q", got, runID)
	}
	if got := settledJSON["last_reason"]; got != "end_turn" {
		t.Errorf("the encoded settled row names the reason %v, want end_turn", got)
	}
	if got, ok := settledJSON["last_settled_at"].(string); !ok || got != settledRow.LastSettledAt {
		t.Errorf("the encoded settled row names the time %v, want %q", got, settledRow.LastSettledAt)
	}
	plainJSON, ok := byJSONID[plainID]
	if !ok {
		t.Fatalf("the encoded list holds no row for the plain session")
	}
	for _, key := range []string{"last_run_id", "last_reason", "last_settled_at"} {
		if _, present := plainJSON[key]; present {
			t.Errorf("the encoded plain row carries %s for a session that never settled", key)
		}
	}
}
