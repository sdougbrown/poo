package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/ext/mcp"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/callmcp"
)

// recordingLauncher is the launcher a test links when it wants to see
// what a session asked it to start: every launch is recorded with the
// session's own id and directory, one entry per server, and a named
// server may be made to fail.
type recordingLauncher struct {
	mu sync.Mutex
	// starts are the recorded launches, in order: one
	// server@session@directory per entry.
	starts []string
	// fails names the servers that do not start, by the error they
	// return.
	fails map[string]error
	// launches counts the launcher calls, one per session that asked.
	launches int
	// runnings are the handles the launcher handed out, in order.
	runnings []*stubRunning
}

// launch is the launcher's function. It runs the seam's own
// transaction: the servers start in order, a failing server names
// itself in the error it returns, and nothing the launch started
// survives the failure.
func (l *recordingLauncher) launch(_ context.Context, values config.MCPLaunchSelection) (config.MCPRunning, error) {
	l.mu.Lock()
	l.launches++
	var group stubGroup
	for _, server := range values.Servers {
		l.starts = append(l.starts, server.Name+"@"+values.SessionID+"@"+values.WorkingDir)
		if err := l.fails[server.Name]; err != nil {
			_ = group.Close()
			l.mu.Unlock()
			return nil, fmt.Errorf("the mcp server %q did not start: %w", server.Name, err)
		}
		running := &stubRunning{}
		l.runnings = append(l.runnings, running)
		group.runnings = append(group.runnings, running)
	}
	l.mu.Unlock()
	return &group, nil
}

// stubGroup is the handle one launch hands back: it closes the servers
// the launch started, the way the client's group does.
type stubGroup struct {
	runnings []*stubRunning
}

// Close closes every server the launch started.
func (g *stubGroup) Close() error {
	var errs []error
	for _, running := range g.runnings {
		errs = append(errs, running.Close())
	}
	return errors.Join(errs...)
}

// Offered returns the entries the servers hold: the tests' stubs list none.
func (g *stubGroup) Offered() []cli.Offered { return nil }

// Servers returns the per-server views: the tests' stubs hold none.
func (g *stubGroup) Servers() []config.MCPServer { return nil }

// Subscribes reports that the stub's servers advertise nothing: the
// stubs hold no client, so a declared feed on one fails the attach
// naming the server.
func (g *stubGroup) Subscribes(server string) bool { return false }

// ResourceFeed is never called: the stub's servers hold no resource a
// feed could read.
func (g *stubGroup) ResourceFeed(server, uri string) core.FeedRunner {
	return func(context.Context, core.FeedIO) error { return nil }
}

// recorded returns the launches the launcher saw.
func (l *recordingLauncher) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.starts...)
}

// launchCalls returns how many times the launcher was called.
func (l *recordingLauncher) launchCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.launches
}

// theSelectingSettings are the settings a session that selects a server
// runs under: a model, a store the session's records go to, and a
// profile that names the manifest's servers.
func theSelectingSettings(t *testing.T, path, profile, servers string) string {
	t.Helper()
	return theMCPSettings(path) + "session:\n  dir: " + t.TempDir() + "\nprofiles:\n  " + profile + ":\n    base: code\n    mcp_servers: [" + servers + "]\nprofile: " + profile + "\n"
}

// theCreatedRecord is the session header a created session runs from.
func theCreatedRecord(profile, workingDir string) *core.SessionCreatedRecord {
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "logged",
			CreatedAt:  "2026-11-26T12:00:00Z",
			WorkingDir: workingDir,
			Profile:    profile, Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
}

// TestMCPNoSelectionStartsNoServer covers the rule the manifests
// answer to: loading declares servers, and nothing starts until a
// profile selects one — a session of a profile that names none
// launches nothing.
func TestMCPNoSelectionStartsNoServer(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	document := theMCPSettings(path) + "session:\n  dir: " + t.TempDir() + "\nprofiles:\n  plain:\n    base: code\nprofile: plain\n"
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	launcher := &recordingLauncher{}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	sess, err := runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("plain", t.TempDir()))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if starts := launcher.recorded(); len(starts) != 0 {
		t.Errorf("a session with no selection started %q, want nothing", starts)
	}
}

