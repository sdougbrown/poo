package bash_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

func spillCallArgs(t *testing.T, command string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	return raw
}

func TestCloseRemovesSessionSpillFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)

	tool := bash.New()
	tool.ObservationCap = 4
	tr := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{
			Name:      "bash",
			Arguments: spillCallArgs(t, `printf 'old\routput-123\r\n'`),
			ID:        "c1",
		}}},
		pootest.Turn{Text: "done"},
	)
	sink := pootest.NewSink()
	sess, err := core.New(core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": tool},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: dir,
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	if _, err := sess.Prompt(context.Background(), "run it"); err != nil {
		t.Fatalf("prompting: %v", err)
	}
	if _, err := sess.Wait(context.Background()); err != nil {
		t.Fatalf("waiting: %v", err)
	}

	var obs map[string]any
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "bash" {
			if err := json.Unmarshal(r.Structured, &obs); err != nil {
				t.Fatalf("decoding the tool result: %v", err)
			}
		}
	}
	path := text(obs, bash.EnvelopeOutputFile)
	if path == "" {
		t.Fatalf("the spilling command left no output_file: %v", obs)
	}
	if _, err := os.ReadFile(path); err != nil {
		t.Fatalf("the spill file is not readable while the session is open: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("closing the session left the spill file behind: %v", err)
	}
}

func TestSpillBudgetEvictsOldestFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	tool := bash.New(bash.WithSpillBudget(2, 1<<20))
	tool.ObservationCap = 4

	commands := []string{
		`printf 'a\rfirst\n'`,
		`printf 'b\rsecond\n'`,
		`printf 'c\rthird\n'`,
	}
	var paths []string
	for _, command := range commands {
		obs := structured(t, call(t, tool, command, core.ToolEnv{SessionID: "s1"}))
		path := text(obs, bash.EnvelopeOutputFile)
		if path == "" {
			t.Fatalf("%q left no output_file: %v", command, obs)
		}
		paths = append(paths, path)
	}
	if _, err := os.Stat(paths[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the oldest spill file was not evicted: %v", err)
	}
	for _, path := range paths[1:] {
		if _, err := os.ReadFile(path); err != nil {
			t.Errorf("the newer spill file %s is not readable: %v", path, err)
		}
	}
}

func TestCloseSessionRemovesOnlyItsSessionFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	tool := bash.New()
	tool.ObservationCap = 4
	command := `printf 'a\rfirst\n'`

	first := text(structured(t, call(t, tool, command, core.ToolEnv{SessionID: "s1"})), bash.EnvelopeOutputFile)
	second := text(structured(t, call(t, tool, command, core.ToolEnv{SessionID: "s2"})), bash.EnvelopeOutputFile)
	if first == "" || second == "" {
		t.Fatalf("missing spill files: %q %q", first, second)
	}
	if err := tool.CloseSession("s1"); err != nil {
		t.Fatalf("closing session s1: %v", err)
	}
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("closing s1 left its spill file behind: %v", err)
	}
	if _, err := os.ReadFile(second); err != nil {
		t.Errorf("closing s1 removed s2's spill file: %v", err)
	}
	if err := tool.Close(); err != nil {
		t.Fatalf("closing the tool: %v", err)
	}
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("closing the tool left the spill file behind: %v", err)
	}
}
