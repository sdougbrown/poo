package config_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
)

// The asker chain is the one list whose emptiness says something: an
// explicit empty list is a chain with no askers, and an absent list
// takes the binary's default chain.

// TestAnEmptyAskerChainIsNotAnAbsentOne covers the decode in the three
// formats: the key's presence survives to the settings, and an empty
// chain is a chain the settings name.
func TestAnEmptyAskerChainIsNotAnAbsentOne(t *testing.T) {
	tests := []struct {
		format config.Format
		absent string
		empty  string
		named  string
	}{
		{
			format: config.FormatJSON,
			absent: `{"version": 1}`,
			empty:  `{"version": 1, "permission": {"askers": []}}`,
			named:  `{"version": 1, "permission": {"askers": ["wire"]}}`,
		},
		{
			format: config.FormatTOML,
			absent: "version = 1\n",
			empty:  "version = 1\n[permission]\naskers = []\n",
			named:  "version = 1\n[permission]\naskers = [\"wire\"]\n",
		},
		{
			format: config.FormatYAML,
			absent: "version: 1\n",
			empty:  "version: 1\npermission:\n  askers: []\n",
			named:  "version: 1\npermission:\n  askers: [wire]\n",
		},
	}
	for _, tt := range tests {
		t.Run(string(tt.format), func(t *testing.T) {
			absent := parseSettings(t, tt.absent, tt.format)
			if absent.Permission.AskersNamed() {
				t.Error("the absent chain is named, want it to take the binary's own chain")
			}

			empty := parseSettings(t, tt.empty, tt.format)
			if !empty.Permission.AskersNamed() {
				t.Error("the empty chain is not named, want the settings to have named it")
			}
			if len(empty.Permission.Askers) != 0 {
				t.Errorf("the empty chain holds %v, want no askers", empty.Permission.Askers)
			}

			named := parseSettings(t, tt.named, tt.format)
			if !named.Permission.AskersNamed() {
				t.Error("the named chain is not named")
			}
			if len(named.Permission.Askers) != 1 || named.Permission.Askers[0] != "wire" {
				t.Errorf("the named chain is %v, want [wire]", named.Permission.Askers)
			}
		})
	}
}

// TestTheBuildKeepsAnEmptyChainEmpty covers the build: an explicit
// empty chain asks nobody, and an absent one takes the binary's askers.
//
// The warning is how the difference shows: a policy that can ask, with
// no asker that can ever answer, warns about the fallback.
func TestTheBuildKeepsAnEmptyChainEmpty(t *testing.T) {
	tests := []struct {
		name    string
		askers  string
		askers0 int
		warns   bool
	}{
		{name: "absent", askers: "", askers0: 1, warns: false},
		{name: "empty", askers: "  askers: []\n", askers0: 0, warns: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &askClient{}
			runtime := askerRuntime(t, theModelSettings, tt.askers, client)
			if got := len(runtime.Askers); got != tt.askers0 {
				t.Errorf("the chain holds %d asker(s), want %d", got, tt.askers0)
			}
			if warned := runtime.Warning != ""; warned != tt.warns {
				t.Errorf("the warning is %q, want a warning: %t", runtime.Warning, tt.warns)
			}
		})
	}
}

// wireAskerReason is the schema's own account of the capability the
// chain needs, and what a build without it warns.
const wireAskerReason = "this runtime has none"

// TestASettingsNamedAskerTheRuntimeCannotProvideIsDropped covers the
// chain a shared settings file names: a runtime without the capability
// an asker needs leaves it out and says why, because the file is the
// operator's and the front doors that have the capability accept it.
func TestASettingsNamedAskerTheRuntimeCannotProvideIsDropped(t *testing.T) {
	tests := []struct {
		name    string
		askers  string
		askers0 int
	}{
		{name: "the only asker", askers: "  askers: [wire]\n", askers0: 0},
		{name: "one of two", askers: "  askers: [decide, wire]\n", askers0: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runtime := askerRuntime(t, withDecider, tt.askers, nil)
			if got := len(runtime.Askers); got != tt.askers0 {
				t.Fatalf("the chain holds %d asker(s), want %d", got, tt.askers0)
			}
			if !strings.Contains(runtime.Warning, wireAskerReason) {
				t.Errorf("the warning is %q, want the settings' reason for the missing capability", runtime.Warning)
			}
		})
	}
}

// TestTheRuntimeWithTheWireKeepsTheSettingsChain covers the runtime
// that has the capability: the same settings keep the asker, and there
// is nothing to warn about.
func TestTheRuntimeWithTheWireKeepsTheSettingsChain(t *testing.T) {
	runtime := askerRuntime(t, withDecider, "  askers: [wire]\n", &askClient{})
	if got := len(runtime.Askers); got != 1 {
		t.Fatalf("the chain holds %d asker(s), want 1", got)
	}
	if runtime.Warning != "" {
		t.Errorf("the warning is %q, want none: the chain kept every asker it named", runtime.Warning)
	}
}

