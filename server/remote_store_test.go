package server_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remote"
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

const serverRemoteToken = "server-remote-token"

type serverRemoteService struct {
	svc      *sqlite.Service
	srv      *httptest.Server
	url      string
	requests atomic.Int64
}

func newServerRemoteService(t *testing.T) *serverRemoteService {
	t.Helper()
	svc, err := sqlite.NewService(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatalf("opening the sqlite service: %v", err)
	}
	handler, err := remoteserve.New(svc, serverRemoteToken)
	if err != nil {
		t.Fatalf("building the remote service: %v", err)
	}
	r := &serverRemoteService{svc: svc}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.requests.Add(1)
		handler.Handler().ServeHTTP(w, req)
	}))
	r.srv = ts
	r.url = ts.URL
	t.Cleanup(func() {
		ts.Close()
		_ = svc.Close()
	})
	return r
}

func closedServerRemoteURL(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := ts.URL
	ts.Close()
	return url
}

// registerServerRemoteBackend registers a dir-less test backend under name
// that opens the remote client at the settings' URL and token environment
// variable.
func registerServerRemoteBackend(t *testing.T, name string) {
	t.Helper()
	if err := config.RegisterDirlessStoreBackend(name, func(_ string, settings config.DurableSettings, build core.BuildInfo) (session.Store, error) {
		token := os.Getenv(settings.RemoteTokenEnv)
		if token == "" {
			return nil, &config.Error{
				Code:    config.CodeInvalid,
				Field:   "session.durable.remote.token_env",
				Message: "the environment variable " + settings.RemoteTokenEnv + " is unset or empty",
			}
		}
		return remote.New(settings.RemoteURL, token,
			remote.WithBuild(build),
			remote.WithLeaseOptions(session.LeaseOptions{TTL: settings.LeaseTTL}),
			remote.WithDurableOptions(session.DurableOptions{MaxResumptions: settings.MaxResumptions}))
	}); err != nil {
		t.Fatalf("registering the remote backend: %v", err)
	}
}

// remoteServerSettings is the served durable settings with the named store
// backend and the service URL and token environment variable.
func remoteServerSettings(t *testing.T, storeName, url, tokenEnv string) *config.Settings {
	t.Helper()
	settings := durableServedSettings(t, search.Name, "sqlite")
	*settings.Session.Durable.Store = storeName
	u := url
	e := tokenEnv
	settings.Session.Durable.Remote.URL = &u
	settings.Session.Durable.Remote.TokenEnv = &e
	return settings
}

func writeRemoteProjectSettings(t *testing.T, dir, name, url, tokenEnv, durableExtra string) {
	t.Helper()
	extra := ""
	if durableExtra != "" {
		extra = "\n" + durableExtra
	}
	body := fmt.Sprintf(`version: 1
session:
  mode: durable
  durable:
    store: remote%s
    remote:
      url: %q
      token_env: %q
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  %[3]s: {endpoint: local, model_id: %[3]s, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: %[3]s}
`, extra, url, tokenEnv, name)
	projectFile(t, filepath.Join(dir, ".poo", "settings.yaml"), body)
}

func remoteProject(t *testing.T, name, url, tokenEnv string) string {
	t.Helper()
	dir := repo(t, name)
	writeRemoteProjectSettings(t, dir, name, url, tokenEnv, "")
	return dir
}

func sharedRemoteOptions(t *testing.T, url, tokenEnv string) server.Options {
	t.Helper()
	opts := sharedOptions(t)
	durable := "durable"
	store := "remote"
	opts.Settings.Session.Mode = &durable
	opts.Settings.Session.Durable.Store = &store
	u := url
	e := tokenEnv
	opts.Settings.Session.Durable.Remote.URL = &u
	opts.Settings.Session.Durable.Remote.TokenEnv = &e
	return opts
}

