package bash_test

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

type scriptEnv map[string]core.Script

func (s scriptEnv) ResolveScript(engine, name string) (core.Script, error) {
	def, ok := s[name]
	if !ok {
		return core.Script{}, &unknownScript{name: name}
	}
	if def.Engine != engine {
		return core.Script{}, &wrongEngine{name: name, engine: def.Engine}
	}
	return def, nil
}

type unknownScript struct{ name string }

func (e *unknownScript) Error() string { return "unknown saved script " + e.name }

type wrongEngine struct{ name, engine string }

func (e *wrongEngine) Error() string {
	return "saved script " + e.name + " is a " + e.engine + " script"
}

func TestSavedBashUsesTheSavedSourceAndRevision(t *testing.T) {
	dir := t.TempDir()
	resolver := scriptEnv{"matching": {
		Name: "matching", Engine: core.ScriptEngineBash, Revision: 2, Sha256: "abc", Source: "printf '%s:%s' \"$1\" \"$2\"",
	}}
	tool := &bash.Tool{Timeout: 5 * time.Second}
	raw := []byte(`{"saved":"matching","args":["a b","$(echo bad)"]}`)
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir, Scripts: resolver})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	use, ok := prepared.(core.ScriptUser)
	if !ok || use.ScriptUse() == nil {
		t.Fatal("the prepared call carries no script reference")
	}
	if got := use.ScriptUse(); got.Name != "matching" || got.Revision != 2 || got.Sha256 != "abc" || got.Engine != core.ScriptEngineBash {
		t.Errorf("the script reference is %+v", got)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if res.IsError {
		t.Fatalf("the call failed: %s", res.Text)
	}
	obs := structured(t, res)
	if got := obs[bash.EnvelopeOutput]; got != "a b:$(echo bad)" {
		t.Errorf("output = %v, want the arguments bound as data", got)
	}
}

func TestBashInputArrivesOnStdinAndStderrIsDiagnostic(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}
	prepared, err := tool.Prepare([]byte(`{"command":"cat; echo note >&2","input":"hello\nworld\n"}`), core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	obs := structured(t, res)
	if got := obs[bash.EnvelopeOutput]; got != "hello\nworld\n" {
		t.Errorf("output = %q, want the stdin payload", got)
	}
	if got := obs[bash.EnvelopeStderr]; !strings.Contains(got.(string), "note") {
		t.Errorf("stderr = %v, want the diagnostic", got)
	}
}

func TestBashRefusesBothOrNeitherSource(t *testing.T) {
	tool := &bash.Tool{}
	for _, raw := range []string{
		`{"command":"true","saved":"x"}`,
		`{}`,
		`{"saved":"missing"}`,
		`{"command":"true","args":[1]}`,
	} {
		if _, err := tool.Prepare([]byte(raw), core.PrepareEnv{Scripts: scriptEnv{}}); err == nil {
			t.Errorf("Prepare(%s) succeeded, want a refusal", raw)
		}
	}
}

func TestBashReportsIncompleteStdinAsAnErrorWithTheOutputKept(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}
	input := strings.Repeat("secret", 1<<18)
	raw, _ := json.Marshal(map[string]any{"command": "echo ran; exit 0", "input": input})
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatalf("the incomplete stdin should be a result, not a Go error: %v", err)
	}
	if !res.IsError {
		t.Errorf("an incomplete stdin delivered every byte reported success: %s", res.Text)
	}
	obs := structured(t, res)
	if got := obs[bash.EnvelopeOutput]; got != "ran\n" {
		t.Errorf("output = %v, want the child's output kept", got)
	}
	if incomplete, _ := obs[bash.EnvelopeStdinIncomplete].(bool); !incomplete {
		t.Errorf("the observation does not say the stdin was incomplete: %v", obs)
	}
	if strings.Contains(res.Text, "secret") {
		t.Error("the observation leaked the input")
	}
}

func TestBashReportsStderrOverflowWithItsTail(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second, ObservationCap: 200}
	// Write more than the 1 MiB capture cap to stderr only, ending with a
	// marker that must survive as the rolling tail.
	command := `head -c 1400000 /dev/zero | tr '\0' 'x' >&2; echo STDERR-TAIL-END >&2`
	prepared, err := tool.Prepare([]byte(mustJSON(map[string]any{"command": command})), core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	obs := structured(t, res)
	if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
		t.Errorf("stderr overflow did not set truncated: %v", obs)
	}
	if got := obs[bash.EnvelopeOutput]; got != "" {
		t.Errorf("stdout was %v, want empty when only stderr overflowed", got)
	}
	head, _ := obs[bash.EnvelopeStderrHead].(string)
	tail, _ := obs[bash.EnvelopeStderrTail].(string)
	if !strings.HasPrefix(head, "xxxx") {
		t.Errorf("stderr_head = %q, want the captured prefix", head)
	}
	if !strings.Contains(tail, "STDERR-TAIL-END") {
		t.Errorf("stderr_tail = %q, want the real stderr end", tail)
	}
}

func TestInlineBashKeepsItsShellAsDollarZero(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"command":"printf %s \"$0\""}`, pooexec.BashPath()},
		{`{"command":"printf %s \"$0\"","args":["x"]}`, pooexec.BashPath()},
	} {
		prepared, err := tool.Prepare([]byte(tc.raw), core.PrepareEnv{WorkingDir: dir})
		if err != nil {
			t.Fatalf("preparing: %v", err)
		}
		res, err := tool.Call(t.Context(), prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: []string{"PATH=/usr/bin:/bin"}})
		if err != nil {
			t.Fatalf("calling: %v", err)
		}
		got, _ := structured(t, res)[bash.EnvelopeOutput].(string)
		if !dollarZeroMatches(got, tc.want) {
			t.Errorf("%s: $0 = %v, want %s", tc.raw, got, tc.want)
		}
	}
}

// dollarZeroMatches reports whether got names the shell want. Git Bash
// reports the shell's own POSIX path (usually /usr/bin/bash) rather than
// the Windows path it was launched by, so the Windows check compares the
// executable name.
func dollarZeroMatches(got, want string) bool {
	if got == want {
		return true
	}
	if runtime.GOOS != "windows" {
		return false
	}
	base := got
	if i := strings.LastIndexAny(base, `\/`); i >= 0 {
		base = base[i+1:]
	}
	return strings.EqualFold(base, "bash") || strings.EqualFold(base, "bash.exe")
}

func TestBashAskSummaryShowsArgumentsAndStdin(t *testing.T) {
	tool := &bash.Tool{}
	prepared, err := tool.Prepare([]byte(`{"command":"cat","args":["a b","$(echo x)"],"input":"secret\n"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}
	asked, ok := prepared.(core.AskSummaryer)
	if !ok {
		t.Fatal("bash does not implement AskSummaryer")
	}
	got := asked.AskSummary()
	for _, want := range []string{"cat", "$1: \"a b\"", "$2: \"$(echo x)\"", "stdin: \"secret\\n\""} {
		if !strings.Contains(got, want) {
			t.Errorf("AskSummary = %q, want it to contain %q", got, want)
		}
	}
	// A huge input is clipped so it cannot hide the command.
	raw, _ := json.Marshal(map[string]any{"command": "cat", "input": strings.Repeat("x", 2000)})
	prepared, err = tool.Prepare(raw, core.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing large input: %v", err)
	}
	if got := prepared.(core.AskSummaryer).AskSummary(); len(got) > 700 || !strings.Contains(got, "more characters") {
		t.Errorf("AskSummary kept %d characters for a large input, want it clipped", len(got))
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
