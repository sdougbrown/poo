package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

// The restore: a session rebuilt from the records of an earlier one.

// header returns a session header record for a test.
func header(sessionID string) *core.SessionCreatedRecord {
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:    sessionID,
			Mode:         "logged",
			CreatedAt:    "2026-01-01T00:00:00Z",
			WorkingDir:   "/tmp",
			Profile:      "code",
			Roles:        core.ModelRoles{Chat: &core.ModelInfo{Name: "fast", ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}}},
			Tools:        []core.ToolInfo{{Name: "echo", Class: core.ClassReadOnly, Background: core.BackgroundNever}},
			SettingsHash: "settings-1", Build: core.BuildInfo{Name: "poo", Version: "test"}},
	}
}

// restoreOptions builds the options a restore gets.
//
// The options are the ones the original session ran with, plus the
// catalog the compatibility check reads.
func restoreOptions(t *testing.T, tr core.ChatTransport, sink core.RecordSink) core.Options {
	t.Helper()
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Profiles = []core.Profile{{Name: "code", Tools: []core.ToolInfo{{Name: "echo", Class: core.ClassReadOnly}}}}
	opts.Models = map[string]core.ModelInfo{
		"fast": {Name: "fast", ModelID: "test-model", ContextLimit: 32768, Ops: []core.Op{core.OpChat, core.OpCompact}},
	}
	opts.SettingsHash = "settings-1"
	opts.Build = core.BuildInfo{Name: "poo", Version: "test"}
	return opts
}

func TestRestoreSwitchDoesNotReusePreviousModelsPrompt(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.PromptVariant = "old"
	opts.Prompt = []func(*prompt.Builder){func(b *prompt.Builder) {
		b.Set("family", "default prompt")
		b.SetVariant("family", "new", "fresh prompt")
	}}
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "new", PromptVariant: "new", ContextLimit: 32768, Ops: []core.Op{core.OpChat}}
	records := []core.Record{header("test"),
		&core.SystemPromptRecord{Text: "old model prompt"},
		&core.ModelsChangedRecord{From: "fast", To: "new"},
	}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.PromptState().Text; !strings.Contains(got, "fresh prompt") || strings.Contains(got, "old model prompt") {
		t.Fatalf("unexpected prompt after switch: %q", got)
	}
}

func TestRestoreSwitchKeepsPromptWhenModelIsUnchanged(t *testing.T) {
	for _, name := range []string{"switch back", "no catalog"} {
		t.Run(name, func(t *testing.T) {
			opts := restoreOptions(t, scripted(nil), &recordingSink{})
			records := []core.Record{header("test"),
				&core.SystemPromptRecord{Text: "recorded prompt"},
				&core.ModelsChangedRecord{From: "fast", To: "other"},
			}
			if name == "switch back" {
				records = append(records, &core.ModelsChangedRecord{From: "other", To: "fast"})
			} else {
				opts.Models = nil
			}
			s, _, err := core.Restore(opts, records)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if got := s.PromptState().Text; got != "recorded prompt" {
				t.Fatalf("lost recorded prompt: %q", got)
			}
		})
	}
}

func TestRestoreSwitchKeepsReasoningReset(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opening := header("test")
	opening.ReasoningEffort = "high"
	low := opts.Models["fast"]
	low.Name, low.ModelID = "low", "low"
	low.ReasoningLevels = []string{"low"}
	opts.Models["low"] = low
	records := []core.Record{opening,
		&core.ModelsChangedRecord{From: "fast", To: "low"},
		&core.ModelsChangedRecord{From: "low", To: "fast"},
	}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.ReasoningLevel(); got != "off" {
		t.Fatalf("reasoning after switching back = %q, want off", got)
	}
}

// TestRestoreSwitchKeepsTheRecordedToolsModeAfterASwitch covers the
// tools mode the switched restore sends: a live switch leaves the tools
// mode alone — setModelLocked replaces the transport, the model and the
// prompt, and never touches the tools mode — so the restore of a session
// that switched models keeps the mode the header recorded. A restore
// that took the switched model's declared mode instead would send the
// next request with a mode the live session never ran with.
func TestRestoreSwitchKeepsTheRecordedToolsModeAfterASwitch(t *testing.T) {
	created := header("test")
	created.ToolsMode = core.ToolsText
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.RestoreTransport = func(core.ModelInfo) (core.ChatTransport, error) { return scripted([]fakeResponse{{text: "done"}}), nil }
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "new", ContextLimit: 32768, Ops: []core.Op{core.OpChat}, Tools: core.ToolCalling{Mode: core.ToolsNative}}
	records := []core.Record{created, &core.ModelsChangedRecord{From: "fast", To: "new"}}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// The run.started record carries the mode the session sends: it is
	// what a resumed run records, and what the request's tools handling
	// follows. The sink is the one restoreOptions installed.
	sink := opts.Sink.(*recordingSink)
	runSession(t, s, "hello")
	var started *core.RunStartedRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.RunStartedRecord); ok {
			started = r
		}
	}
	if started == nil {
		t.Fatal("the restored run wrote no run.started record")
	}
	if got := started.ToolsMode; got != core.ToolsText {
		t.Errorf("the restored run's tools mode is %q, want the recorded %q", got, core.ToolsText)
	}
}

// TestRestoreSwitchKeepsTheRecordedEffortWhenTheNameIsRepointed covers
// the round trip the switch scan reads: the last record returns to the
// opening model's name, and the settings now point that name at another
// model_id. The effort decision is the recorded snapshot's to make — a
// repointed name supplies nothing, the way the non-switched path's guard
// reads — so a recorded level the restored model supports survives
// instead of being downgraded to off.
func TestRestoreSwitchKeepsTheRecordedEffortWhenTheNameIsRepointed(t *testing.T) {
	created := header("test")
	created.ReasoningEffort = "high"
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	// The opening model's name is repointed: same name, another model_id.
	// The new model cannot take the recorded "high" level.
	repointed := opts.Models["fast"]
	repointed.ModelID = "repointed-model"
	repointed.ReasoningLevels = []string{"low"}
	opts.Models["fast"] = repointed
	records := []core.Record{created,
		&core.ModelsChangedRecord{From: "fast", To: "elsewhere"},
		&core.ModelsChangedRecord{From: "elsewhere", To: "fast"},
	}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.ReasoningLevel(); got != "high" {
		t.Errorf("reasoning after the round trip = %q, want the recorded high (the name points at another model)", got)
	}
	if got := s.ChatModel().ModelID; got != "test-model" {
		t.Errorf("the restored model is %q, want the recorded test-model", got)
	}
}

func TestRestoreSwitchReturnsTransportErrorWithoutSession(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "new", ContextLimit: 32768, Ops: []core.Op{core.OpChat}}
	want := errors.New("missing credential")
	opts.RestoreTransport = func(core.ModelInfo) (core.ChatTransport, error) { return nil, want }
	records := []core.Record{header("test"), &core.ModelsChangedRecord{From: "fast", To: "new"}}
	s, _, err := core.Restore(opts, records)
	if s != nil {
		s.Close()
		t.Fatal("restore returned a session without a working transport")
	}
	if !errors.Is(err, want) {
		t.Fatalf("restore error = %v, want %v", err, want)
	}
}

func TestRestoreSwitchChecksRequiredProviderBlocks(t *testing.T) {
	for _, required := range []bool{true, false} {
		opts := restoreOptions(t, scripted(nil), &recordingSink{})
		opts.RestoreTransport = func(core.ModelInfo) (core.ChatTransport, error) { return scripted(nil), nil }
		opts.Models["other"] = chatModel("other", 32768)
		block := &core.ProviderBlock{API: core.APIAnthropicMessages, Type: "thinking_signature", Required: required, Data: json.RawMessage(`"signature"`)}
		records := []core.Record{header("test"),
			&core.MessageRecord{Role: core.RoleAssistant, Content: []core.ContentBlock{{Kind: core.ContentProvider, Provider: block}}},
			&core.ModelsChangedRecord{From: "fast", To: "other"},
		}
		s, _, err := core.Restore(opts, records)
		if s != nil {
			s.Close()
		}
		if required && (s != nil || !errors.Is(err, core.ErrSessionIncompatible)) {
			t.Fatalf("required block: got error %v, want session_incompatible and no session", err)
		}
		if !required && (s == nil || err != nil) {
			t.Fatalf("optional block prevented restore: %v", err)
		}
	}
}

