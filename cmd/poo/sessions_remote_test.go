package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remote"
	"github.com/sdougbrown/poo/session/remoteserve"
	"github.com/sdougbrown/poo/session/sqlite"
)

const (
	remoteTestToken         = "remote-test-token"
	remoteCredentialEnvName = "POO_TEST_REMOTE_TOKEN"
)

// cliRemoteService is an in-process remote session store service.
type cliRemoteService struct {
	svc *sqlite.Service
	srv *httptest.Server
	url string
}

func newCLIRemoteService(t *testing.T) *cliRemoteService {
	t.Helper()
	svc, err := sqlite.NewService(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatalf("opening the sqlite service: %v", err)
	}
	handler, err := remoteserve.New(svc, remoteTestToken)
	if err != nil {
		t.Fatalf("building the remote service: %v", err)
	}
	ts := httptest.NewServer(handler.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = svc.Close()
	})
	return &cliRemoteService{svc: svc, srv: ts, url: ts.URL}
}

// closedRemoteURL returns the URL of a listener that is already closed.
func closedRemoteURL(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := ts.URL
	ts.Close()
	return url
}

// remoteSettingsBody is the settings document that selects the remote
// store at url with credentialEnv.
func remoteSettingsBody(url, credentialEnv string) string {
	return fmt.Sprintf(`version: 1
endpoints:
  test:
    endpoint: http://127.0.0.1:1/v1
models:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
roles:
  chat: test-model
session:
  mode: durable
  durable:
    store: remote
    remote:
      url: %q
      credential_env: %q
`, url, credentialEnv)
}

func writeRemoteCLISettings(t *testing.T, dir, url, credentialEnv string) string {
	t.Helper()
	path := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(path, []byte(remoteSettingsBody(url, credentialEnv)), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	return path
}

// createRemoteServiceSession writes one durable session header into the
// service at activity, releasing its lease unless keepLease is set.
func createRemoteServiceSession(t *testing.T, svc *sqlite.Service, id string, activity time.Time, keepLease bool) {
	t.Helper()
	codec := session.NewCodec()
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:       core.FormatVersion,
			SessionID:    id,
			Mode:         "durable",
			CreatedAt:    activity.UTC().Format(time.RFC3339Nano),
			WorkingDir:   "/work/" + id,
			Profile:      "code",
			Model:        core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768,
		},
	}
	core.Stamp(created, 1, activity)
	header, err := codec.Encode(created)
	if err != nil {
		t.Fatalf("encoding the session header: %v", err)
	}
	token, _, _, err := svc.Create(context.Background(), header, "owner-"+id, 4242, "host", 5*time.Minute)
	if err != nil {
		t.Fatalf("creating session %s: %v", id, err)
	}
	if !keepLease {
		if err := svc.Release(context.Background(), id, token); err != nil {
			t.Fatalf("releasing session %s: %v", id, err)
		}
	}
}

func decodeListings(t *testing.T, out string) map[string]session.Listing {
	t.Helper()
	var listings []session.Listing
	if err := json.Unmarshal([]byte(out), &listings); err != nil {
		t.Fatalf("decoding the listing %q: %v", out, err)
	}
	byID := map[string]session.Listing{}
	for _, listing := range listings {
		byID[listing.ID] = listing
	}
	return byID
}

func sessionIDs(listings []session.Listing) []string {
	ids := make([]string, len(listings))
	for i, listing := range listings {
		ids[i] = listing.ID
	}
	return ids
}

