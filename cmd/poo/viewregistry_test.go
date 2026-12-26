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
		"reading": map[string]any{
			"description": "Read a JSON value", "command": []string{"/bin/sh", "-c", `printf '%s' "$1"; echo warning >&2`, "reading"},
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "string"}}},
			"bindings":    []any{map[string]any{"property": "data", "style": "positional"}}, "output": map[string]any{"mode": "json"},
		},
		"failing": map[string]any{
			"description": "Print a JSON object, then exit nonzero",
			"command":     []string{"/bin/sh", "-c", `printf '{"ok":true}'; exit 1`},
			"inputSchema": map[string]any{"type": "object", "additionalProperties": false},
			"output":      map[string]any{"mode": "json"},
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

func TestRendererGetsOnlyDecodedValues(t *testing.T) {
	runner := registryRunner(probeManifest(t), hook.ProbeEnv{Executor: bash.NewLocal()})
	for _, data := range []string{`{"returncode":0}`, `null`, `bad`, `"` + strings.Repeat("x", 31000) + `"`} {
		got, err := runner.Run(t.Context(), viewhost.RegistryCall{Dir: t.TempDir(), Command: "reading", Args: map[string]any{"data": data}, RequireJSON: true})
		if data == `{"returncode":0}` {
			if err != nil || got != data {
				t.Errorf("valid JSON: %q %v", got, err)
			}
		} else if err == nil {
			t.Errorf("unexpected success for %.10s", data)
		}
	}
	// A JSON-mode entry that prints a valid value and then exits
	// nonzero is a failure, not a value: the guard reports the error
	// and returns no payload, so a renderer cannot mistake the
	// failure envelope for the command's JSON result.
	got, err := runner.Run(t.Context(), viewhost.RegistryCall{Dir: t.TempDir(), Command: "failing", RequireJSON: true})
	if err == nil || got != "" {
		t.Errorf("nonzero JSON entry: got %q, err %v, want an error and no payload", got, err)
	}
}

func TestTheRegistryRunnerRunsTheSessionEntry(t *testing.T) {
	catalog := probeManifest(t)
	executor := &recordingExecutor{inner: bash.NewLocal()}
	// The session's environment is the only source a manifest resolves
	// against, so a name it does not hold is a name the command cannot
	// read.
	env := []string{"PATH=" + os.Getenv("PATH"), "FIXTURE_MARKER=visible"}
	runner := sessionRegistry(func(id string) (*cliregistry.Catalog, hook.ProbeEnv) {
		if id == "s1" {
			return catalog, hook.ProbeEnv{Executor: executor, Env: env}
		}
		return nil, hook.ProbeEnv{}
	})
	if _, err := runner.Run(t.Context(), viewhost.RegistryCall{SessionID: "s2", Command: "probe", Args: map[string]any{"name": "release-scout"}}); !isRefusal(err) {
		t.Fatalf("unregistered session err = %v, want RegistryRefusal", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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

// isRefusal reports that the error is the call's own refusal.
func isRefusal(err error) bool {
	var refusal *viewhost.RegistryRefusal
	return errors.As(err, &refusal)
}

func TestTheRegistryRunnerNeedsACatalogAndAnExecutor(t *testing.T) {
	if runner := registryRunner(nil, hook.ProbeEnv{Executor: bash.NewLocal()}); runner != nil {
		t.Error("a runner exists without a catalog")
	}
	if runner := registryRunner(probeManifest(t), hook.ProbeEnv{}); runner != nil {
		t.Error("a runner exists without an executor")
	}
}