func appendRemoteSettledTurn(t *testing.T, url, token, id, model string) {
	t.Helper()
	store, err := remote.New(url, token,
		remote.WithBuild(core.BuildInfo{Name: "poo-test", Version: "0.0.1"}),
		remote.WithRetryPolicy(remote.RetryPolicy{Attempts: 1}))
	if err != nil {
		t.Fatalf("opening the remote client: %v", err)
	}
	defer store.Close()
	if _, err := store.Load(context.Background(), id); err != nil {
		t.Fatalf("loading the remote session: %v", err)
	}
	for _, rec := range []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: model, ToolsMode: "native"},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
	} {
		if err := store.Append(context.Background(), rec); err != nil {
			t.Fatalf("appending a settled turn: %v", err)
		}
	}
}

func createRemoteGhostSession(t *testing.T, url, token, id string) {
	t.Helper()
	store, err := remote.New(url, token,
		remote.WithBuild(core.BuildInfo{Name: "poo-test", Version: "0.0.1"}),
		remote.WithRetryPolicy(remote.RetryPolicy{Attempts: 1}))
	if err != nil {
		t.Fatalf("opening the remote client: %v", err)
	}
	defer store.Close()
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         "durable",
			WorkingDir:   "/work/" + id,
			Profile:      "ghost",
			Model:        core.SessionModel{ModelID: "chat-model"},
			ContextLimit: 32768,
		},
	}
	if _, err := store.Create(context.Background(), created); err != nil {
		t.Fatalf("creating the ghost session: %v", err)
	}
	for _, rec := range []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: "chat-model", ToolsMode: "native"},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
	} {
		if err := store.Append(context.Background(), rec); err != nil {
			t.Fatalf("appending the ghost turn: %v", err)
		}
	}
}

func sameRecordLines(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func listingIDs(listings []session.Listing) []string {
	ids := make([]string, len(listings))
	for i, listing := range listings {
		ids[i] = listing.ID
	}
	return ids
}

// TestAServedDurableRemoteSessionIsForked covers a non-shared server over
// a dir-less remote backend. A durable session is created and loaded
// through the service and explicit directory hints are ignored. The fork
// lives in the service with lineage naming the source and cut. A failed
// fork discards its copy, and the source records stay untouched.
func TestAServedDurableRemoteSessionIsForked(t *testing.T) {
	const storeName = "server_test_remote_fork"
	registerServerRemoteBackend(t, storeName)
	const envName = "POO_TEST_SERVER_REMOTE_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	svc := newServerRemoteService(t)
	srv := newServer(t, remoteServerSettings(t, storeName, svc.url, envName))
	ctx := context.Background()
	hint := filepath.Join(t.TempDir(), "sessions")

	sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "durable", SessionDir: hint}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if info.SessionDir != "" {
		t.Errorf("the created session's directory is %q, want empty", info.SessionDir)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if err := info.Release(); err != nil {
		t.Fatalf("releasing the store: %v", err)
	}
	if _, err := os.Stat(hint); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the remote create used the local directory hint %s: %v", hint, err)
	}
	appendRemoteSettledTurn(t, svc.url, serverRemoteToken, id, "chat-model")

	source, err := svc.svc.ReadRecordsFrom(ctx, id, 1)
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	if len(source) != 3 {
		t.Fatalf("the source holds %d records, want 3", len(source))
	}
	fork, branch, err := srv.Fork(ctx, protocol.ForkParams{SessionID: id, SessionDir: hint}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("forking the session: %v", err)
	}
	if fork.ID() == id {
		t.Fatal("the fork reused the source id")
	}
	if branch.SessionDir != "" {
		t.Errorf("the fork's directory is %q, want empty", branch.SessionDir)
	}
	forkID := fork.ID()
	if err := fork.Close(); err != nil {
		t.Fatalf("closing the fork: %v", err)
	}
	if err := branch.Release(); err != nil {
		t.Fatalf("releasing the fork's store: %v", err)
	}
	meta, err := svc.svc.Metadata(ctx, forkID)
	if err != nil {
		t.Fatalf("reading the fork's metadata: %v", err)
	}
	if meta.Lineage == nil || meta.Lineage.SessionID != id || meta.Lineage.Seq != int64(len(source)) {
		t.Errorf("the fork's lineage = %+v, want source %s at %d", meta.Lineage, id, len(source))
	}
	forkRecords, err := svc.svc.ReadRecordsFrom(ctx, forkID, 1)
	if err != nil {
		t.Fatalf("reading the fork's records: %v", err)
	}
	if len(forkRecords) != len(source) {
		t.Errorf("the fork holds %d records, want %d", len(forkRecords), len(source))
	}
	after, err := svc.svc.ReadRecordsFrom(ctx, id, 1)
	if err != nil || !sameRecordLines(source, after) {
		t.Errorf("the source records changed across the fork: %v", err)
	}

	list, err := srv.ListSessions(ctx, protocol.ListParams{Limit: 10})
	if err != nil {
		t.Fatalf("listing the sessions: %v", err)
	}
	if len(list.Sessions) != 2 {
		t.Errorf("the listing holds %d sessions, want 2: %v", len(list.Sessions), list.Sessions)
	}

	t.Run("failed load discards the copy", func(t *testing.T) {
		const ghostID = "remote-ghost"
		createRemoteGhostSession(t, svc.url, serverRemoteToken, ghostID)
		ghostBefore, err := svc.svc.ReadRecordsFrom(ctx, ghostID, 1)
		if err != nil {
			t.Fatalf("reading the failed fork's source records: %v", err)
		}
		before, err := svc.svc.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		beforeIDs := listingIDs(before)
		if _, _, err := srv.Fork(ctx, protocol.ForkParams{SessionID: ghostID, SessionDir: hint}, wire.FactoryEnv{}); !errors.Is(err, core.ErrUnknownProfile) {
			t.Fatalf("fork = %v, want unknown profile at load", err)
		}
		after, err := svc.svc.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := listingIDs(after); !slices.Equal(got, beforeIDs) {
			t.Errorf("sessions after failed fork = %v, want unchanged %v", got, beforeIDs)
		}
		ghostAfter, err := svc.svc.ReadRecordsFrom(ctx, ghostID, 1)
		if err != nil || !sameRecordLines(ghostBefore, ghostAfter) {
			t.Errorf("the failed fork changed its source records: %v", err)
		}
	})
}