// TestMCPSelectionLaunchesWithTheSessionValues covers the launch a
// selection produces: a created session starts the servers its profile
// selected with its own id and directory, a resumed one starts them
// with the recorded ones, and closing either stops what it started.
func TestMCPSelectionLaunchesWithTheSessionValues(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "one")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	launcher := &recordingLauncher{}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	workDir := t.TempDir()
	sess, err := runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", workDir))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	starts := launcher.recorded()
	if len(starts) != 1 || starts[0] != "one@s1@"+workDir {
		t.Fatalf("the created session launched %q, want one@<the session's id and directory>", starts)
	}
	if closes := launcher.runnings[0].closes(); closes != 1 {
		t.Errorf("the session's server was closed %d times, want once", closes)
	}

	// The resumed session continues in the recorded directory, and its
	// servers start with the recorded values too.
	resumed, err := runtime.ResumeSession(context.Background(), runtime.Store, "s1")
	if err != nil {
		t.Fatalf("resuming the session: %v", err)
	}
	if err := resumed.Session.Close(); err != nil {
		t.Fatalf("closing the resumed session: %v", err)
	}
	starts = launcher.recorded()
	if len(starts) != 2 || starts[1] != "one@s1@"+workDir {
		t.Fatalf("the resumed session launched %q, want the recorded id and directory", starts)
	}
	if closes := launcher.runnings[1].closes(); closes != 1 {
		t.Errorf("the resumed session's server was closed %d times, want once", closes)
	}
	// One launch call per session, whatever the selection holds: the
	// launcher receives the whole selection, not one server at a time.
	if calls := launcher.launchCalls(); calls != 2 {
		t.Errorf("the two sessions called the launcher %d times, want one per session", calls)
	}
}

// TestMCPSelectedMissingServerWarnsAndStartsTheRest covers the lookup
// skip at the session level: a profile may select a server the
// manifests do not load, the build already warned about it, and the
// session still runs — with the servers that did load, or with none
// when every selection is missing.
func TestMCPSelectedMissingServerWarnsAndStartsTheRest(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	launch := func(t *testing.T, profile, servers string) *recordingLauncher {
		t.Helper()
		document := theMCPSettings(path) + "session:\n  dir: " + t.TempDir() + "\nprofiles:\n  " + profile + ":\n    base: code\n    mcp_servers: [" + servers + "]\nprofile: " + profile + "\n"
		settings, err := config.Parse([]byte(document), config.FormatYAML)
		if err != nil {
			t.Fatalf("decoding the settings: %v", err)
		}
		launcher := &recordingLauncher{}
		runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
		t.Cleanup(func() { runtime.Store.Close() })

		sess, err := runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord(profile, t.TempDir()))
		if err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("closing the session: %v", err)
		}
		return launcher
	}

	// One loadable and one missing: the session runs the loadable one
	// and carries on without the missing one.
	launcher := launch(t, "picky", "one, ghost")
	if starts := launcher.recorded(); len(starts) != 1 || !strings.HasPrefix(starts[0], "one@s1@") {
		t.Errorf("the mixed selection launched %q, want only the loadable one", starts)
	}

	// Every selection is missing: the session builds and starts
	// nothing, the way the build's warning said.
	launcher = launch(t, "ghostly", "ghost")
	if starts := launcher.recorded(); len(starts) != 0 {
		t.Errorf("the missing-only selection launched %q, want nothing", starts)
	}
}

