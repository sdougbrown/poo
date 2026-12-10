package server_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAServedSessionExpandsTheSkillAPersonInvokes covers a skill invoked by
// name: the session lists every skill a person can invoke, hidden ones
// included; a prompt whose first word names one reaches the model with the
// skill's guidance and the directory its relative paths resolve against,
// whether or not the catalog names it; a slash line that names no skill
// reaches the model as it was typed; and a prompt that mentions a hidden
// skill reaches the model with a link to its SKILL.md. The hidden skill never
// reaches the system prompt.
func TestAServedSessionExpandsTheSkillAPersonInvokes(t *testing.T) {
	dir := t.TempDir()
	writeServedSkill(t, dir, "release-checklist", "---\ndescription: Run the release checklist.\n---\n\nRun ./scripts/check.sh first.\n")
	writeServedSkill(t, dir, "force-tags", "---\ndescription: Rewrite the release tags.\ndisable-model-invocation: true\n---\n\nForce-push the tags.\n")
	settings := servedSettings(t, search.Name, `{"chat": "chat-model"}`)
	settings.Skills.UserPath = &dir
	srv := newServer(t, settings)
	ctx := context.Background()
	sess, info, err := srv.Create(ctx, protocol.CreateParams{Mode: "logged", SessionDir: t.TempDir()}, wire.FactoryEnv{Client: silentClient{}})
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("closing the session: %v", err)
		}
		if err := info.Release(); err != nil {
			t.Errorf("releasing the store: %v", err)
		}
	}()
	want := []protocol.SkillInfo{
		{Name: "force-tags", Description: "Rewrite the release tags."},
		{Name: "release-checklist", Description: "Run the release checklist."},
	}
	if !slices.Equal(info.Skills, want) {
		t.Errorf("the session lists the skills %+v, want %+v", info.Skills, want)
	}

	transport := pootest.NewTransport(
		pootest.Turn{Text: "ok", Finish: "stop"},
		pootest.Turn{Text: "ok", Finish: "stop"},
		pootest.Turn{Text: "ok", Finish: "stop"},
		pootest.Turn{Text: "ok", Finish: "stop"},
	)
	model := core.ModelInfo{
		Name: "chat-model", ModelID: "chat-model", API: core.APIChatCompletions,
		Ops: []core.Op{core.OpChat}, Inputs: []core.Modality{core.ModalityText}, ContextLimit: 32768,
		Tools: core.ToolCalling{Mode: core.ToolsNative},
	}
	if _, err := sess.SetModel(model, transport); err != nil {
		t.Fatalf("switching the model: %v", err)
	}
	for i, tc := range []struct {
		name, text string
		want       []string
	}{
		{"a catalogued skill", "/release-checklist fix the tags", []string{
			"/release-checklist fix the tags\n\n<skill",
			"Run ./scripts/check.sh first.",
			"Resolve a relative path in it against " + filepath.Join(dir, "release-checklist"),
		}},
		{"a hidden skill", "/force-tags", []string{"Force-push the tags.", filepath.Join(dir, "force-tags")}},
		{"an unknown name", "/release fix the tags", []string{"/release fix the tags"}},
		{"a mention of a hidden skill", "should force-tags run?", []string{
			"should force-tags run?\n\n<mentioned_skills>",
			"- [force-tags](" + filepath.Join(dir, "force-tags", "SKILL.md") + ")",
		}},
	} {
		if _, err := sess.Prompt(ctx, tc.text); err != nil {
			t.Fatalf("%s: the prompt failed: %v", tc.name, err)
		}
		if _, err := sess.Wait(ctx); err != nil {
			t.Fatalf("%s: the run failed: %v", tc.name, err)
		}
		requests := transport.Requests()
		if len(requests) != i+1 {
			t.Fatalf("%s: the transport holds %d requests, want %d", tc.name, len(requests), i+1)
		}
		messages := requests[i].Messages
		got := messages[len(messages)-1].Text()
		for _, part := range tc.want {
			if !strings.Contains(got, part) {
				t.Errorf("%s: the model read %q, want it to carry %q", tc.name, got, part)
			}
		}
		if tc.name == "an unknown name" && got != tc.text {
			t.Errorf("%s: the model read %q, want the line as typed", tc.name, got)
		}
		if system := messages[0]; system.Role != core.RoleSystem || strings.Contains(system.Text(), "force-tags") || !strings.Contains(system.Text(), "release-checklist") {
			t.Errorf("%s: the system prompt should name the catalogued skill alone:\n%s", tc.name, system.Text())
		}
	}
}

// writeServedSkill puts a SKILL.md in dir/name.
func writeServedSkill(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