// TestASharedServerRemoteSessionsStayOnTheService covers a shared server
// over the remote backend. Create, load, list and fork stay on the
// service, and explicit directory hints and missing local roots are
// ignored. The store directory is empty, and no root is recorded.
func TestASharedServerRemoteSessionsStayOnTheService(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envName = "POO_TEST_SHARED_REMOTE_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	svc := newServerRemoteService(t)
	opts := sharedRemoteOptions(t, svc.url, envName)
	s := startShared(t, opts)
	ctx := context.Background()
	beta := remoteProject(t, "beta", svc.url, envName)
	hint := filepath.Join(t.TempDir(), "explicit-sessions")

	sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: beta, SessionDir: hint}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	id := sess.ID()
	if info.SessionDir != "" {
		t.Errorf("the created session's directory is %q, want empty", info.SessionDir)
	}
	releaseOpening(t, sess, info)
	appendRemoteSettledTurn(t, svc.url, serverRemoteToken, id, "beta")

	loaded, lInfo, err := s.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: hint}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	if loaded.ID() != id || lInfo.SessionDir != "" {
		t.Errorf("the loaded session = %q with directory %q, want %q and empty", loaded.ID(), lInfo.SessionDir, id)
	}
	releaseOpening(t, loaded, lInfo)

	result, err := s.ListSessions(ctx, protocol.ListParams{Limit: 10})
	if err != nil {
		t.Fatalf("listing the sessions: %v", err)
	}
	var found bool
	for _, row := range result.Sessions {
		if row.SessionID == id {
			found = true
			if row.WorkingDir != beta || row.Mode != "durable" {
				t.Errorf("the listed session = %+v, want working dir %q and durable", row, beta)
			}
		}
	}
	if !found {
		t.Errorf("the listing does not hold %s: %+v", id, result.Sessions)
	}

	fork, fInfo, err := s.Fork(ctx, protocol.ForkParams{SessionID: id}, wire.FactoryEnv{})
	if err != nil {
		t.Fatalf("forking the session: %v", err)
	}
	forkID := fork.ID()
	if forkID == id || fInfo.SessionDir != "" {
		t.Errorf("the fork = %q with directory %q, want a new id and empty", forkID, fInfo.SessionDir)
	}
	meta, err := svc.svc.Metadata(ctx, forkID)
	if err != nil || meta.Lineage == nil || meta.Lineage.SessionID != id {
		t.Errorf("the fork's metadata = %+v, %v; want lineage naming %s", meta, err, id)
	}
	releaseOpening(t, fork, fInfo)

	if _, err := os.Stat(hint); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the remote server used the local directory hint %s: %v", hint, err)
	}
	root := filepath.Join(opts.WorkingDir, "sessions")
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the remote server created the missing local root %s: %v", root, err)
	}
	if raw, err := os.ReadFile(opts.RootIndexPath); err == nil {
		if strings.Contains(string(raw), hint) || strings.Contains(string(raw), beta) {
			t.Errorf("the root index recorded a remote session path: %s", raw)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reading the root index: %v", err)
	}
}