// TestTheBinarysOwnChainLosesTheAskerItsRuntimeCannotProvide covers the
// chain the binary names itself: the capability is the runtime's, so
// the same degrade applies, and the settings schema speaks for that
// chain too.
func TestTheBinarysOwnChainLosesTheAskerItsRuntimeCannotProvide(t *testing.T) {
	runtime := askerRuntime(t, theModelSettings, "", nil)
	if got := len(runtime.Askers); got != 0 {
		t.Fatalf("the chain holds %d asker(s), want 0: the runtime has no wire", got)
	}
	if !strings.Contains(runtime.Warning, wireAskerReason) {
		t.Errorf("the warning is %q, want the settings' reason for the missing capability", runtime.Warning)
	}
}

// TestAnAskerTheSettingsDoNotKnowStillFailsTheBuild covers the other
// side: a name the settings system does not know is an operator's typo,
// and the settings refuse it whatever the runtime can provide.
func TestAnAskerTheSettingsDoNotKnowStillFailsTheBuild(t *testing.T) {
	document := theModelSettings + "permission:\n  askers: [wire, wirre]\n"
	_, err := config.Parse([]byte(document), config.FormatYAML)
	if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
		t.Fatalf("the failure's code is %q, want %q", code, config.CodeInvalid)
	}
	if field, ok := config.FieldOf(err); !ok || field != "permission.askers[1]" {
		t.Errorf("the failure names the field %q, want permission.askers[1]", field)
	}
}

// TestTheEmptyChainDoesNotAskTheWire covers the session: an ask rule
// with no askers resolves to its fallback at once, and a capable wire
// client is never asked.
func TestTheEmptyChainDoesNotAskTheWire(t *testing.T) {
	client := &askClient{}
	runtime := askerRuntime(t, theModelSettings, "  askers: []\n", client)
	transport, session, elapsed := runWithTheReadCall(t, runtime)

	asks := client.asks
	if len(asks) != 0 {
		t.Fatalf("the client was asked %d time(s), want 0: the chain has no askers", len(asks))
	}
	// The chain timeout is a minute, and nothing was asked, so the ask
	// cannot have waited on a budget.
	if elapsed > 30*time.Second {
		t.Errorf("the ask took %s, want no wait: nothing was asked", elapsed)
	}
	answered := permissionAnswers(t, session)
	if len(answered) != 1 {
		t.Fatalf("the session emitted %d answer event(s), want 1", len(answered))
	}
	if answered[0].Payload["provenance"] != core.ProvenanceNoAsker {
		t.Errorf("the answer's provenance is %q, want %q", answered[0].Payload["provenance"], core.ProvenanceNoAsker)
	}
	if answered[0].Payload["answered_by"] != "fallback" {
		t.Errorf("the answer's answered_by is %q, want the fallback", answered[0].Payload["answered_by"])
	}
	if text := requestText(transport); strings.Contains(text, fixtureReadText) {
		t.Errorf("the model read the file, want the fallback to have refused the call: %q", text)
	}
	if text := requestText(transport); !strings.Contains(text, "denied by fallback") {
		t.Errorf("the model saw %q, want the ask's refusal", text)
	}
}

// TestAnAbsentChainAsksTheWire covers the other side: the same session,
// with the chain absent, asks the client the binary offers.
func TestAnAbsentChainAsksTheWire(t *testing.T) {
	client := &askClient{}
	runtime := askerRuntime(t, theModelSettings, "", client)
	transport, session, _ := runWithTheReadCall(t, runtime)

	asks := client.asks
	if len(asks) != 1 {
		t.Fatalf("the client was asked %d time(s), want 1: the binary's chain is the wire", len(asks))
	}
	answered := permissionAnswers(t, session)
	if len(answered) != 1 {
		t.Fatalf("the session emitted %d answer event(s), want 1", len(answered))
	}
	if answered[0].Payload["provenance"] != core.ProvenanceAnswered {
		t.Errorf("the answer's provenance is %q, want %q", answered[0].Payload["provenance"], core.ProvenanceAnswered)
	}
	if text := requestText(transport); !strings.Contains(text, fixtureReadText) {
		t.Errorf("the model saw %q, want the file's text", text)
	}
}

// fixtureReadText is the text of the file the session reads.
const fixtureReadText = "fixture-readable-text"

// parseSettings decodes a settings document, failing the test when it
// does not.
func parseSettings(t *testing.T, document string, format config.Format) *config.Settings {
	t.Helper()
	settings, err := config.Parse([]byte(document), format)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return settings
}