// TestTheRemoteStoreBackendIsRegistered covers the binary's wiring: the
// binary links the remote store, so the settings' store name dispatches
// to it. The store keeps no directory, and a durable session is created
// and loaded through it.
func TestTheRemoteStoreBackendIsRegistered(t *testing.T) {
	svc := newCLIRemoteService(t)
	t.Setenv(remoteCredentialEnvName, remoteTestToken)
	settings, err := config.Parse([]byte(remoteSettingsBody(svc.url, remoteCredentialEnvName)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := config.Build(pooOptions(settings, config.Overrides{}, t.TempDir()).BuildOptions())
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "sessions")
	store, err := runtime.OpenStore("durable", dir)
	if err != nil {
		t.Fatalf("opening the durable store: %v", err)
	}
	defer store.Close()
	if _, ok := store.(*remote.Store); !ok {
		t.Fatalf("the store is %T, want a remote store: the binary did not register the backend", store)
	}
	if session.StoreDir(store) != "" {
		t.Errorf("the remote store's directory is %q, want empty", session.StoreDir(store))
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the remote open created the session directory %s: %v", dir, err)
	}
	id, err := store.Create(context.Background(), theCreatedRecord("remote-s1", "durable", dir))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	loaded, err := store.Load(context.Background(), id)
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	if loaded.ID != id {
		t.Errorf("the loaded session is %q, want %q", loaded.ID, id)
	}
}

// TestTheSessionsListAndPruneUseTheRemoteStore covers the CLI against
// the remote store. List reports the sessions and their lock state.
// Prune keeps the newest session, deletes the older unlocked one and
// skips the oldest live-leased one. A dry run changes nothing.
func TestTheSessionsListAndPruneUseTheRemoteStore(t *testing.T) {
	svc := newCLIRemoteService(t)
	t.Setenv(remoteCredentialEnvName, remoteTestToken)
	const (
		newestID = "remote-newest"
		olderID  = "remote-older"
		oldestID = "remote-oldest"
	)
	base := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	createRemoteServiceSession(t, svc.svc, oldestID, base.Add(-2*time.Hour), true)
	createRemoteServiceSession(t, svc.svc, olderID, base.Add(-time.Hour), false)
	createRemoteServiceSession(t, svc.svc, newestID, base, false)

	settings := writeRemoteCLISettings(t, t.TempDir(), svc.url, remoteCredentialEnvName)
	hintDir := filepath.Join(t.TempDir(), "sessions")
	ctx := context.Background()

	code, stderr, stdout := runCLIWithStdout(t, "sessions", "list", "--all", "--json", "--settings", settings, "--session-dir", hintDir)
	if code != 0 {
		t.Fatalf("sessions list exited %d: %s", code, stderr)
	}
	if stderr != "" {
		t.Errorf("sessions list stderr = %q, want empty", stderr)
	}
	listings := decodeListings(t, stdout)
	if len(listings) != 3 {
		t.Fatalf("sessions list holds %d sessions, want 3: %v", len(listings), listings)
	}
	for id, locked := range map[string]bool{newestID: false, olderID: false, oldestID: true} {
		listing, ok := listings[id]
		if !ok {
			t.Errorf("sessions list is missing %s", id)
			continue
		}
		if listing.Locked != locked {
			t.Errorf("%s locked = %t, want %t", id, listing.Locked, locked)
		}
	}

	dryCode, dryStderr, dryStdout := runCLIWithStdout(t, "sessions", "prune", "--keep", "1", "--dry-run", "--settings", settings, "--session-dir", hintDir)
	if dryCode != 0 {
		t.Fatalf("sessions prune --dry-run exited %d: %s", dryCode, dryStderr)
	}
	if want := "would delete " + olderID + "\n"; dryStdout != want {
		t.Errorf("dry-run stdout = %q, want %q", dryStdout, want)
	}
	if want := "poo sessions prune: skipped " + oldestID + ": another process holds its lock\n"; dryStderr != want {
		t.Errorf("dry-run stderr = %q, want %q", dryStderr, want)
	}
	afterDry, err := svc.svc.List(ctx)
	if err != nil {
		t.Fatalf("listing after the dry run: %v", err)
	}
	if len(afterDry) != 3 {
		t.Fatalf("the dry run changed the store: %v", sessionIDs(afterDry))
	}

	code, stderr, stdout = runCLIWithStdout(t, "sessions", "prune", "--keep", "1", "--settings", settings, "--session-dir", hintDir)
	if code != 0 {
		t.Fatalf("sessions prune exited %d: %s", code, stderr)
	}
	if want := "deleted " + olderID + "\n"; stdout != want {
		t.Errorf("prune stdout = %q, want %q", stdout, want)
	}
	if want := "poo sessions prune: skipped " + oldestID + ": another process holds its lock\n"; stderr != want {
		t.Errorf("prune stderr = %q, want %q", stderr, want)
	}
	final, err := svc.svc.List(ctx)
	if err != nil {
		t.Fatalf("listing after the prune: %v", err)
	}
	if len(final) != 2 {
		t.Fatalf("the prune left %v, want %s and %s", sessionIDs(final), newestID, oldestID)
	}
	for _, listing := range final {
		switch listing.ID {
		case newestID:
			if listing.Locked {
				t.Errorf("%s is locked after the prune", listing.ID)
			}
		case oldestID:
			if !listing.Locked {
				t.Errorf("%s is not locked after the prune", listing.ID)
			}
		default:
			t.Errorf("the prune left unexpected session %s", listing.ID)
		}
	}
	if _, err := os.Stat(hintDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the remote commands created the session directory hint %s: %v", hintDir, err)
	}
}

// TestTheRemoteStorePruneWithoutAPolicyFails covers the opt-in retention
// rule against the remote store: a prune with no policy exits with the
// usage code and leaves the sessions alone.
func TestTheRemoteStorePruneWithoutAPolicyFails(t *testing.T) {
	svc := newCLIRemoteService(t)
	t.Setenv(remoteCredentialEnvName, remoteTestToken)
	createRemoteServiceSession(t, svc.svc, "remote-kept", time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC), false)
	settings := writeRemoteCLISettings(t, t.TempDir(), svc.url, remoteCredentialEnvName)

	code, stderr, stdout := runCLIWithStdout(t, "sessions", "prune", "--settings", settings)
	if code != 2 {
		t.Errorf("sessions prune exited %d, want 2; stderr: %s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("sessions prune printed %q, want nothing", stdout)
	}
	if !strings.Contains(stderr, "retention") {
		t.Errorf("stderr is %q, want it to name the retention policy", stderr)
	}
	list, err := svc.svc.List(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != "remote-kept" {
		t.Errorf("sessions after the no-policy prune: %v, %v", list, err)
	}
}

// TestSessionsListFailsWhenTheRemoteStoreIsUnreachable covers the failed
// store: the CLI exits with the operational code, names the store
// failure and prints no local listing.
func TestSessionsListFailsWhenTheRemoteStoreIsUnreachable(t *testing.T) {
	t.Setenv(remoteCredentialEnvName, remoteTestToken)
	settings := writeRemoteCLISettings(t, t.TempDir(), closedRemoteURL(t), remoteCredentialEnvName)
	hintDir := filepath.Join(t.TempDir(), "sessions")

	code, stderr, stdout := runCLIWithStdout(t, "sessions", "list", "--all", "--settings", settings, "--session-dir", hintDir)
	if code == 0 {
		t.Fatalf("sessions list succeeded against a closed listener: %s", stdout)
	}
	if code != 1 {
		t.Errorf("sessions list exited %d, want 1; stderr: %s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("sessions list printed %q, want no local listing", stdout)
	}
	if !strings.Contains(stderr, "store_error") {
		t.Errorf("stderr is %q, want it to name the store failure", stderr)
	}
	if _, err := os.Stat(hintDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unreachable store created the local session directory %s: %v", hintDir, err)
	}
}

// TestSessionsListRefusesARemoteStoreWithAnUnsetCredentialEnvironment covers
// the missing configuration. The CLI exits with the usage code and names
// the credential environment variable instead of falling back to a local
// store.
func TestSessionsListRefusesARemoteStoreWithAnUnsetCredentialEnvironment(t *testing.T) {
	t.Setenv(remoteCredentialEnvName, "")
	settings := writeRemoteCLISettings(t, t.TempDir(), "http://127.0.0.1:9", remoteCredentialEnvName)

	code, stderr, stdout := runCLIWithStdout(t, "sessions", "list", "--all", "--settings", settings)
	if code != 2 {
		t.Errorf("sessions list exited %d, want 2; stderr: %s", code, stderr)
	}
	if stdout != "" {
		t.Errorf("sessions list printed %q, want nothing", stdout)
	}
	if !strings.Contains(stderr, remoteCredentialEnvName) || !strings.Contains(stderr, "unset or empty") {
		t.Errorf("stderr is %q, want it to name %s as unset or empty", stderr, remoteCredentialEnvName)
	}
}