// TestASharedServerRefusesADifferentRemoteIdentity covers the shared
// server's identity check. A project whose durable remote store names a
// different URL or token environment variable is refused with a
// field-named configuration error. No request reaches the rejected
// endpoint. A project with the same identity and its own recovery
// settings is served.
func TestASharedServerRefusesADifferentRemoteIdentity(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envA = "POO_TEST_SHARED_REMOTE_A"
	const envB = "POO_TEST_SHARED_REMOTE_B"
	t.Setenv(envA, serverRemoteToken)
	t.Setenv(envB, serverRemoteToken)
	svcA := newServerRemoteService(t)
	svcB := newServerRemoteService(t)
	opts := sharedRemoteOptions(t, svcA.url, envA)
	s := startShared(t, opts)
	ctx := context.Background()
	beta := repo(t, "beta")

	t.Run("different URL is refused without reaching the rejected endpoint", func(t *testing.T) {
		writeRemoteProjectSettings(t, beta, "beta", svcB.url, envB, "")
		beforeA := svcA.requests.Load()
		beforeB := svcB.requests.Load()
		_, _, err := s.Create(ctx, protocol.CreateParams{WorkingDir: beta}, wire.FactoryEnv{})
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.remote.url" {
			t.Fatalf("create error = %v, want unsupported at session.durable.remote.url", err)
		}
		if got := svcB.requests.Load() - beforeB; got != 0 {
			t.Errorf("the rejected endpoint received %d requests, want 0", got)
		}
		if got := svcA.requests.Load() - beforeA; got != 0 {
			t.Errorf("the server endpoint received %d requests, want 0", got)
		}
	})

	t.Run("different token environment is refused", func(t *testing.T) {
		writeRemoteProjectSettings(t, beta, "beta", svcA.url, envB, "")
		beforeA := svcA.requests.Load()
		beforeB := svcB.requests.Load()
		_, _, err := s.Create(ctx, protocol.CreateParams{WorkingDir: beta}, wire.FactoryEnv{})
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.remote.token_env" {
			t.Fatalf("create error = %v, want unsupported at session.durable.remote.token_env", err)
		}
		if got := svcA.requests.Load() - beforeA; got != 0 {
			t.Errorf("the server endpoint received %d requests, want 0", got)
		}
		if got := svcB.requests.Load() - beforeB; got != 0 {
			t.Errorf("the rejected endpoint received %d requests, want 0", got)
		}
	})

	var id string
	t.Run("same identity with its own recovery settings is served", func(t *testing.T) {
		writeRemoteProjectSettings(t, beta, "beta", svcA.url, envA, "    lease_ttl_s: 600\n    max_resumptions: 5\n    auto_resume: true")
		sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: beta}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		id = sess.ID()
		if info.SessionDir != "" {
			t.Errorf("the created session's directory is %q, want empty", info.SessionDir)
		}
		releaseOpening(t, sess, info)
	})

	t.Run("load refuses a different URL before reopening", func(t *testing.T) {
		writeRemoteProjectSettings(t, beta, "beta", svcB.url, envB, "")
		beforeB := svcB.requests.Load()
		_, _, err := s.Load(ctx, protocol.LoadParams{SessionID: id}, wire.FactoryEnv{})
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.remote.url" {
			t.Fatalf("load error = %v, want unsupported at session.durable.remote.url", err)
		}
		if got := svcB.requests.Load() - beforeB; got != 0 {
			t.Errorf("the rejected endpoint received %d requests, want 0", got)
		}
		// Restoring the server's identity serves the session: the refusal
		// left no local mode or stale binding behind.
		writeRemoteProjectSettings(t, beta, "beta", svcA.url, envA, "")
		loaded, info, err := s.Load(ctx, protocol.LoadParams{SessionID: id}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("loading after restoring the identity: %v", err)
		}
		releaseOpening(t, loaded, info)
		if got := svcB.requests.Load() - beforeB; got != 0 {
			t.Errorf("the rejected endpoint received %d requests, want 0", got)
		}
	})
}