// askerRuntime builds the code profile's runtime from a settings
// document whose chain is the given YAML snippet, with a wire client
// the chain may ask. It fails the test when the build does.
func askerRuntime(t *testing.T, base, askers string, client perm.Client) *config.Runtime {
	t.Helper()
	document := base + `permission:
  rules:
    - tool: read
      action: ask
  chain_timeout_s: 60
` + askers + "session:\n  dir: " + t.TempDir() + "\n"
	settings := parseSettings(t, document, config.FormatYAML)
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		Askers:         []string{"wire"},
		Wire:           client,
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	t.Cleanup(func() {
		if runtime.Store != nil {
			runtime.Store.Close()
		}
	})
	return runtime
}

// runWithTheReadCall runs a session that reads a file in its working
// directory, and returns the transport, the session and how long the
// run took.
func runWithTheReadCall(t *testing.T, runtime *config.Runtime) (*pootest.Transport, *core.Session, time.Duration) {
	t.Helper()
	workDir := t.TempDir()
	path := filepath.Join(workDir, "note.txt")
	if err := os.WriteFile(path, []byte(fixtureReadText+"\n"), 0o600); err != nil {
		t.Fatalf("writing the fixture: %v", err)
	}
	arguments, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		t.Fatalf("encoding the arguments: %v", err)
	}
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{Name: "read", ID: "c1", Arguments: arguments}}},
		pootest.Turn{Text: "done"},
	)
	runtime.Options.Transport = transport
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "logged",
			CreatedAt:  "2026-10-22T12:00:00Z",
			WorkingDir: workDir,

			Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
	session, err := runtime.CreateSession(context.Background(), runtime.Store, created)
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	start := time.Now()
	if _, err := session.Prompt(context.Background(), "read the note"); err != nil {
		t.Fatalf("prompting: %v", err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	return transport, session, time.Since(start)
}

// requestText returns the block text of every message the last provider
// request carried, tool results included.
func requestText(transport *pootest.Transport) string {
	requests := transport.Requests()
	if len(requests) == 0 {
		return ""
	}
	var text strings.Builder
	for _, message := range requests[len(requests)-1].Messages {
		for _, block := range message.Content {
			text.WriteString(block.Text)
			text.WriteString("\n")
		}
	}
	return text.String()
}

// permissionAnswers returns the session's answered events.
func permissionAnswers(t *testing.T, session *core.Session) []core.Event {
	t.Helper()
	var answers []core.Event
	for _, event := range session.Events() {
		if event.Name == core.EventPermissionAnswered {
			answers = append(answers, event)
		}
	}
	return answers
}

// TestTheWarningNamesTheAskerTheBuildDropped covers a binary whose own chain
// asks for both askers this runtime cannot serve: the decide asker is skipped
// for want of a decider model, the wire asker is dropped for want of a client,
// and the warning is about the one that was dropped.
func TestTheWarningNamesTheAskerTheBuildDropped(t *testing.T) {
	settings := parseSettings(t, theModelSettings+"session:\n  dir: "+t.TempDir()+"\n", config.FormatYAML)
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		Askers:         []string{"decide", "wire"},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	t.Cleanup(func() {
		if runtime.Store != nil {
			runtime.Store.Close()
		}
	})
	if got := len(runtime.Askers); got != 0 {
		t.Fatalf("the chain holds %d asker(s), want 0", got)
	}
	if !strings.Contains(runtime.Warning, "wire") {
		t.Errorf("the warning is %q, want the wire asker's reason", runtime.Warning)
	}
	if strings.Contains(runtime.Warning, "decider") {
		t.Errorf("the warning is %q, want nothing about the decider: that asker was skipped, not dropped", runtime.Warning)
	}
}

// TestAMissingDeciderModelNamesTheModel covers the chain naming the decide
// asker while roles.decider points at a model the catalog does not hold. The
// schema's rule speaks for settings with no decider role at all, so the build
// names the model it could not resolve rather than repeating that reason.
func TestAMissingDeciderModelNamesTheModel(t *testing.T) {
	document := withoutDeciderModel + "permission:\n  askers: [decide]\n"
	settings := parseSettings(t, document, config.FormatYAML)
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		Askers:         []string{"decide"},
	})
	if err == nil {
		t.Fatal("the runtime built, want a failure")
	}
	code, ok := config.CodeOf(err)
	if !ok || code != config.CodeUnavailable {
		t.Fatalf("the failure is %v, want an unavailable field", err)
	}
	if field, ok := config.FieldOf(err); !ok || field != "permission.askers" {
		t.Errorf("the failure names %q, want permission.askers", field)
	}
	if !strings.Contains(err.Error(), "missing-model") {
		t.Errorf("the failure is %q, want it to name the model it could not resolve", err)
	}
}