// TestMCPInvalidDeclaredFeedFailsBeforeAnyLaunch covers the order the
// construction validates in: a session whose declared feeds do not
// pass the check fails before the attach runs, so no selected server
// starts for a session the feeds reject.
func TestMCPInvalidDeclaredFeedFailsBeforeAnyLaunch(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "one")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	launcher := &recordingLauncher{}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	_, err = runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", t.TempDir()),
		core.WithFeeds(core.FeedSpec{Name: "bad name!", Run: func(context.Context, core.FeedIO) error { return nil }}))
	if err == nil {
		t.Fatal("the session was built with an invalid declared feed")
	}
	if !strings.Contains(err.Error(), `"bad name!"`) {
		t.Errorf("the failure says %q, want the feed named", err)
	}
	if starts := launcher.recorded(); len(starts) != 0 {
		t.Errorf("the rejected session launched %q, want nothing", starts)
	}
}

// fixtureServer builds the mcp package's fixture server and returns its
// path. The test asks a real server what environment it runs with, so
// the server is a process the client can start.
func fixtureServer(t *testing.T) string {
	t.Helper()
	name := "server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := osexec.Command("go", "build", "-o", binary, "github.com/sdougbrown/poo/ext/mcp/testdata/server")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fixture server: %v\n%s", err, out)
	}
	return binary
}

// clientLauncher is the launcher a test links when it wants the real
// client behind the session: it starts the selection's servers the way
// the binary does, with the session's own values and the scrub the build
// handed it, and keeps the group so the test can call a server it
// started.
//
// The binary's own launcher lives in package main and cannot be linked
// from here; this is the same wiring over the same client.
func clientLauncher(group **mcp.Group) config.MCPLauncher {
	hostEnv := exec.Lookup(os.Environ())
	return func(ctx context.Context, values config.MCPLaunchSelection) (config.MCPRunning, error) {
		g, err := mcp.Launch(ctx, mcp.LaunchOptions{
			SessionID: values.SessionID,
			Dir:       values.WorkingDir,
			HostEnv:   hostEnv,
			Scrub:     values.Scrub,
			Servers:   values.Servers,
		})
		if err != nil {
			return nil, err
		}
		*group = g
		servers := make([]callmcp.Server, 0, len(values.Servers))
		for _, server := range values.Servers {
			servers = append(servers, &testMCPServer{group: g, name: server.Name})
		}
		return &listedSession{views: servers, group: g, stop: g.Close}, nil
	}
}

// TestMCPSelectedServerDoesNotInheritTheDeclaredCredential covers the
// environment a server starts with: the name a launcher declared is
// scrubbed from the host environment the server inherits, and the
// manifest's explicit reference still resolves it — the operator's
// choice, the same way a feed reaches one only through a binding.
func TestMCPSelectedServerDoesNotInheritTheDeclaredCredential(t *testing.T) {
	t.Setenv("POO_TEST_CREDENTIAL", "launched-by-the-parent")
	t.Setenv("POO_CREDENTIAL_ENV", "POO_TEST_CREDENTIAL")
	binary := fixtureServer(t)
	path := mcpManifest(t, map[string]any{"fixture": map[string]any{
		"command": binary,
		"env":     map[string]any{"CRED": "${POO_TEST_CREDENTIAL}"},
	}}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "fixture")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	var group *mcp.Group
	runtime := buildWith(t, config.BuildOptions{
		Settings:    settings,
		Overrides:   config.EnvOverrides(config.Overrides{}),
		MCPLauncher: clientLauncher(&group),
		WorkingDir:  t.TempDir(),
	})
	defer runtime.Store.Close()

	sess, err := runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", t.TempDir()))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer sess.Close()
	if group == nil {
		t.Fatal("the session started no server")
	}

	res, err := group.CallTool(context.Background(), "fixture/echo", json.RawMessage(`{"text":"hi","env":["POO_TEST_CREDENTIAL","CRED"]}`))
	if err != nil {
		t.Fatalf("calling the echo tool: %v", err)
	}
	if len(res.Text) != 1 {
		t.Fatalf("the echo tool answered with %d text contents, want 1", len(res.Text))
	}
	var answer struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(res.Text[0]), &answer); err != nil {
		t.Fatalf("the echo tool's answer is not a report: %v\n%s", err, res.Text[0])
	}
	if got := answer.Env["POO_TEST_CREDENTIAL"]; got != "<unset>" {
		t.Errorf("the declared credential reached the server as %q, want it scrubbed from the host environment", got)
	}
	if got := answer.Env["CRED"]; got != "launched-by-the-parent" {
		t.Errorf("the manifest's explicit reference resolved to %q, want the credential the operator asked for", got)
	}
}

