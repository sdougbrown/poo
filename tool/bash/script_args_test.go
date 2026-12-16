package bash_test

import (
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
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
