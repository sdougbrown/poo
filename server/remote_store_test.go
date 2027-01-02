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
	forks    atomic.Int64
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
		if strings.HasSuffix(req.URL.Path, "/fork") {
			r.forks.Add(1)
		}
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
// that opens the remote client at the settings' URL and credential
// environment variable.
func registerServerRemoteBackend(t *testing.T, name string) {
	t.Helper()
	if err := config.RegisterDirlessStoreBackend(name, func(_ string, settings config.DurableSettings, build core.BuildInfo) (session.Store, error) {
		token := os.Getenv(settings.RemoteCredentialEnv)
		if token == "" {
			return nil, &config.Error{
				Code:    config.CodeInvalid,
				Field:   "session.durable.remote.credential_env",
				Message: "the environment variable " + settings.RemoteCredentialEnv + " is unset or empty",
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
// backend and the service URL and credential environment variable.
func remoteServerSettings(t *testing.T, storeName, url, credentialEnv string) *config.Settings {
	t.Helper()
	settings := durableServedSettings(t, search.Name, "sqlite")
	*settings.Session.Durable.Store = storeName
	u := url
	e := credentialEnv
	settings.Session.Durable.Remote.URL = &u
	settings.Session.Durable.Remote.CredentialEnv = &e
	return settings
}

func writeRemoteProjectSettings(t *testing.T, dir, name, url, credentialEnv, durableExtra string) {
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
      credential_env: %q
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  %[3]s: {endpoint: local, model_id: %[3]s, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: %[3]s}
`, extra, url, credentialEnv, name)
	projectFile(t, filepath.Join(dir, ".poo", "settings.yaml"), body)
}

func remoteProject(t *testing.T, name, url, credentialEnv string) string {
	t.Helper()
	dir := repo(t, name)
	writeRemoteProjectSettings(t, dir, name, url, credentialEnv, "")
	return dir
}

// writeDurableFileProjectSettings writes a project's settings in the durable
// mode over the local file store.
func writeDurableFileProjectSettings(t *testing.T, dir, name string) {
	t.Helper()
	body := fmt.Sprintf(`version: 1
session:
  mode: durable
  dir: %q
  durable:
    store: file
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  %[2]s: {endpoint: local, model_id: %[2]s, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: %[2]s}
`, filepath.Join(dir, "sessions"), name)
	projectFile(t, filepath.Join(dir, ".poo", "settings.yaml"), body)
}

// writeLoggedProjectSettings writes a project's settings in the logged mode,
// either naming the mode explicitly or leaving it to the default.
func writeLoggedProjectSettings(t *testing.T, dir, name string, explicit bool) {
	t.Helper()
	session := fmt.Sprintf("{dir: %q}", filepath.Join(dir, "sessions"))
	if explicit {
		session = fmt.Sprintf("{mode: logged, dir: %q}", filepath.Join(dir, "sessions"))
	}
	body := fmt.Sprintf(`version: 1
session: %s
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  %s: {endpoint: local, model_id: %s, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: %s}
`, session, name, name, name)
	projectFile(t, filepath.Join(dir, ".poo", "settings.yaml"), body)
}

// writeEphemeralProjectSettings writes a project's settings in the
// ephemeral mode. A non-empty credentialEnv names the project's own durable
// remote selector; an empty credentialEnv omits the durable section.
func writeEphemeralProjectSettings(t *testing.T, dir, name, url, credentialEnv string) {
	t.Helper()
	durable := ""
	if credentialEnv != "" {
		durable = fmt.Sprintf("\n  durable:\n    store: remote\n    remote:\n      url: %q\n      credential_env: %q", url, credentialEnv)
	}
	body := fmt.Sprintf(`version: 1
session:
  mode: ephemeral%s
endpoints:
  local: {endpoint: 'http://localhost:4000/v1'}
models:
  %s: {endpoint: local, model_id: %s, api: chat_completions, tools_mode: native, ops: [chat], inputs: [text], context_limit: 32768}
roles: {chat: %s}
`, durable, name, name, name)
	projectFile(t, filepath.Join(dir, ".poo", "settings.yaml"), body)
}

// createRemoteLoggedSession creates a logged session through the service so
// the remote store holds non-durable metadata.
func createRemoteLoggedSession(t *testing.T, url, token, id, workingDir string) {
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
			Mode:         "logged",
			WorkingDir:   workingDir,
			Profile:      search.Name,
			Model:        core.SessionModel{ModelID: "chat-model"},
			ContextLimit: 32768,
		},
	}
	if _, err := store.Create(context.Background(), created); err != nil {
		t.Fatalf("creating the logged session: %v", err)
	}
	for _, rec := range []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: "chat-model", ToolsMode: "native"},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
	} {
		if err := store.Append(context.Background(), rec); err != nil {
			t.Fatalf("appending the logged turn: %v", err)
		}
	}
}

func sharedRemoteOptions(t *testing.T, url, credentialEnv string) server.Options {
	t.Helper()
	opts := sharedOptions(t)
	durable := "durable"
	store := "remote"
	opts.Settings.Session.Mode = &durable
	opts.Settings.Session.Durable.Store = &store
	u := url
	e := credentialEnv
	opts.Settings.Session.Durable.Remote.URL = &u
	opts.Settings.Session.Durable.Remote.CredentialEnv = &e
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
// different URL or credential environment variable is refused with a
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

	t.Run("different credential environment is refused", func(t *testing.T) {
		writeRemoteProjectSettings(t, beta, "beta", svcA.url, envB, "")
		beforeA := svcA.requests.Load()
		beforeB := svcB.requests.Load()
		_, _, err := s.Create(ctx, protocol.CreateParams{WorkingDir: beta}, wire.FactoryEnv{})
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.remote.credential_env" {
			t.Fatalf("create error = %v, want unsupported at session.durable.remote.credential_env", err)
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

// TestASharedNonDurableServerRefusesADurableRemoteProject covers a shared
// server whose own session mode is logged or ephemeral while its durable
// settings name the same remote store as the project. The server's lookup
// and listing search the remote backend only when the server itself is
// durable, so a created durable remote session is undiscoverable.
// The create is refused at session.mode before the remote store opens. A
// durable local project on a logged base stays served.
func TestASharedNonDurableServerRefusesADurableRemoteProject(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envName = "POO_TEST_NONDURABLE_SHARED_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	ctx := context.Background()
	logged := "logged"
	ephemeral := "ephemeral"
	for _, tc := range []struct {
		name string
		mode *string
	}{
		{"explicit logged base", &logged},
		{"default logged base", nil},
		{"ephemeral base", &ephemeral},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newServerRemoteService(t)
			opts := sharedRemoteOptions(t, svc.url, envName)
			opts.Settings.Session.Mode = tc.mode
			s := startShared(t, opts)
			dir := remoteProject(t, "beta", svc.url, envName)
			before := svc.requests.Load()
			_, _, err := s.Create(ctx, protocol.CreateParams{WorkingDir: dir}, wire.FactoryEnv{})
			var ce *config.Error
			if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.mode" {
				t.Fatalf("create error = %v, want unsupported at session.mode", err)
			}
			if got := svc.requests.Load() - before; got != 0 {
				t.Errorf("the refused create sent %d requests, want 0", got)
			}
		})
	}
	t.Run("durable local project on a logged base stays served", func(t *testing.T) {
		s := startShared(t, sharedOptions(t))
		dir := repo(t, "beta")
		writeDurableFileProjectSettings(t, dir, "beta")
		sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: dir}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("creating the durable file session: %v", err)
		}
		if info.Mode != string(session.ModeDurable) {
			t.Errorf("mode = %q, want durable", info.Mode)
		}
		releaseOpening(t, sess, info)
	})
}

// createLocalDurableSession writes a durable JSONL session into dir the way
// the file store keeps one, with a settled turn so a fork can cut it.
func createLocalDurableSession(t *testing.T, dir, id, name, workingDir string) {
	t.Helper()
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatalf("opening the local store: %v", err)
	}
	model := core.ModelInfo{Name: name, ModelID: name, ContextLimit: 32768}
	if _, err := store.Create(context.Background(), &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         string(session.ModeDurable),
			WorkingDir:   workingDir,
			Profile:      search.Name,
			Roles:        core.ModelRoles{Chat: &model},
			Model:        core.SessionModel{ModelID: name},
			ContextLimit: 32768,
			ToolsMode:    "native",
		},
	}); err != nil {
		_ = store.Close()
		t.Fatalf("creating the local durable session: %v", err)
	}
	for _, rec := range []core.Record{
		&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1", ModelID: name, ToolsMode: "native"},
		&core.RunSettledRecord{RecordMeta: core.NewRecordMeta("run.settled"), RunID: "r1", Reason: core.ReasonFinished, Turns: 1},
	} {
		if err := store.Append(context.Background(), rec); err != nil {
			_ = store.Close()
			t.Fatalf("appending the local durable turn: %v", err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the local store: %v", err)
	}
}

// localSessionDirState reads a session directory as sorted name-and-content
// entries, so a test can compare the local sessions before and after.
func localSessionDirState(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the local session directory %s: %v", dir, err)
	}
	state := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			state = append(state, entry.Name()+"/")
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("reading the local session file %s: %v", entry.Name(), err)
		}
		state = append(state, entry.Name()+"\x00"+string(data))
	}
	return state
}

// TestASharedLoggedServerRefusesLocalDurableSessionsOverRemoteBackend covers
// a shared server whose own session mode is logged while its durable store
// is a dir-less remote backend. Discovery opens a local file store for a
// recorded directory, so a pre-existing durable JSONL session is found
// locally. A project whose durable remote identity matches the server must
// not reopen that id remotely on Load or copy it locally on Fork: both
// refuse at session.mode before any remote request and leave the local
// session unchanged. A local durable file backend on a logged base stays
// served.
func TestASharedLoggedServerRefusesLocalDurableSessionsOverRemoteBackend(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envName = "POO_TEST_SHARED_LOGGED_LOCAL_DURABLE_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	ctx := context.Background()
	logged := "logged"
	for _, tc := range []struct {
		name string
		mode *string
	}{
		{"explicit logged base", &logged},
		{"default logged base", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newServerRemoteService(t)
			opts := sharedRemoteOptions(t, svc.url, envName)
			opts.Settings.Session.Mode = tc.mode
			s := startShared(t, opts)
			beta := remoteProject(t, "beta", svc.url, envName)
			localDir := t.TempDir()
			const id = "local-durable"
			createLocalDurableSession(t, localDir, id, "beta", beta)
			before := localSessionDirState(t, localDir)
			requestsBefore := svc.requests.Load()

			_, _, err := s.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: localDir}, wire.FactoryEnv{})
			var ce *config.Error
			if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.mode" {
				t.Fatalf("load error = %v, want unsupported at session.mode", err)
			}
			if got := svc.requests.Load() - requestsBefore; got != 0 {
				t.Errorf("the refused load sent %d remote requests, want 0", got)
			}

			_, _, err = s.Fork(ctx, protocol.ForkParams{SessionID: id, SessionDir: localDir}, wire.FactoryEnv{})
			ce = nil
			if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.mode" {
				t.Fatalf("fork error = %v, want unsupported at session.mode", err)
			}
			if got := svc.requests.Load() - requestsBefore; got != 0 {
				t.Errorf("the refused fork sent %d remote requests, want 0", got)
			}

			after := localSessionDirState(t, localDir)
			if !slices.Equal(after, before) {
				t.Errorf("the refused operations changed the local sessions\nbefore: %q\nafter:  %q", before, after)
			}
			remote, err := svc.svc.List(ctx)
			if err != nil {
				t.Fatalf("listing the remote service: %v", err)
			}
			if len(remote) != 0 {
				t.Errorf("the refused operations changed the remote service: %v", listingIDs(remote))
			}
		})
	}
	t.Run("local durable file project on a logged base stays served", func(t *testing.T) {
		s := startShared(t, sharedOptions(t))
		dir := repo(t, "beta")
		writeDurableFileProjectSettings(t, dir, "beta")
		localDir := filepath.Join(dir, "sessions")
		if err := os.MkdirAll(localDir, 0700); err != nil {
			t.Fatal(err)
		}
		const id = "local-durable-file"
		createLocalDurableSession(t, localDir, id, "beta", dir)
		loaded, lInfo, err := s.Load(ctx, protocol.LoadParams{SessionID: id, SessionDir: localDir}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("loading the durable file session: %v", err)
		}
		if loaded.ID() != id || lInfo.Mode != string(session.ModeDurable) {
			t.Errorf("the loaded session = %q with mode %q, want %q and durable", loaded.ID(), lInfo.Mode, id)
		}
		releaseOpening(t, loaded, lInfo)
		fork, fInfo, err := s.Fork(ctx, protocol.ForkParams{SessionID: id, SessionDir: localDir}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("forking the durable file session: %v", err)
		}
		if fork.ID() == id {
			t.Error("the fork reused the source id")
		}
		releaseOpening(t, fork, fInfo)
	})
}

// TestASharedServerIdentityMismatchOmitsRemoteURLSecrets covers the shared
// server's remote identity mismatch error when credentials are embedded in
// the URLs. Config accepts such URLs, and the remote client rejects them
// only at open. The field-named refusal omits both raw URLs, and no request
// reaches either endpoint.
func TestASharedServerIdentityMismatchOmitsRemoteURLSecrets(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envName = "POO_TEST_SHARED_URL_SECRET_TOKEN"
	const serverSecret = "SENTINEL-SERVER-SECRET"
	const projectSecret = "SENTINEL-PROJECT-SECRET"
	const querySecret = "SENTINEL-QUERY-SECRET"
	t.Setenv(envName, serverRemoteToken)
	svcA := newServerRemoteService(t)
	svcB := newServerRemoteService(t)
	serverURL := strings.Replace(svcA.url, "http://", "http://poo:"+serverSecret+"@", 1)
	projectURL := strings.Replace(svcB.url, "http://", "http://poo:"+projectSecret+"@", 1) + "?token=" + querySecret
	opts := sharedRemoteOptions(t, serverURL, envName)
	s := startShared(t, opts)
	dir := repo(t, "beta")
	writeRemoteProjectSettings(t, dir, "beta", projectURL, envName, "")
	beforeA := svcA.requests.Load()
	beforeB := svcB.requests.Load()
	_, _, err := s.Create(context.Background(), protocol.CreateParams{WorkingDir: dir}, wire.FactoryEnv{})
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.durable.remote.url" {
		t.Fatalf("create error = %v, want unsupported at session.durable.remote.url", err)
	}
	for _, secret := range []string{serverSecret, projectSecret, querySecret} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the mismatch error %q discloses %q", err.Error(), secret)
		}
	}
	if got := svcA.requests.Load() - beforeA; got != 0 {
		t.Errorf("the server endpoint received %d requests, want 0", got)
	}
	if got := svcB.requests.Load() - beforeB; got != 0 {
		t.Errorf("the rejected endpoint received %d requests, want 0", got)
	}
}

// TestASharedServerScrubsItsRemoteCredentialEnvFromEphemeralProjectRuntimes
// covers the base server's credential environment variable on a shared
// server. A project runtime in the ephemeral mode omits the remote selector
// or names another one. The server's own variable is still scrubbed from the
// runtime environment and the opening's probe environment.
func TestASharedServerScrubsItsRemoteCredentialEnvFromEphemeralProjectRuntimes(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const serverEnv = "POO_TEST_SHARED_SERVER_TOKEN"
	const projectEnv = "POO_TEST_SHARED_PROJECT_TOKEN"
	t.Setenv(serverEnv, serverRemoteToken)
	t.Setenv(projectEnv, "project-token")
	svc := newServerRemoteService(t)
	opts := sharedRemoteOptions(t, svc.url, serverEnv)
	s := startShared(t, opts)
	ctx := context.Background()
	cases := []struct {
		name          string
		url           string
		credentialEnv string
	}{
		{"omitted selector", "", ""},
		{"different selector", svc.url, projectEnv},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beta := repo(t, "beta")
			writeEphemeralProjectSettings(t, beta, "beta", tc.url, tc.credentialEnv)
			sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: beta}, wire.FactoryEnv{})
			if err != nil {
				t.Fatalf("creating the ephemeral session: %v", err)
			}
			id := sess.ID()
			runtime := s.OpeningRuntimeForTest(id)
			for _, envCase := range []struct {
				name string
				env  []string
			}{
				{"runtime.Env", runtime.Env},
				{"ProbeEnv", s.ProbeEnvFor(id).Env},
			} {
				for _, name := range []string{serverEnv, tc.credentialEnv} {
					if name == "" {
						continue
					}
					for _, entry := range envCase.env {
						if strings.HasPrefix(entry, name+"=") {
							t.Errorf("%s carries %s", envCase.name, name)
						}
					}
				}
			}
			releaseOpening(t, sess, info)
		})
	}
}

// TestASharedRemoteServerRefusesLoggedProjects covers a shared server whose
// durable store keeps no directory. A project that names the logged mode, or
// leaves the default logged mode in place, is refused. The error is a
// field-named unsupported-mode error before any local store is opened. An
// ephemeral project stays served.
func TestASharedRemoteServerRefusesLoggedProjects(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envName = "POO_TEST_SHARED_LOGGED_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	svc := newServerRemoteService(t)
	opts := sharedRemoteOptions(t, svc.url, envName)
	s := startShared(t, opts)
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		explicit bool
	}{
		{"explicit logged", true},
		{"default logged", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo(t, "beta")
			writeLoggedProjectSettings(t, dir, "beta", tc.explicit)
			localRoot := filepath.Join(dir, "sessions")
			before := svc.requests.Load()
			for _, mode := range []string{"", "logged"} {
				_, _, err := s.Create(ctx, protocol.CreateParams{WorkingDir: dir, Mode: mode}, wire.FactoryEnv{})
				var ce *config.Error
				if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.mode" {
					t.Fatalf("create with mode %q error = %v, want unsupported at session.mode", mode, err)
				}
			}
			if got := svc.requests.Load() - before; got != 0 {
				t.Errorf("the refused create sent %d requests, want 0", got)
			}
			if _, err := os.Stat(localRoot); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the refused create opened the local session directory %s: %v", localRoot, err)
			}
		})
	}
	t.Run("ephemeral project stays served", func(t *testing.T) {
		dir := repo(t, "beta")
		writeEphemeralProjectSettings(t, dir, "beta", svc.url, envName)
		sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: dir}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("creating the ephemeral session: %v", err)
		}
		if info.Mode != string(session.ModeEphemeral) {
			t.Errorf("mode = %q, want ephemeral", info.Mode)
		}
		releaseOpening(t, sess, info)
	})
	t.Run("explicit ephemeral request on a logged project stays served", func(t *testing.T) {
		dir := repo(t, "beta")
		writeLoggedProjectSettings(t, dir, "beta", true)
		localRoot := filepath.Join(dir, "sessions")
		sess, info, err := s.Create(ctx, protocol.CreateParams{WorkingDir: dir, Mode: "ephemeral"}, wire.FactoryEnv{})
		if err != nil {
			t.Fatalf("creating the ephemeral session: %v", err)
		}
		if info.Mode != string(session.ModeEphemeral) {
			t.Errorf("mode = %q, want ephemeral", info.Mode)
		}
		releaseOpening(t, sess, info)
		if _, err := os.Stat(localRoot); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the ephemeral session opened the local session directory %s: %v", localRoot, err)
		}
	})
}

// TestASharedRemoteServerRefusesLoggedRemoteMetadata covers remote metadata
// that names the logged mode. Load refuses it before reopening a store, and
// Fork refuses it before copying. The project settings name the logged mode,
// and no local session directory is touched.
func TestASharedRemoteServerRefusesLoggedRemoteMetadata(t *testing.T) {
	registerServerRemoteBackend(t, "remote")
	const envName = "POO_TEST_SHARED_LOGGED_META_TOKEN"
	t.Setenv(envName, serverRemoteToken)
	svc := newServerRemoteService(t)
	opts := sharedRemoteOptions(t, svc.url, envName)
	s := startShared(t, opts)
	ctx := context.Background()
	const id = "remote-logged"
	beta := repo(t, "beta")
	createRemoteLoggedSession(t, svc.url, serverRemoteToken, id, beta)
	localRoot := filepath.Join(beta, "sessions")

	_, _, err := s.Load(ctx, protocol.LoadParams{SessionID: id}, wire.FactoryEnv{})
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.mode" {
		t.Fatalf("load error = %v, want unsupported at session.mode", err)
	}
	if _, err := os.Stat(localRoot); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused load opened the local session directory %s: %v", localRoot, err)
	}

	before, err := svc.svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeIDs := listingIDs(before)
	forksBefore := svc.forks.Load()
	_, _, err = s.Fork(ctx, protocol.ForkParams{SessionID: id}, wire.FactoryEnv{})
	ce = nil
	if !errors.As(err, &ce) || ce.Code != config.CodeUnsupported || ce.Field != "session.mode" {
		t.Fatalf("fork error = %v, want unsupported at session.mode", err)
	}
	if got := svc.forks.Load() - forksBefore; got != 0 {
		t.Errorf("the refused fork sent %d fork requests, want 0", got)
	}
	after, err := svc.svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := listingIDs(after); !slices.Equal(got, beforeIDs) {
		t.Errorf("sessions after refused fork = %v, want unchanged %v", got, beforeIDs)
	}
	if _, err := os.Stat(localRoot); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused fork opened the local session directory %s: %v", localRoot, err)
	}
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