// TestMCPFailedLaunchClosesWhatItStartedAndNamesTheServer covers the
// failed launch: a session that cannot start one of its selected
// servers is never built, the servers that did start stop with the
// failure, and the failure names the server that did not start.
func TestMCPFailedLaunchClosesWhatItStartedAndNamesTheServer(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer(), "two": stdioServer()}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "one, two")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	failure := errors.New("the process refused")
	launcher := &recordingLauncher{fails: map[string]error{"two": failure}}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	_, err = runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", t.TempDir()))
	if err == nil {
		t.Fatal("the session was built with a server that did not start")
	}
	var settingsErr *config.Error
	if !errors.As(err, &settingsErr) {
		t.Fatalf("the failure is %T, want a settings error", err)
	}
	if settingsErr.Field != "mcp.paths" {
		t.Errorf("the failure is about %q, want mcp.paths", settingsErr.Field)
	}
	if !strings.Contains(settingsErr.Message, `"two"`) {
		t.Errorf("the failure says %q, want the server two named", settingsErr.Message)
	}
	if !errors.Is(settingsErr.Err, failure) {
		t.Errorf("the failure underneath is %v, want the launcher's own", settingsErr.Err)
	}
	starts := launcher.recorded()
	if len(starts) != 2 {
		t.Fatalf("the failed session launched %q, want both selected servers tried", starts)
	}
	// The whole selection went out as one launch: two servers, one
	// launcher call.
	if calls := launcher.launchCalls(); calls != 1 {
		t.Errorf("the two-server selection called the launcher %d times, want one", calls)
	}
	// The server that started stopped with the failure: a session that
	// was never built owns no process.
	if closes := launcher.runnings[0].closes(); closes != 1 {
		t.Errorf("the first server was closed %d times, want once with the failure", closes)
	}
}

// childCloser closes a real child process the test started.
type childCloser struct {
	// kill stops the process and waits for it.
	kill func() error
}

// Close stops the child.
func (c childCloser) Close() error { return c.kill() }

// Offered returns no entry: the handle stands for a child process, and the
// test reads none of its tools.
func (childCloser) Offered() []cli.Offered { return nil }

// Servers returns no view: the handle stands for a child process, and the
// test reads no server of it.
func (childCloser) Servers() []config.MCPServer { return nil }

// Subscribes reports that the child advertises nothing: no feed is
// declared for one.
func (childCloser) Subscribes(server string) bool { return false }

// ResourceFeed is never called: no feed is declared for the child.
func (childCloser) ResourceFeed(server, uri string) core.FeedRunner {
	return func(context.Context, core.FeedIO) error { return nil }
}

// failingSessionStart is a session-start hook that always fails.
type failingSessionStart struct{}

// SessionStart fails.
func (failingSessionStart) SessionStart(core.HookContext) (core.StartDecision, error) {
	return core.StartDecision{}, errors.New("the hook failed")
}