func TestRestoreSwitchRejectsNonChatModel(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "embed-only", Ops: []core.Op{core.OpEmbed}}
	records := []core.Record{header("test"), &core.ModelsChangedRecord{From: "fast", To: "new"}}
	s, _, err := core.Restore(opts, records)
	if s != nil {
		s.Close()
		t.Fatal("restore opened a session with an embedding-only model")
	}
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) || incompatible.Code != core.CodeSessionIncompatible {
		t.Fatalf("non-chat model: got %v, want session_incompatible", err)
	}
}

func TestRestoreSwitchRejectsUnknownModel(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	records := []core.Record{header("test"), &core.ModelsChangedRecord{From: "fast", To: "missing"}}
	_, _, err := core.Restore(opts, records)
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) || incompatible.Code != core.CodeUnknownModel {
		t.Fatalf("missing model: got %v, want unknown_model", err)
	}
}

// TestRestoreSwitchWarnsWhenTheTargetDeclaresNoContextLimit covers the
// warning the restore owes the operator: a switch to a model that
// declares no context limit keeps the window the session already had,
// and the restore says so, the way a live switch does. A silent
// inheritance would leave the resumed session's operator reading the
// model's declared limit into a window the model never declared.
func TestRestoreSwitchWarnsWhenTheTargetDeclaresNoContextLimit(t *testing.T) {
	created := header("test")
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "new", Ops: []core.Op{core.OpChat}}
	records := []core.Record{created, &core.ModelsChangedRecord{From: "fast", To: "new"}}
	s, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.ChatModel().ContextLimit; got != 32768 {
		t.Errorf("the restored model's context limit is %d, want the inherited 32768", got)
	}
	joined := strings.Join(restored.Warnings, "\n")
	if !strings.Contains(joined, "declares no context limit") {
		t.Errorf("the restore's warnings say nothing about the inherited window: %v", restored.Warnings)
	}
}

// TestRestoreSwitchDowngradesTheEffortTheWayALiveSwitchDoes pins the two
// fallbacks together: a recorded level the switched model does not take
// lands at off, whether the switch happened live or the session was
// restored with the switch in its records. The rule has one owner
// (resetReasoningLevel); if the restore ever grows its own copy again,
// this test catches the two paths drifting.
func TestRestoreSwitchDowngradesTheEffortTheWayALiveSwitchDoes(t *testing.T) {
	created := header("test")
	created.ReasoningEffort = "high"
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	// The switched model declares one reasoning level, so the recorded
	// "high" is a configuration error on every request if it survives.
	limited := opts.Models["fast"]
	limited.Name, limited.ModelID = "limited", "limited"
	limited.ReasoningLevels = []string{"low"}
	opts.Models["limited"] = limited
	records := []core.Record{created, &core.ModelsChangedRecord{From: "fast", To: "limited"}}

	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.ReasoningLevel(); got != "off" {
		t.Errorf("the restored session runs at %q, want off, the level a live switch falls back to", got)
	}

	// The live side of the rule: the same switch performed on a running
	// session ends at the same level. Both paths read one helper, so a
	// change to the fallback moves them together.
	opening := opts.Models["fast"]
	opening.Reasoning = core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort}
	opening.ReasoningLevels = []string{"off", "low", "high"}
	live := newTestSession(t, core.Options{
		Transport:  scripted([]fakeResponse{{text: "ok"}}),
		Sink:       &recordingSink{},
		SessionID:  "live",
		Model:      opening,
		WorkingDir: t.TempDir(),
	})
	if err := live.SetReasoning("high"); err != nil {
		t.Fatalf("setting the live level: %v", err)
	}
	if _, err := live.SetModel(limited); err != nil {
		t.Fatalf("switching the live session: %v", err)
	}
	if got := live.ReasoningLevel(); got != "off" {
		t.Errorf("the live switch runs at %q, want off (the restore's fallback must match)", got)
	}
}

func TestRestoreSwitchKeepsTheTargetsReasoningControl(t *testing.T) {
	created := header("test")
	created.ReasoningEffort = "high"
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.RestoreTransport = func(core.ModelInfo) (core.ChatTransport, error) { return tr, nil }
	target := chatModel("toggle", 32768)
	target.Reasoning = core.ReasoningControl{Mode: core.ReasoningToggle, Param: core.ReasoningPathToggle}
	target.ReasoningLevels = []string{"off", "high"}
	opts.Models[target.Name] = target
	s, _, err := core.Restore(opts, []core.Record{created, &core.ModelsChangedRecord{From: "fast", To: target.Name}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runSession(t, s, "again")
	requests := tr.Requests()
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(requests))
	}
	if got := requests[0].ModelInfo.Reasoning; got.Mode != core.ReasoningToggle || got.Param != core.ReasoningPathToggle || s.ReasoningLevel() != "high" {
		t.Fatalf("got control %+v at level %q, want toggle at high", got, s.ReasoningLevel())
	}
}

func TestRestoreSwitchIgnoresRepointedWindow(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.RestoreTransport = func(core.ModelInfo) (core.ChatTransport, error) { return scripted(nil), nil }
	opts.Models["fast"] = core.ModelInfo{Name: "fast", ModelID: "replacement", ContextLimit: 8192, Ops: []core.Op{core.OpChat}}
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "new", Ops: []core.Op{core.OpChat}}
	records := []core.Record{header("test"),
		&core.ModelsChangedRecord{From: "fast", To: "new"},
		&core.ModelsChangedRecord{From: "new", To: "fast"},
		&core.ModelsChangedRecord{From: "fast", To: "new"},
	}
	s, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.ChatModel().ContextLimit; got != 32768 || !strings.Contains(strings.Join(restored.Warnings, "\n"), "32768-token window") {
		t.Fatalf("got window %d and warnings %v, want the recorded 32768-token window", got, restored.Warnings)
	}
}

func TestRestoreSwitchInheritsWindowWhenTargetHasNoLimit(t *testing.T) {
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.RestoreTransport = func(core.ModelInfo) (core.ChatTransport, error) { return scripted(nil), nil }
	opts.Models["large"] = core.ModelInfo{Name: "large", ModelID: "large", ContextLimit: 65536, Ops: []core.Op{core.OpChat}}
	opts.Models["new"] = core.ModelInfo{Name: "new", ModelID: "new", Ops: []core.Op{core.OpChat}}
	records := []core.Record{header("test"),
		&core.ModelsChangedRecord{From: "fast", To: "large"},
		&core.ModelsChangedRecord{From: "large", To: "new"},
	}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.ChatModel(); got.Name != "new" || got.ContextLimit != 65536 {
		t.Fatalf("restored %q with window %d, want new with 65536", got.Name, got.ContextLimit)
	}
}

