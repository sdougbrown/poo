package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/cliregistry"
	"github.com/sdougbrown/poo/ui/viewhost"
)

// probeManifest writes a registry with two tools: one that prints its name
// argument, the session its environment resolved, a marker and its working
// directory; and one whose manifest reads a variable the session lacks.
func probeManifest(t *testing.T) *cliregistry.Catalog {
	t.Helper()
	manifest := map[string]any{"version": 1, "tools": map[string]any{
		"probe": map[string]any{
			"description": "Print the name, the session, the marker and the directory",
			"command":     []string{"/bin/sh", "-c", `printf '%s|%s|%s|%s' "$1" "$SESSION" "$MARK" "$PWD"`, "probe"},
			"env":         map[string]string{"SESSION": "session:id", "MARK": "env:FIXTURE_MARKER"},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
			"bindings": []any{
				map[string]any{"property": "name", "style": "positional"},
			},
		},
		"needs": map[string]any{
			"description": "Read a variable the session lacks",
			"command":     []string{"/bin/sh", "-c", "true"},
			"env":         map[string]string{"GONE": "env:HIDDEN"},
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
	}}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "registry.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err := cliregistry.Load(path)
	if err != nil {
		t.Fatalf("loading the registry: %v", err)
	}
	return catalog
}

// recordingExecutor records every command it is asked to start, then runs
// it for real.
type recordingExecutor struct {
	inner  exec.Executor
	mu     sync.Mutex
	starts []exec.Command
}

func (r *recordingExecutor) Name() string { return r.inner.Name() }

func (r *recordingExecutor) Start(ctx context.Context, command exec.Command, out io.Writer) (exec.Process, error) {
	r.mu.Lock()
	r.starts = append(r.starts, command)
	r.mu.Unlock()
	return r.inner.Start(ctx, command, out)
}

func (r *recordingExecutor) started() []exec.Command {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]exec.Command(nil), r.starts...)
}

func TestTheRegistryRunnerRunsTheSessionEntry(t *testing.T) {
	catalog := probeManifest(t)
	executor := &recordingExecutor{inner: bash.NewLocal()}
	// The session's environment is the only source a manifest resolves
	// against, so a name it does not hold is a name the command cannot
	// read.
	env := []string{"PATH=" + os.Getenv("PATH"), "FIXTURE_MARKER=visible"}
	runner := registryRunner(catalog, nil, hook.ProbeEnv{Executor: executor, Env: env})
	if runner == nil {
		t.Fatal("the runner is nil with a catalog and an executor")
	}
	dir := t.TempDir()
	result, err := runner.Run(context.Background(), viewhost.RegistryCall{
		SessionID: "s1",
		Dir:       dir,
		Command:   "probe",
		Args:      map[string]any{"name": "release-scout"},
	})
	if err != nil {
		t.Fatalf("running the entry: %v", err)
	}
	want := "release-scout|s1|visible|" + dir
	if !strings.Contains(result, want) {
		t.Errorf("the answer is %q, want it to carry %q", result, want)
	}

	starts := executor.started()
	if len(starts) != 1 {
		t.Fatalf("the executor started %d commands, want 1", len(starts))
	}
	if starts[0].Dir != dir {
		t.Errorf("the command ran in %q, want the session's %q", starts[0].Dir, dir)
	}

	// A name the catalog does not hold refuses before any process.
	if _, err := runner.Run(context.Background(), viewhost.RegistryCall{
		SessionID: "s1", Dir: dir, Command: "absent",
	}); !isRefusal(err) {
		t.Errorf("an unknown entry returned %v, want a registry refusal", err)
	}
	if n := len(executor.started()); n != 1 {
		t.Errorf("an unknown entry started %d commands", n-1)
	}
	// The registry's schema is the check: a required argument left out
	// refuses before any process. The empty object is a valid args value,
	// so the refusal is the schema's, not the decoder's.
	if _, err := runner.Run(context.Background(), viewhost.RegistryCall{
		SessionID: "s1", Dir: dir, Command: "probe", Args: map[string]any{},
	}); !isRefusal(err) {
		t.Errorf("a call without its required argument returned %v, want a registry refusal", err)
	}
	if n := len(executor.started()); n != 1 {
		t.Errorf("a call without its required argument started %d commands", n-1)
	}
	// A manifest reference the session's environment cannot resolve is the
	// environment's failure, not the call's: the host reports it apart.
	if _, err := runner.Run(context.Background(), viewhost.RegistryCall{
		SessionID: "s1", Dir: dir, Command: "needs",
	}); err == nil || isRefusal(err) {
		t.Errorf("an unresolved env binding returned %v, want an execution failure", err)
	}
	if n := len(executor.started()); n != 1 {
		t.Errorf("an unresolved env binding started %d commands", n-1)
	}
}

// TestTheRegistryRunnerHoldsThePolicysDeny covers the policy's word on the
// call: a deny rule holds even for the person's own slash command, and an ask
// runs, because typing the command is the confirmation it waits for.
func TestTheRegistryRunnerHoldsThePolicysDeny(t *testing.T) {
	catalog := probeManifest(t)
	executor := &recordingExecutor{inner: bash.NewLocal()}
	probes := hook.ProbeEnv{Executor: executor, Env: []string{"PATH=" + os.Getenv("PATH"), "FIXTURE_MARKER=visible"}}
	dir := t.TempDir()
	call := viewhost.RegistryCall{
		SessionID: "s1", Dir: dir, Command: "probe", Args: map[string]any{"name": "x"},
	}

	denied, err := perm.New(perm.Options{
		Rules: []perm.Rule{{Tool: "call_cli", CommandPrefix: "probe", Action: perm.ActionDeny}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registryRunner(catalog, denied, probes).Run(context.Background(), call); !isRefusal(err) {
		t.Errorf("a denied command returned %v, want a registry refusal", err)
	}
	if n := len(executor.started()); n != 0 {
		t.Errorf("a denied command started %d commands", n)
	}

	asking, err := perm.New(perm.Options{Unmatched: perm.ActionAsk})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registryRunner(catalog, asking, probes).Run(context.Background(), call); !isAsk(err) {
		t.Errorf("an asked command returned %v, want the confirmation", err)
	}
	if n := len(executor.started()); n != 0 {
		t.Errorf("an asked command started %d commands before the person answered", n)
	}
	confirmed := call
	confirmed.Confirm = true
	if _, err := registryRunner(catalog, asking, probes).Run(context.Background(), confirmed); err != nil {
		t.Errorf("a confirmed command returned %v, want it to run", err)
	}
	if n := len(executor.started()); n != 1 {
		t.Errorf("a confirmed command started %d commands, want 1", n)
	}
}

// isAsk reports that the error is the policy's ask.
func isAsk(err error) bool {
	var ask *viewhost.RegistryAsk
	return errors.As(err, &ask)
}

// isRefusal reports that the error is the call's own refusal.
func isRefusal(err error) bool {
	var refusal *viewhost.RegistryRefusal
	return errors.As(err, &refusal)
}

func TestTheRegistryRunnerNeedsACatalogAndAnExecutor(t *testing.T) {
	if runner := registryRunner(nil, nil, hook.ProbeEnv{Executor: bash.NewLocal()}); runner != nil {
		t.Error("a runner exists without a catalog")
	}
	if runner := registryRunner(probeManifest(t), nil, hook.ProbeEnv{}); runner != nil {
		t.Error("a runner exists without an executor")
	}
}