// TestMCPConstructionFailureLeavesNoChild covers the construction's
// rollback: a session that fails after it attached stops what it
// started, so a construction failure leaves no child process behind.
func TestMCPConstructionFailureLeavesNoChild(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "one")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	var pids []int
	launcher := func(context.Context, config.MCPLaunchSelection) (config.MCPRunning, error) {
		// A real child, because the rollback's promise is about
		// processes: a fake handle cannot prove one is gone.
		child := osexec.Command("sleep", "60")
		if err := child.Start(); err != nil {
			return nil, err
		}
		pids = append(pids, child.Process.Pid)
		return childCloser{kill: func() error {
			_ = child.Process.Kill()
			return child.Wait()
		}}, nil
	}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	_, err = runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", t.TempDir()),
		core.WithSessionStart(failingSessionStart{}))
	if err == nil {
		t.Fatal("the session was built with a failing session_start hook")
	}
	for _, pid := range pids {
		// The rollback ran the closer before the failure was returned,
		// so the child is stopped and reaped already; the poll is the
		// reaping's own bound, not a wait for the failure.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if !processAlive(pid) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the failed construction left the child %d behind", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// TestMCPAttachComposesWithTheCallerAttach covers the composition the
// build's attach answers to: a caller of CreateSession or ResumeSession
// that names its own attach with WithSessionAttach does not lose the
// build's — the profile's selected servers start, the caller's attach
// runs after them, and closing the session closes both.
func TestMCPAttachComposesWithTheCallerAttach(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "one")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	launcher := &recordingLauncher{}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	var callerRuns, callerCloses int
	caller := func(context.Context, *core.Attach) (func() error, error) {
		callerRuns++
		// The build's attach runs first: the server it started is
		// already recorded when the caller's attach runs.
		if starts := launcher.recorded(); len(starts) != 1 {
			t.Errorf("the caller's attach ran with %d servers started, want the build's one attached first", len(starts))
		}
		return func() error { callerCloses++; return nil }, nil
	}
	workDir := t.TempDir()
	sess, err := runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", workDir),
		core.WithSessionAttach(caller))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if starts := launcher.recorded(); len(starts) != 1 || starts[0] != "one@s1@"+workDir {
		t.Fatalf("the session with a caller attach launched %q, want the selected server with the session's values", starts)
	}
	if callerRuns != 1 {
		t.Errorf("the caller's attach ran %d times, want once", callerRuns)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if closes := launcher.runnings[0].closes(); closes != 1 {
		t.Errorf("the session's server was closed %d times, want once", closes)
	}
	if callerCloses != 1 {
		t.Errorf("the caller's attach was closed %d times, want once", callerCloses)
	}
}

// TestMCPCallerAttachFailureClosesTheServersItStarted covers the
// composition's failure: when the caller's attach fails after the
// build's started, the construction fails and nothing the build's
// attach started survives it.
func TestMCPCallerAttachFailureClosesTheServersItStarted(t *testing.T) {
	path := mcpManifest(t, map[string]any{"one": stdioServer()}, nil)
	settings, err := config.Parse([]byte(theSelectingSettings(t, path, "picky", "one")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	launcher := &recordingLauncher{}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, MCPLauncher: launcher.launch, WorkingDir: t.TempDir()})
	defer runtime.Store.Close()

	_, err = runtime.CreateSession(context.Background(), runtime.Store, theCreatedRecord("picky", t.TempDir()),
		core.WithSessionAttach(func(context.Context, *core.Attach) (func() error, error) {
			return nil, errors.New("the caller's attach failed")
		}))
	if err == nil {
		t.Fatal("the session was built with a failing caller attach")
	}
	if !strings.Contains(err.Error(), "the caller's attach failed") {
		t.Errorf("the failure says %q, want the caller's attach named", err)
	}
	if starts := launcher.recorded(); len(starts) != 1 {
		t.Errorf("the failed session launched %q, want the build's attach to have run first", starts)
	}
	if len(launcher.runnings) != 1 {
		t.Fatalf("the failed session holds %d running handles, want the build's one", len(launcher.runnings))
	}
	if closes := launcher.runnings[0].closes(); closes != 1 {
		t.Errorf("the failed session's server was closed %d times, want the rollback to have closed it", closes)
	}
}