// TestAServerRefusesAnUnlinkedRemoteBackend covers a binary that links no
// remote backend. The handshake offers no durable mode, and list and load
// refuse the unregistered store before stating any directory. No local
// store is created as a fallback.
func TestAServerRefusesAnUnlinkedRemoteBackend(t *testing.T) {
	const storeName = "server_test_unlinked_remote"
	const envName = "POO_TEST_UNLINKED_REMOTE_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	if config.StoreBackendRegistered(storeName) {
		t.Fatalf("the test backend %s is already registered", storeName)
	}
	srv := newServer(t, remoteServerSettings(t, storeName, "http://127.0.0.1:9", envName))
	if slices.Contains(srv.Capabilities().Persistence, "durable") {
		t.Error("the handshake announces durable for an unregistered remote backend")
	}
	ctx := context.Background()
	hint := filepath.Join(t.TempDir(), "sessions")
	_, err := srv.ListSessions(ctx, protocol.ListParams{Limit: 10})
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.store" {
		t.Errorf("list error = %v, want unsupported at session.durable.store", err)
	}
	_, _, err = srv.Load(ctx, protocol.LoadParams{SessionID: "s1", SessionDir: hint}, wire.FactoryEnv{})
	if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.store" {
		t.Errorf("load error = %v, want unsupported at session.durable.store", err)
	}
	_, _, err = srv.Create(ctx, protocol.CreateParams{Mode: "durable", SessionDir: hint}, wire.FactoryEnv{})
	if code, ok := session.CodeOf(err); !ok || code != session.CodeStoreError {
		var ce2 *config.Error
		if !errors.As(err, &ce2) || ce2.Code != config.CodeUnsupported {
			t.Errorf("create error = %v, want an unsupported refusal", err)
		}
	}
	if _, err := os.Stat(hint); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused open created the local session directory %s: %v", hint, err)
	}
}

// TestAServedDurableRemoteSessionReportsAnUnreachableService covers the
// closed listener: create, list and load return a store error and no local
// store is written.
func TestAServedDurableRemoteSessionReportsAnUnreachableService(t *testing.T) {
	const storeName = "server_test_remote_unreachable"
	const envName = "POO_TEST_UNREACHABLE_REMOTE_TOKEN"
	registerServerRemoteBackend(t, storeName)
	t.Setenv(envName, serverRemoteToken)
	srv := newServer(t, remoteServerSettings(t, storeName, closedServerRemoteURL(t), envName))
	ctx := context.Background()
	hint := filepath.Join(t.TempDir(), "sessions")
	if _, _, err := srv.Create(ctx, protocol.CreateParams{Mode: "durable", SessionDir: hint}, wire.FactoryEnv{}); err == nil || !isStoreError(err) {
		t.Errorf("create error = %v, want a store error", err)
	}
	if _, err := srv.ListSessions(ctx, protocol.ListParams{Limit: 10}); err == nil || !isStoreError(err) {
		t.Errorf("list error = %v, want a store error", err)
	}
	if _, _, err := srv.Load(ctx, protocol.LoadParams{SessionID: "s1", SessionDir: hint}, wire.FactoryEnv{}); err == nil || !isStoreError(err) {
		t.Errorf("load error = %v, want a store error", err)
	}
	if _, err := os.Stat(hint); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unreachable store created the local session directory %s: %v", hint, err)
	}
}

func isStoreError(err error) bool {
	code, ok := session.CodeOf(err)
	return ok && code == session.CodeStoreError
}