// TestTheRestoredSessionSendsTheSameNextRequest covers the restore's
// promise: a restored session's next request is the request the
// original session would have sent.
func TestTheRestoredSessionSendsTheSameNextRequest(t *testing.T) {
	// The original session runs twice: the second run's request is the
	// one the restored session has to reproduce.
	original := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`)}}},
		{text: "done"},
		{text: "ok"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, original, &echoTool{}, sink)
	s := newTestSession(t, opts)
	runSession(t, s, "hello")
	// The records of the first run are what the restored session is
	// built from.
	firstRun := append([]core.Record{header("s1")}, sink.allRecords()...)
	runSession(t, s, "more")

	requests := original.Requests()
	if len(requests) != 3 {
		t.Fatalf("the original made %d requests, want 3", len(requests))
	}

	// The restored session is built from the records of the first run.
	restoredTransport := scripted([]fakeResponse{{text: "ok"}})
	records := firstRun
	session, _, err := core.Restore(restoreOptions(t, restoredTransport, &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	if _, err := session.Prompt(context.Background(), "more"); err != nil {
		t.Fatalf("starting the restored run: %v", err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the restored run: %v", err)
	}

	restoredRequests := restoredTransport.Requests()
	if len(restoredRequests) != 1 {
		t.Fatalf("the restored session made %d requests, want 1", len(restoredRequests))
	}
	// The original's next request is the one its second run made.
	want := requests[2].Messages
	got := restoredRequests[0].Messages
	if len(want) != len(got) {
		t.Fatalf("the restored request holds %d messages, want %d", len(got), len(want))
	}
	for i := range want {
		if want[i].Role != got[i].Role {
			t.Errorf("the message %d has the role %q, want %q", i, got[i].Role, want[i].Role)
		}
		if want[i].Text() != got[i].Text() {
			t.Errorf("the message %d holds %q, want %q", i, got[i].Text(), want[i].Text())
		}
		if len(want[i].Content) != len(got[i].Content) {
			t.Errorf("the message %d holds %d blocks, want %d", i, len(got[i].Content), len(want[i].Content))
		}
	}
	// The bodies are the same, byte for byte.
	originalBodies := original.Rendered()
	restoredBodies := restoredTransport.Rendered()
	if len(originalBodies) < 3 || len(restoredBodies) < 1 {
		t.Fatalf("the original rendered %d bodies and the restored %d", len(originalBodies), len(restoredBodies))
	}
	if !bytes.Equal(originalBodies[2].Body, restoredBodies[0].Body) {
		t.Errorf("the restored body is\n%s\nwant\n%s", restoredBodies[0].Body, originalBodies[2].Body)
	}
}

// TestTheRestoreRebuildsTheHistory covers the history a restore holds:
// the messages, the hook-appended messages and the tool results.
func TestTheRestoreRebuildsTheHistory(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.BeforeRun = []core.BeforeRunHook{appendBeforeRun{}}
	s := newTestSession(t, opts)
	runSession(t, s, "hello")

	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	session, restored, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	var texts []string
	for _, m := range core.Messages(session) {
		texts = append(texts, string(m.Role)+":"+m.Text())
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "the hook said something") {
		t.Errorf("the restored history holds no hook message: %s", joined)
	}
	if !strings.Contains(joined, "hello") {
		t.Errorf("the restored history holds no prompt: %s", joined)
	}
	if !strings.Contains(joined, "done") {
		t.Errorf("the restored history holds no reply: %s", joined)
	}
	if !strings.Contains(joined, "tool:") {
		t.Errorf("the restored history holds no tool result: %s", joined)
	}
	if restored.Messages == 0 {
		t.Errorf("the restore reported no messages")
	}
}

// TestTheRestoreKeepsTheCallsSummary checks that a restored turn keeps the
// tool call summary the records hold, as the after-turn hook reads it.
func TestTheRestoreKeepsTheCallsSummary(t *testing.T) {
	const description = "list the working directory"
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":"true","description":` + jsonQuote(description) + `}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
	s := newTestSession(t, opts)
	runSession(t, s, "hello")

	recorded := firstCallRecord(t, sink.Records())
	if recorded.Summary != description {
		t.Fatalf("the recorded call's summary is %q, want %q", recorded.Summary, description)
	}

	created := header("s1")
	created.Tools = []core.ToolInfo{{Name: "bash", Class: core.ClassSideEffecting, Background: core.BackgroundAllowed}}
	records := append([]core.Record{created}, sink.allRecords()...)

	// The restore invokes no hook, so a later turn is where a hook reads
	// the rebuilt turn summary.
	turns := &turnCapture{}
	restoreOpts := restoreOptions(t, scripted([]fakeResponse{{text: "again"}}), &recordingSink{})
	restoreOpts.Tools = map[string]core.Tool{"bash": bash.New()}
	restoreOpts.ToolOrder = []string{"bash"}
	restoreOpts.Profiles = []core.Profile{{Name: "code", Tools: []core.ToolInfo{{Name: "bash", Class: core.ClassSideEffecting}}}}
	restoreOpts.AfterTurn = []core.AfterTurnHook{turns}
	session, _, err := core.Restore(restoreOpts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	runSession(t, session, "more")

	found := false
	for _, snapshot := range turns.captured() {
		for _, turn := range snapshot {
			for _, call := range turn.Calls {
				if call.Handle != recorded.Handle {
					continue
				}
				found = true
				if call.Summary != recorded.Summary {
					t.Errorf("the restored turn summary is %q, want the recorded %q", call.Summary, recorded.Summary)
				}
			}
		}
	}
	if !found {
		t.Fatalf("the restored turn holds no call for %s", recorded.Handle)
	}
}

// TestTheRestoreInvokesNoHook covers the restore's rule: the records
// already hold what the hooks said, so no hook runs again.
func TestTheRestoreInvokesNoHook(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	start := &countingStart{}
	before := &countingBeforeRun{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.SessionStart = []core.SessionStartHook{start}
	opts.BeforeRun = []core.BeforeRunHook{before}
	s := newTestSession(t, opts)
	runSession(t, s, "hello")
	if start.calls != 1 || before.calls != 1 {
		t.Fatalf("the original ran the hooks %d and %d times, want 1 and 1", start.calls, before.calls)
	}

	restoreOpts := restoreOptions(t, scripted(nil), &recordingSink{})
	restoreOpts.SessionStart = []core.SessionStartHook{start}
	restoreOpts.BeforeRun = []core.BeforeRunHook{before}
	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	session, _, err := core.Restore(restoreOpts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if start.calls != 1 || before.calls != 1 {
		t.Errorf("the restore ran the hooks %d and %d times, want 1 and 1", start.calls, before.calls)
	}
}

// TestTheRestoreRejectsAnUnknownProfile covers the compatibility check:
// a profile this build does not offer is an unknown profile.
func TestTheRestoreRejectsAnUnknownProfile(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Profiles = []core.Profile{{Name: "base"}}
	_, _, err := core.Restore(opts, records)
	if err == nil {
		t.Fatal("the restore accepted a profile this build does not offer")
	}
	if !errors.Is(err, core.ErrUnknownProfile) {
		t.Errorf("the restore returned %v, want an unknown profile", err)
	}
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("the restore returned %T, want an incompatible error", err)
	}
	if incompatible.Code != core.CodeUnknownProfile {
		t.Errorf("the error's code is %q, want %q", incompatible.Code, core.CodeUnknownProfile)
	}
}

// TestTheRestoreRejectsAnUnknownModel covers the compatibility check:
// a role that names a model the settings do not offer is an unknown
// model.
func TestTheRestoreRejectsAnUnknownModel(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	delete(opts.Models, "fast")
	_, _, err := core.Restore(opts, records)
	if err == nil {
		t.Fatal("the restore accepted a model the settings do not offer")
	}
	if !errors.Is(err, core.ErrUnknownModel) {
		t.Errorf("the restore returned %v, want an unknown model", err)
	}
}

// TestTheRestoreRejectsAnIncompatibleTool covers the compatibility
// check: a tool that is gone, or that changed its class, does not fit.
func TestTheRestoreRejectsAnIncompatibleTool(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Tools = map[string]core.Tool{}
	_, _, err := core.Restore(opts, records)
	if err == nil {
		t.Fatal("the restore accepted a tool this build does not link")
	}
	if !errors.Is(err, core.ErrSessionIncompatible) {
		t.Errorf("the restore returned %v, want an incompatible session", err)
	}
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("the restore returned %T, want an incompatible error", err)
	}
	if len(incompatible.Differences) == 0 {
		t.Error("the error names no difference")
	}
	if !strings.Contains(strings.Join(incompatible.Differences, ";"), "echo") {
		t.Errorf("the differences do not name the tool: %v", incompatible.Differences)
	}
}

// TestTheRestoreWarnsAboutAChangedBuild covers the compatibility
// check's warnings: a changed build or settings are allowed.
func TestTheRestoreWarnsAboutAChangedBuild(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.SettingsHash = "settings-2"
	opts.Build = core.BuildInfo{Name: "poo", Version: "other"}
	_, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	if len(restored.Warnings) != 2 {
		t.Errorf("the restore reported %d warnings, want 2: %v", len(restored.Warnings), restored.Warnings)
	}
}

// TestTheRestoreWarnsAboutADeclaredFeedTheFeedsDoNotRun covers the
// compatibility check's warnings: a session whose profile declares a
// feed this build's feeds do not run restores without it, and says so.
func TestTheRestoreWarnsAboutADeclaredFeedTheFeedsDoNotRun(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Profiles[0].Feeds = []string{"broker"}
	session, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if len(restored.Warnings) != 1 {
		t.Fatalf("the restore reported %d warnings, want 1: %v", len(restored.Warnings), restored.Warnings)
	}
	if !strings.Contains(restored.Warnings[0], `"broker"`) {
		t.Errorf("the warning does not name the missing feed: %q", restored.Warnings[0])
	}
}

// TestTheRestoreStaysQuietWhenADeclaredFeedRuns covers the quiet side:
// a declared feed the build's feeds do run warns about nothing.
func TestTheRestoreStaysQuietWhenADeclaredFeedRuns(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Profiles[0].Feeds = []string{"broker"}
	opts.Feeds = []core.FeedSpec{{Name: "broker", Run: func(context.Context, core.FeedIO) error { return nil }}}
	session, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if len(restored.Warnings) != 0 {
		t.Errorf("the restore reported %v, want no warnings", restored.Warnings)
	}
}

// TestTheRestoreRejectsAnotherFormat covers the codec: a record format
// this build cannot read is a typed error.
func TestTheRestoreRejectsAnotherFormat(t *testing.T) {
	created := header("s1")
	created.Format = "poo-session-v9"
	_, _, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), []core.Record{created})
	if err == nil {
		t.Fatal("the restore accepted another format")
	}
	if !errors.Is(err, core.ErrCodecVersion) {
		t.Errorf("the restore returned %v, want a codec error", err)
	}
}

// TestTheRestoreRequeuesAnUndeliveredJobResult covers the job results:
// a result that was never delivered is queued again.
func TestTheRestoreRequeuesAnUndeliveredJobResult(t *testing.T) {
	records := []core.Record{
		header("s1"),
		&core.JobStartedRecord{RecordMeta: core.NewRecordMeta("job.started"), SessionID: "s1", JobID: "j1", Handle: "r1", Tool: "echo", RunID: "run-1"},
		&core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), SessionID: "s1", JobID: "j1", Handle: "r1", Tool: "echo", RunID: "run-1", Outcome: core.OutcomeOK, InputID: "s1-ji1", Text: "the job said something"},
	}
	pending := core.PendingJobResults(records)
	if len(pending) != 1 {
		t.Fatalf("the records hold %d pending job results, want 1", len(pending))
	}
	if pending[0].JobID != "j1" || pending[0].Text != "the job said something" {
		t.Errorf("the pending result is %+v, want the job's result", pending[0])
	}

	// A delivered result is in the history already.
	records = append(records, &core.InputDeliveredRecord{RecordMeta: core.NewRecordMeta("input.delivered"), SessionID: "s1", RunID: "run-1", InputID: "s1-ji1", Mode: core.InputModeJob})
	if pending := core.PendingJobResults(records); len(pending) != 0 {
		t.Errorf("the records hold %d pending job results, want none", len(pending))
	}
}

// appendBeforeRun is a before-run hook that appends a message.
type appendBeforeRun struct{}

// BeforeRun appends a message to the history.
func (h appendBeforeRun) BeforeRun(ctx core.HookContext, trigger core.RunTrigger) (core.StartDecision, error) {
	return core.StartDecision{Append: []core.Message{core.NewTextMessage(core.RoleUser, "the hook said something")}}, nil
}

// countingStart is a session-start hook that counts its calls.
type countingStart struct {
	// calls counts how many times the hook ran.
	calls int
}

// SessionStart counts the call.
func (h *countingStart) SessionStart(ctx core.HookContext) (core.StartDecision, error) {
	h.calls++
	return core.StartDecision{}, nil
}

// countingBeforeRun is a before-run hook that counts its calls.
type countingBeforeRun struct {
	// calls counts how many times the hook ran.
	calls int
}

// BeforeRun counts the call.
func (h *countingBeforeRun) BeforeRun(ctx core.HookContext, trigger core.RunTrigger) (core.StartDecision, error) {
	h.calls++
	return core.StartDecision{}, nil
}

// TestTheRestoreHoldsTheSteeringAndTheCompactions covers the history a
// restore rebuilds: the steering the run took, and the compaction the
// view went through.
func TestTheRestoreHoldsTheSteeringAndTheCompactions(t *testing.T) {
	compactor := pootest.NewCompactor(true, core.Compaction{
		Strategy: "the scripted one",
		Replace: &core.RangeReplacement{
			Cut:      core.TurnRange{First: 1, Last: 1},
			Messages: []core.Message{core.NewTextMessage(core.RoleUser, "the summary of the first turn")},
		},
	})
	compactor.SetShouldAfter(1)
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	tool := &echoTool{}
	hold := newNoteHold(tool)
	// The held call still answers with the echo tool's text, so the check
	// below that compaction replaced the first turn has something to find.
	held := tool.call
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		result, err := held(ctx)
		result.Text = "echoed"
		return result, err
	}
	opts := testOptions(t, tr, tool, sink)
	opts.Compactor = compactor
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	// The tool call holds the run open, so the steer reaches a running
	// run rather than one that already settled.
	hold.wait(t)
	if _, err := s.Send("also do this", core.Steer); err != nil {
		t.Fatalf("sending the steer: %v", err)
	}
	hold.finish()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	session, restored, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if restored.Compactions != 1 {
		t.Errorf("the restore applied %d compactions, want 1", restored.Compactions)
	}

	var texts []string
	for _, m := range core.Messages(session) {
		texts = append(texts, m.Text())
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "also do this") {
		t.Errorf("the restored history holds no steering: %s", joined)
	}
	if !strings.Contains(joined, "the summary of the first turn") {
		t.Errorf("the restored history holds no compaction: %s", joined)
	}
	if strings.Contains(joined, "echoed") {
		t.Errorf("the restored history holds the replaced turn: %s", joined)
	}
}

// TestTheRestoredSessionHoldsTheUndeliveredJobResults covers the job
// results a restore queues: they follow the session's idle policy, so
// a session that holds them delivers them at the next run.
func TestTheRestoredSessionHoldsTheUndeliveredJobResults(t *testing.T) {
	records := []core.Record{
		header("s1"),
		&core.JobStartedRecord{RecordMeta: core.NewRecordMeta("job.started"), SessionID: "s1", JobID: "j1", Handle: "r1", Tool: "echo", RunID: "run-1"},
		&core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), SessionID: "s1", JobID: "j1", Handle: "r1", Tool: "echo", RunID: "run-1", Outcome: core.OutcomeOK, InputID: "s1-ji1", Text: "the job said something"},
	}
	tr := scripted([]fakeResponse{{text: "ok"}})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	session, restored, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if len(restored.Jobs) != 1 {
		t.Fatalf("the restore queued %d job results, want 1", len(restored.Jobs))
	}
	if sink.count("input.held") != 1 {
		t.Errorf("the log holds %d input.held records, want 1", sink.count("input.held"))
	}

	// The held result is delivered at the next run.
	if _, err := session.Prompt(context.Background(), "more"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := session.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	requests := tr.Requests()
	if len(requests) == 0 {
		t.Fatal("the restored session made no request")
	}
	found := false
	for _, m := range requests[0].Messages {
		if strings.Contains(m.Text(), "the job said something") {
			found = true
		}
	}
	if !found {
		t.Error("the model did not read the job's result")
	}
}

// backgroundTool is a tool with a background mode.
type backgroundTool struct {
	echoTool
	// background is the tool's background mode.
	background core.Background
}

// Spec describes the tool with its background mode.
func (t *backgroundTool) Spec() core.ToolSpec {
	spec := t.echoTool.Spec()
	spec.Background = t.background
	return spec
}

// TestTheRestoreRejectsAToolThatChangedItsClass covers the
// compatibility check: a tool that changed its class does not fit.
func TestTheRestoreRejectsAToolThatChangedItsClass(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	// The recorded tool is read-only, and the linked one is not.
	opts.Tools["echo"] = &echoTool{class: core.ClassSideEffecting}
	_, _, err := core.Restore(opts, records)
	if err == nil {
		t.Fatal("the restore accepted a tool that changed its class")
	}
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("the restore returned %T, want an incompatible error", err)
	}
	if len(incompatible.Differences) != 1 {
		t.Fatalf("the error names %d differences, want 1: %v", len(incompatible.Differences), incompatible.Differences)
	}
	if !strings.Contains(incompatible.Differences[0], "read_only") {
		t.Errorf("the difference does not name the class: %q", incompatible.Differences[0])
	}
}

// TestTheRestoreRejectsAToolThatChangedItsBackgroundMode covers the
// compatibility check: a tool that changed its background mode does
// not fit.
func TestTheRestoreRejectsAToolThatChangedItsBackgroundMode(t *testing.T) {
	created := header("s1")
	// The recorded mode is non-empty: a record written before the header
	// carried a mode says nothing about it, and is not a difference.
	created.Tools[0].Background = core.BackgroundAllowed
	records := []core.Record{created}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Tools["echo"] = &backgroundTool{background: core.BackgroundAlways}
	_, _, err := core.Restore(opts, records)
	if err == nil {
		t.Fatal("the restore accepted a tool that changed its background mode")
	}
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("the restore returned %T, want an incompatible error", err)
	}
	if len(incompatible.Differences) != 1 {
		t.Fatalf("the error names %d differences, want 1: %v", len(incompatible.Differences), incompatible.Differences)
	}
	if !strings.Contains(incompatible.Differences[0], "background") {
		t.Errorf("the difference does not name the background mode: %q", incompatible.Differences[0])
	}
}

// TestTheRestoreKeepsTheRecordedProfileAndRole covers the rule: the
// effective profile and the chat role come from the metadata, not from
// the current defaults.
func TestTheRestoreKeepsTheRecordedProfileAndRole(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Profile = "base"
	opts.Model = core.ModelInfo{Name: "other", ModelID: "other-model", ContextLimit: 4096}
	session, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if got := core.SessionProfile(session); got != "code" {
		t.Errorf("the restored session's profile is %q, want the recorded one", got)
	}
	if got := core.SessionChatModel(session); got.Name != "fast" {
		t.Errorf("the restored session's model is %q, want the recorded one", got.Name)
	}
}

// restoredMaxTokens restores the header's session under the options and
// returns the max_tokens of its first request.
func restoredMaxTokens(t *testing.T, created *core.SessionCreatedRecord, opts core.Options, tr *pootest.Transport) int {
	t.Helper()
	sess, _, err := core.Restore(opts, []core.Record{created})
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	runSession(t, sess, "again")
	requests := tr.Requests()
	if len(requests) != 1 {
		t.Fatalf("the restored session made %d requests, want 1", len(requests))
	}
	return requests[0].MaxTokens
}

// TestTheRestoreFillsAnUnknownMaxOutputFromTheSettings covers a model
// whose recorded chat role has no output limit: the restored session
// sends the limit the current settings declare for the same model, then
// the one the header recorded, and never one declared for another model.
func TestTheRestoreFillsAnUnknownMaxOutputFromTheSettings(t *testing.T) {
	t.Run("the same model", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "done"}})
		opts := restoreOptions(t, tr, &recordingSink{})
		fast := opts.Models["fast"]
		fast.MaxOutput = 16384
		opts.Models["fast"] = fast
		if got := restoredMaxTokens(t, header("s1"), opts, tr); got != 16384 {
			t.Errorf("the restored request's max_tokens is %d, want the settings' 16384", got)
		}
	})
	t.Run("the header's limit", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "done"}})
		opts := restoreOptions(t, tr, &recordingSink{})
		created := header("s1")
		created.Model = core.SessionModel{ModelID: "test-model", MaxOutput: 4096}
		if got := restoredMaxTokens(t, created, opts, tr); got != 4096 {
			t.Errorf("the restored request's max_tokens is %d, want the header's 4096", got)
		}
	})
	t.Run("the name now serves another model_id", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "done"}})
		opts := restoreOptions(t, tr, &recordingSink{})
		opts.Models["fast"] = core.ModelInfo{Name: "fast", ModelID: "other-model", ContextLimit: 32768, MaxOutput: 16384}
		if got := restoredMaxTokens(t, header("s1"), opts, tr); got != core.DefaultMaxOutputFor(opts.Model.ContextLimit) {
			t.Errorf("the restored request's max_tokens is %d, want the default %d: the entry names another model_id", got, core.DefaultMaxOutputFor(opts.Model.ContextLimit))
		}
	})
	t.Run("an unknown context limit", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "done"}})
		opts := restoreOptions(t, tr, &recordingSink{})
		opts.Model = core.ModelInfo{Name: "other", ModelID: "other-model", ContextLimit: 4096}
		created := header("s1")
		created.Roles.Chat.ContextLimit = 0
		created.ContextLimit = 0
		if got := restoredMaxTokens(t, created, opts, tr); got != core.DefaultMaxOutputFor(opts.Model.ContextLimit) {
			t.Errorf("the restored request's max_tokens is %d, want %d: the room is the settings' window, not another model's", got, core.DefaultMaxOutputFor(opts.Model.ContextLimit))
		}
	})
	t.Run("a recorded limit", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "done"}})
		opts := restoreOptions(t, tr, &recordingSink{})
		fast := opts.Models["fast"]
		fast.MaxOutput = 16384
		opts.Models["fast"] = fast
		created := header("s1")
		created.Roles.Chat.MaxOutput = 1024
		if got := restoredMaxTokens(t, created, opts, tr); got != 1024 {
			t.Errorf("the restored request's max_tokens is %d, want the recorded 1024", got)
		}
	})
}

// TestTheRestoreKeepsARecordedBackgroundModeItDoesNotKnow covers a log
// written before the header carried a tool's background mode: the empty
// record says nothing about the mode, so it is not a difference.
func TestTheRestoreKeepsARecordedBackgroundModeItDoesNotKnow(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Tools["echo"] = &backgroundTool{background: core.BackgroundAllowed}
	if _, _, err := core.Restore(opts, records); err != nil {
		t.Fatalf("the restore refused a tool whose recorded mode is unknown: %v", err)
	}
}

// TestTheRestoreRejectsAToolThatIsNoLongerLinked covers the
// compatibility check: a tool the records name and this build does not
// link is a difference.
func TestTheRestoreRejectsAToolThatIsNoLongerLinked(t *testing.T) {
	records := []core.Record{header("s1")}
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	delete(opts.Tools, "echo")
	opts.ToolOrder = nil
	_, _, err := core.Restore(opts, records)
	if err == nil {
		t.Fatal("the restore accepted a tool that is no longer linked")
	}
	var incompatible *core.IncompatibleError
	if !errors.As(err, &incompatible) {
		t.Fatalf("the restore returned %T, want an incompatible error", err)
	}
	if len(incompatible.Differences) != 1 || !strings.Contains(incompatible.Differences[0], "no longer linked") {
		t.Errorf("the differences are %v, want the missing tool", incompatible.Differences)
	}
}

// TestTheRestoreKeepsASessionWhoseOptionalFeedIsGone covers the
// subscribe_feed tool's absence: it is the core's tool for starting
// optional feeds, so a build that links no optional feed does not link it.
// The session restores, and the changed feed set is a warning.
func TestTheRestoreKeepsASessionWhoseOptionalFeedIsGone(t *testing.T) {
	created := header("s1")
	created.Tools = append(created.Tools, core.ToolInfo{Name: core.SubscribeFeedToolName, Class: core.ClassReadOnly, Background: core.BackgroundNever})
	opts := restoreOptions(t, scripted(nil), &recordingSink{})
	opts.Profiles = []core.Profile{{Name: "code", Feeds: []string{"chat"}}}
	opts.Feeds = nil
	_, restored, err := core.Restore(opts, []core.Record{created})
	if err != nil {
		t.Fatalf("the restore refused a session whose optional feed is gone: %v", err)
	}
	want := core.MissingFeedWarning("code", "chat")
	found := false
	for _, warning := range restored.Warnings {
		if warning == want {
			found = true
		}
	}
	if !found {
		t.Errorf("the warnings are %v, want %q", restored.Warnings, want)
	}
}

// TestTheRestoreSendsTheRecordedToolsModeAndReasoning covers the
// request's shape: the recorded tools mode and reasoning effort are what
// the restored session sends, not the caller's defaults.
func TestTheRestoreSendsTheRecordedToolsModeAndReasoning(t *testing.T) {
	created := header("s1")
	created.ToolsMode = core.ToolsText
	created.ReasoningEffort = "low"
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := restoreOptions(t, tr, &recordingSink{})
	opts.ToolsMode = string(core.ToolsNative)
	opts.ReasoningEffort = ""
	sess, _, err := core.Restore(opts, []core.Record{created})
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	runSession(t, sess, "again")
	requests := tr.Requests()
	if len(requests) != 1 {
		t.Fatalf("the restored session made %d requests, want 1", len(requests))
	}
	if got := requests[0].ModelInfo.Tools.Mode; got != core.ToolsText {
		t.Errorf("the restored request's tools mode is %q, want %q", got, core.ToolsText)
	}
	if got := requests[0].ModelInfo.Reasoning.Mode; got != core.ReasoningEffort {
		t.Errorf("the restored request's reasoning mode is %q, want %q", got, core.ReasoningEffort)
	}

	// The wire spelling is the merged model's own: a Messages endpoint's
	// effort reads at output_config.effort, and the recorded level
	// forcing keeps that path — a reasoning_effort here would be a field
	// the Messages API does not take. The forcing reads the recorded
	// role, so the session restored here is one that ran with the
	// Messages endpoint's control.
	tr2 := scripted([]fakeResponse{{text: "done"}})
	messages := restoreOptions(t, tr2, &recordingSink{})
	messages.Model = core.ModelInfo{
		Name: "fast", ModelID: "test-model", ContextLimit: 32768,
		Ops:       []core.Op{core.OpChat, core.OpCompact},
		Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathMessagesEffort},
	}
	createdMessages := header("s2")
	createdMessages.Roles.Chat = &core.ModelInfo{
		Name: "fast", ModelID: "test-model", ContextLimit: 32768,
		Ops:       []core.Op{core.OpChat, core.OpCompact},
		Reasoning: core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathMessagesEffort},
	}
	createdMessages.ReasoningEffort = "low"
	sess2, _, err := core.Restore(messages, []core.Record{createdMessages})
	if err != nil {
		t.Fatalf("restoring the Messages session: %v", err)
	}
	t.Cleanup(func() { sess2.Close() })
	runSession(t, sess2, "again")
	requests = tr2.Requests()
	if len(requests) != 1 {
		t.Fatalf("the restored Messages session made %d requests, want 1", len(requests))
	}
	if got := requests[0].ModelInfo.Reasoning.Param; got != core.ReasoningPathMessagesEffort {
		t.Errorf("the restored Messages request's reasoning param is %q, want %q", got, core.ReasoningPathMessagesEffort)
	}
}

// TestTheRestoreKeepsTheResolvedControlWhenTheRecordedLevelIsBesideTheList
// covers the forcing rule's other side: a recorded "off" is beside the
// declared levels, so the resolved model keeps its own reasoning control,
// and the restored request shapes itself by that control, not by an
// effort one. A regression that forces on "off" sends an effort field to
// a toggle or budget model, which this test fails on.
func TestTheRestoreKeepsTheResolvedControlWhenTheRecordedLevelIsBesideTheList(t *testing.T) {
	for _, recorded := range []string{"off", "default", "OFF"} {
		t.Run(recorded, func(t *testing.T) {
			created := header("s1")
			created.ReasoningEffort = recorded
			// The recorded role is the model the session resolved to, and
			// this one declares a toggle control, the way a gemma-family
			// model does.
			created.Roles.Chat.Reasoning = core.ReasoningControl{Mode: core.ReasoningToggle, Param: core.ReasoningPathToggle}
			tr := scripted([]fakeResponse{{text: "done"}})
			opts := restoreOptions(t, tr, &recordingSink{})
			sess, _, err := core.Restore(opts, []core.Record{created})
			if err != nil {
				t.Fatalf("restoring the session: %v", err)
			}
			t.Cleanup(func() { sess.Close() })
			runSession(t, sess, "again")
			requests := tr.Requests()
			if len(requests) != 1 {
				t.Fatalf("the restored session made %d requests, want 1", len(requests))
			}
			if got := requests[0].ModelInfo.Reasoning.Mode; got != core.ReasoningToggle {
				t.Errorf("the restored request's reasoning mode is %q, want %q", got, core.ReasoningToggle)
			}
		})
	}
}

// TestTheRestoreAcceptsADurableSession covers the mode on the core path: a
// durable session is one this build continues, so a restore of one with no
// run left unsettled hands back an idle session that holds nothing.
func TestTheRestoreAcceptsADurableSession(t *testing.T) {
	created := header("s1")
	created.Mode = "durable"
	session, restored, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), []core.Record{created})
	if err != nil {
		t.Fatalf("the restore returned %v, want the durable session", err)
	}
	t.Cleanup(func() { session.Close() })
	if restored.PendingRun != nil {
		t.Errorf("the restore holds the pending run %+v, want none", restored.PendingRun)
	}
	if got := session.PendingRun(); got != nil {
		t.Errorf("the session holds the pending run %+v, want none", got)
	}
	if got := session.State(); got != core.StateIdle {
		t.Errorf("the restored session is %q, want %q", got, core.StateIdle)
	}
}

// TestTheRestoreRefusesAnOrphanedCall covers the check the mode change left
// in place: a call the model saw with no result, and no continuation to
// answer it, is a request the provider rejects.
func TestTheRestoreRefusesAnOrphanedCall(t *testing.T) {
	created := header("s1")
	created.Mode = "durable"
	records := []core.Record{
		created,
		&core.RunStartedRecord{
			RecordMeta: core.NewRecordMeta("run.started"),
			RunID:      "r1",
		},
		&core.MessageRecord{
			RecordMeta: core.NewRecordMetaFrom("message", core.OriginModel),
			RunID:      "r1",
			Turn:       1,
			Role:       core.RoleAssistant,
			Content: []core.ContentBlock{{
				Kind:       core.ContentToolCall,
				ToolCallID: "call_1",
				Name:       "echo",
				Arguments:  json.RawMessage(`{"text":"hi"}`),
			}},
		},
	}
	_, _, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), records)
	if !errors.Is(err, core.ErrUnansweredCall) {
		t.Fatalf("the restore returned %v, want an unanswered call", err)
	}
}

// TestTheRestoreAppliesOptionFuncsAfterTheRecordedPrompt covers the order
// around the recorded prompt: the record replaces the construction-time
// prompt before the option functions run, so their edits land on the
// recorded text, and a resume edit is never cleared after it was applied.
func TestTheRestoreAppliesOptionFuncsAfterTheRecordedPrompt(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		name := "without_record"
		if recorded {
			name = "with_record"
		}
		t.Run(name, func(t *testing.T) {
			opts := restoreOptions(t, scripted(nil), &recordingSink{})
			opts.SystemPrompt = "construction base"
			opts.Prompt = []func(*prompt.Builder){func(b *prompt.Builder) { b.Set("construction", "construction section") }}
			records := []core.Record{header("s1")}
			if recorded {
				records = append(records, &core.SystemPromptRecord{Text: "recorded base"})
			}
			seen := false
			observer := func(o *core.Options) {
				seen = true
				if recorded && (o.SystemPrompt != "recorded base" || len(o.Prompt) != 0) {
					t.Errorf("option saw prompt=%q edits=%d; want recorded prompt and cleared edits", o.SystemPrompt, len(o.Prompt))
				}
				if !recorded && (o.SystemPrompt != "construction base" || len(o.Prompt) != 1) {
					t.Errorf("without a record, option lost construction state: %q edits=%d", o.SystemPrompt, len(o.Prompt))
				}
			}
			s, _, err := core.Restore(opts, records, observer, core.WithPrompt(func(b *prompt.Builder) { b.Append("base", "explicit resume edit") }))
			if err != nil {
				t.Fatalf("restoring the session: %v", err)
			}
			t.Cleanup(func() { s.Close() })
			if !seen {
				t.Fatal("option did not run")
			}
			text := s.PromptState().Text
			if !strings.Contains(text, "explicit resume edit") {
				t.Errorf("explicit resume edit lost: %q", text)
			}
			if recorded && (strings.Contains(text, "construction") || !strings.Contains(text, "recorded base")) {
				t.Errorf("recorded prompt not preserved: %q", text)
			}
			if !recorded && !strings.Contains(text, "construction section") {
				t.Errorf("construction edits lost without a record: %q", text)
			}
		})
	}
}

// TestTheHeaderTheRunCommandWritesCanBeRestored builds the
// session header the way cmd/poo/main.go builds it (a tool's name and
// class, and no background mode) and restores it with the tool that
// binary links.
func TestTheHeaderTheRunCommandWritesCanBeRestored(t *testing.T) {
	tool := bash.New()
	spec := tool.Spec()
	if spec.Background != core.BackgroundAllowed {
		t.Fatalf("the bash tool's background mode is %q, want %q", spec.Background, core.BackgroundAllowed)
	}
	// cmd/poo/main.go: sessionTools = append(sessionTools,
	// poo.ToolInfo{Name: spec.Name, Class: spec.Class})
	recorded := []core.ToolInfo{{Name: spec.Name, Class: spec.Class}}
	// the header the run command writes for this tool
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "logged",
			WorkingDir: "/tmp",
			Tools:      recorded, Model: core.SessionModel{ModelID: "m"},
			ContextLimit: 32768,
			ToolsMode:    "native"},
	}
	records := []core.Record{created}

	opts := core.Options{
		Transport: scripted(nil),
		Tools:     map[string]core.Tool{spec.Name: tool},
		ToolOrder: []string{spec.Name},
		Model:     core.ModelInfo{Name: "m", ModelID: "m", ContextLimit: 32768},
		Models:    map[string]core.ModelInfo{"m": {Name: "m", ModelID: "m", ContextLimit: 32768}},
	}
	_, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("the restore of a session this binary wrote failed: %v", err)
	}
}

// TestTheRestoreNumbersTheTurnsAcrossRuns covers the rule that a
// restored session keeps the turn numbers the records were written
// with: a compaction names a range of turns, so a number that shifts
// with the run a turn is in cuts the wrong work.
func TestTheRestoreNumbersTheTurnsAcrossRuns(t *testing.T) {
	original := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)}}},
		{text: "done"},
		{text: "ok"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, original, &echoTool{}, sink))
	runSession(t, s, "do the thing")
	runSession(t, s, "again")

	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	session, _, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	turns := core.SessionView(session).Turns()
	if len(turns) != 3 {
		t.Fatalf("the restored session holds %d turns, want 3", len(turns))
	}
	for i, turn := range turns {
		if turn.TurnIndex != i+1 {
			t.Errorf("the restored turn %d is numbered %d, want %d", i+1, turn.TurnIndex, i+1)
		}
	}
}

// TestARestoredWindowLeavesTheTurnsAfterItInTheView covers the rule that a
// replayed window compaction marks the turns it swallowed and not the ones
// recorded after it. The summary strategy reads that flag to decide what it
// may cut, so a restored session has to be able to compact the turns the
// window never saw.
func TestARestoredWindowLeavesTheTurnsAfterItInTheView(t *testing.T) {
	// One window compaction once a turn has happened, and then the
	// strategy leaves the run alone, so the turns after the window are
	// recorded.
	var fired atomic.Bool
	compactor := &compactionCompactor{
		should: func(view core.View, budget core.ContextBudget) bool {
			if len(view.Turns()) < 1 || fired.Load() {
				return false
			}
			fired.Store(true)
			return true
		},
		compaction: func(view core.View) (core.Compaction, error) {
			return core.Compaction{Strategy: "window", Window: &core.ProviderWindow{}}, nil
		},
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: "echo", Arguments: []byte(`{"text":"two"}`)}}},
		{text: "the answer"},
	})
	tr.SetWindow(core.ProviderWindow{Items: []core.ContentBlock{{
		Kind:     core.ContentProvider,
		Provider: &core.ProviderBlock{API: core.APIChatCompletions, Required: true, Data: []byte(`{"w":1}`)},
	}}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{result: "echoed"}, sink)
	opts.Compactor = compactor
	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	records := append([]core.Record{header("s1")}, sink.allRecords()...)
	session, restored, err := core.Restore(restoreOptions(t, scripted(nil), &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	if restored.Compactions != 1 {
		t.Fatalf("the restore applied %d compactions, want 1", restored.Compactions)
	}

	turns := core.SessionView(session).Turns()
	if len(turns) != 3 {
		t.Fatalf("the restored session holds %d turns, want 3", len(turns))
	}
	if !turns[0].Removed {
		t.Error("the turn the window swallowed is not marked removed")
	}
	for _, turn := range turns[1:] {
		if turn.Removed {
			t.Errorf("the turn %d, recorded after the window, is marked removed", turn.TurnIndex)
		}
	}
}

// TestARestoredSessionSendsTheLearnedOutputLimit covers the restore's
// promise for a model that declares none: the cap the original session
// learned is applied to the restored model, so its first request carries
// the cap and takes no second rejection.
func TestARestoredSessionSendsTheLearnedOutputLimit(t *testing.T) {
	original := scripted([]fakeResponse{
		{err: outputLimitRejection(4096)},
		{text: "answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, original, &echoTool{}, sink))
	runSession(t, s, "hello")
	records := append([]core.Record{header("s1")}, sink.allRecords()...)

	restoredTransport := scripted([]fakeResponse{{text: "ok"}})
	session, _, err := core.Restore(restoreOptions(t, restoredTransport, &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	runSession(t, session, "more")
	requests := restoredTransport.Requests()
	if len(requests) != 1 {
		t.Fatalf("the restored session made %d requests, want 1", len(requests))
	}
	if got := requests[0].MaxTokens; got != 4096 {
		t.Errorf("the restored request carried max_tokens %d, want the learned 4096", got)
	}
}

// TestTheRestoredModelIgnoresAnotherModelsOutputLimit covers the model id:
// a learned cap belongs to the model that was rejected, so a record that
// names another model leaves the restored model's own settings alone.
func TestTheRestoredModelIgnoresAnotherModelsOutputLimit(t *testing.T) {
	records := []core.Record{
		header("s1"),
		&core.OutputLimitLearnedRecord{
			RecordMeta: core.NewRecordMeta("model.output_limit"),
			ModelID:    "other-model",
			Previous:   8192,
			Limit:      4096,
		},
	}
	tr := scripted([]fakeResponse{{text: "ok"}})
	session, _, err := core.Restore(restoreOptions(t, tr, &recordingSink{}), records)
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	if got := session.ChatModel().MaxOutput; got != 0 {
		t.Errorf("the restored model carries max_output %d, want 0", got)
	}
	runSession(t, session, "hello")
	requests := tr.Requests()
	if len(requests) != 1 {
		t.Fatalf("the restored session made %d requests, want 1", len(requests))
	}
	if got := requests[0].MaxTokens; got != 8192 {
		t.Errorf("the restored request carried max_tokens %d, want the default 8192", got)
	}
}

// TestARestoredInputCapComesFromTheSameModel covers the fallback for a record
// written before the cap existed: the restore takes the cap from the
// settings' entry for the model the record names, and only when that entry
// describes the same model id. A role the settings now point at another
// model keeps the limits it ran with.
func TestARestoredInputCapComesFromTheSameModel(t *testing.T) {
	// The recorded view is far over the 2000-token input cap
	// and well under it for the 32768-token window, so a restore that
	// picks the cap up settles context_exhausted before its first
	// request.
	prompt := strings.Repeat("x", 14000)
	records := func() []core.Record {
		return []core.Record{
			header("s1"),
			&core.MessageRecord{
				RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
				RunID:      "r1",
				Role:       core.RoleUser,
				Content:    core.NewTextMessage(core.RoleUser, prompt).Content,
			},
		}
	}
	for _, tc := range []struct {
		name    string
		modelID string
		want    core.Reason
	}{
		{"the entry describes the recorded model", "test-model", core.ReasonContextExhausted},
		{"the entry describes another model", "other-model", core.ReasonEndTurn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := restoreOptions(t, scripted([]fakeResponse{{text: "ok"}}), &recordingSink{})
			opts.Models["fast"] = core.ModelInfo{
				Name:         "fast",
				ModelID:      tc.modelID,
				ContextLimit: 32768,
				InputLimit:   2000,
				Ops:          []core.Op{core.OpChat, core.OpCompact},
			}
			session, _, err := core.Restore(opts, records())
			if err != nil {
				t.Fatalf("restoring the session: %v", err)
			}
			t.Cleanup(func() { session.Close() })

			if got := runSession(t, session, "hello"); got.Reason != tc.want {
				t.Errorf("the run settled %q, want %q", got.Reason, tc.want)
			}
		})
	}
}

// TestTheRestoredSessionKeepsTheCompactedInput covers the guard a resumed
// session needs: the input the first report after the last compaction gave is
// the input the strategy compares the new model's window against, and a restore
// that forgets it would let a compactor that helped nothing run again.
func TestTheRestoredSessionKeepsTheCompactedInput(t *testing.T) {
	const after = 1234
	compactor := pootest.NewCompactor(true, summaryCompaction())
	compactor.SetShouldAfter(1)
	sink := &recordingSink{}
	opts := testOptions(t, scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "the answer", usage: &core.UsageReport{InputTokens: after, OutputTokens: 5}},
	}), &echoTool{result: "echoed"}, sink)
	opts.Compactor = compactor
	s := newTestSession(t, opts)
	if res := runSession(t, s, "do the thing"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
	if got := sink.count("compaction"); got != 1 {
		t.Fatalf("the log holds %d compactions, want 1", got)
	}

	probe := &budgetProbe{}
	restoredOpts := restoreOptions(t, scripted([]fakeResponse{{text: "ok"}}), &recordingSink{})
	restoredOpts.Compactor = probe
	restored, _, err := core.Restore(restoredOpts, append([]core.Record{header("s1")}, sink.allRecords()...))
	if err != nil {
		t.Fatalf("restoring the session: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	runSession(t, restored, "carry on")
	if probe.last.CompactedInput != after {
		t.Errorf("the restored budget carries a compacted input of %d, want the report's %d",
			probe.last.CompactedInput, after)
	}
}

// compactedFixture returns records of a run that compacts once and reports the
// input the compaction left, with the positions of the compaction record and
// of that report in the slice.
func compactedFixture(t *testing.T) (records []core.Record, compaction, report int) {
	t.Helper()
	compactor := pootest.NewCompactor(true, summaryCompaction())
	compactor.SetShouldAfter(1)
	sink := &recordingSink{}
	opts := testOptions(t, scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "the answer", usage: &core.UsageReport{InputTokens: 1234, OutputTokens: 5}},
	}), &echoTool{result: "echoed"}, sink)
	opts.Compactor = compactor
	s := newTestSession(t, opts)
	if res := runSession(t, s, "do the thing"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
	records = append([]core.Record{header("s1")}, sink.allRecords()...)
	compaction, report = -1, -1
	for i, rec := range records {
		switch rec.(type) {
		case *core.CompactionRecord:
			compaction = i
		case *core.UsageRecord:
			if compaction >= 0 && report < 0 {
				report = i
			}
		}
	}
	if compaction < 0 || report < 0 {
		t.Fatalf("the fixture holds no compaction at %d and no report at %d", compaction, report)
	}
	return records, compaction, report
}

// insertRecords returns the records with recs inserted at index.
func insertRecords(records []core.Record, at int, recs ...core.Record) []core.Record {
	out := make([]core.Record, 0, len(records)+len(recs))
	out = append(out, records[:at]...)
	out = append(out, recs...)
	return append(out, records[at:]...)
}

// plainFixture returns the records of a run that compacts nothing.
func plainFixture(t *testing.T) []core.Record {
	t.Helper()
	sink := &recordingSink{}
	opts := testOptions(t, scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "the answer", usage: &core.UsageReport{InputTokens: 1234, OutputTokens: 5}},
	}), &echoTool{result: "echoed"}, sink)
	s := newTestSession(t, opts)
	if res := runSession(t, s, "do the thing"); res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
	return append([]core.Record{header("s1")}, sink.allRecords()...)
}

// usageLike returns a usage record shaped like another one, with its own input
// count and origin.
func usageLike(usage *core.UsageRecord, input int, origin core.Origin) *core.UsageRecord {
	return &core.UsageRecord{
		RecordMeta:   core.NewRecordMetaFrom("usage", origin),
		RunID:        usage.RunID,
		Turn:         usage.Turn,
		Request:      usage.Request,
		InputTokens:  input,
		OutputTokens: usage.OutputTokens,
	}
}

// TestTheRestoredCompactedInputFollowsTheRecords covers the guard a restore
// rebuilds. The report a compaction made is not the view's input, a compaction
// that left no report keeps the guard waiting, a compaction the endpoint ended
// the run with armed nothing, and a model switch cleared what it measured.
func TestTheRestoredCompactedInputFollowsTheRecords(t *testing.T) {
	base, _, report := compactedFixture(t)
	plain := plainFixture(t)
	baseReport := base[report].(*core.UsageRecord)
	handoff := &core.CompactionRecord{
		RecordMeta: core.NewRecordMeta("compaction"),
		RunID:      baseReport.RunID,
		Strategy:   "handoff",
		Form:       "end",
		Compaction: core.Compaction{Strategy: "handoff", End: &core.EndRun{Handoff: "the note"}},
	}
	switched := &core.ModelsChangedRecord{
		RecordMeta: core.NewRecordMeta("session.models_changed"),
		From:       "fast",
		To:         "fast",
	}

	cases := []struct {
		name    string
		records []core.Record
		want    int
	}{
		{
			name:    "the report after the compaction",
			records: base,
			want:    1234,
		},
		{
			name: "the compaction's own report is not the view's input",
			records: insertRecords(base, report,
				usageLike(baseReport, 50, core.OriginCompaction)),
			want: 1234,
		},
		{
			name:    "a compaction with no report after it stays pending",
			records: append(append([]core.Record(nil), base[:report]...), base[report+1:]...),
			want:    999,
		},
		{
			name:    "a model switch after the compaction arms nothing",
			records: insertRecords(base, len(base), switched),
			want:    0,
		},
		{
			name:    "a handoff after an armed compaction keeps its report",
			records: insertRecords(base, len(base), handoff, usageLike(baseReport, 777, "")),
			want:    1234,
		},
		{
			name:    "a handoff with no armed compaction before it arms nothing",
			records: insertRecords(plain, len(plain), handoff, usageLike(baseReport, 777, "")),
			want:    0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probe := &budgetProbe{}
			opts := restoreOptions(t, scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "c9", Name: "echo", Arguments: []byte(`{"text":"again"}`)}}, usage: &core.UsageReport{InputTokens: 999, OutputTokens: 5}},
				{text: "the answer"},
			}), &recordingSink{})
			opts.Compactor = probe
			restored, _, err := core.Restore(opts, c.records)
			if err != nil {
				t.Fatalf("restoring the session: %v", err)
			}
			t.Cleanup(func() { restored.Close() })
			if res := runSession(t, restored, "carry on"); res.Reason != core.ReasonEndTurn {
				t.Fatalf("the run settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
			}
			if probe.last.CompactedInput != c.want {
				t.Errorf("the restored budget carries a compacted input of %d, want %d",
					probe.last.CompactedInput, c.want)
			}
		})
	}
}
