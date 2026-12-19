package core_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/ext/codemode/starlark"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/codemode"
)

// The first call cannot finish until the other reaches its completion hook.
func expectScriptOverlap(t *testing.T, actions ...string) core.Option {
	pair := newRendezvous()
	t.Cleanup(func() {
		select {
		case <-pair.met:
		default:
			t.Errorf("did not observe both scripts calls: %v", actions)
		}
	})
	return core.WithAfterTool(afterToolFunc(func(_ core.HookContext, info core.ToolCallInfo, _ core.ToolResult) (core.ResultDecision, error) {
		if info.Spec.Name == core.ScriptsToolName && slices.Contains(actions, info.ToolAction) {
			if r, _ := pair.meet(t.Context()); r.Text != "met" {
				t.Errorf("scripts calls did not overlap: %v", actions)
			}
		}
		return core.ResultDecision{}, nil
	}))
}

func TestNestedScriptsUseLiveRevisions(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		tool                  *codemode.Tool
		first, second, script string
	}{
		{"quickjs", codemode.New(quickjs.New()), "return 11", "return 22", `
await tools.scripts({action:"save", name:"helper", script:args.first});
const a = await scripts.call("helper");
await tools.scripts({action:"save", name:"helper", script:args.second});
const b = await scripts.call("helper");
const [list, def] = await Promise.all([
  tools.scripts({action:"list"}), tools.scripts({action:"inspect", name:"helper"})
]);
if (!list.text.includes("helper") || !def.text.includes(args.second)) throw Error("stale library");
print("values=" + a + "," + b);
const rm = await tools.scripts({action:"remove", name:"helper"});
if (!rm.ok) throw Error("remove failed");
await scripts.call("helper");`},
		{"starlark", codemode.New(starlark.New()), "exit(11)", "exit(22)", `
call("scripts", {"action":"save", "name":"helper", "script":args["first"]})
a = call_script("helper")
call("scripts", {"action":"save", "name":"helper", "script":args["second"]})
b = call_script("helper")
scripts, definition = gather([("scripts", {"action":"list"}), ("scripts", {"action":"inspect", "name":"helper"})])
if "helper" not in scripts["text"] or args["second"] not in definition["text"]:
    fail("stale library")
print("values=%s,%s" % (a, b))
rm = call("scripts", {"action":"remove", "name":"helper"})
if not rm["ok"]:
    fail("remove failed")
call_script("helper")`},
	} {
		for _, bg := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%t", tc.name, bg), func(t *testing.T) {
				raw, err := json.Marshal(map[string]any{
					"script": tc.script, "background": bg,
					"args": map[string]string{"first": tc.first, "second": tc.second},
				})
				if err != nil {
					t.Fatal(err)
				}
				sink := &recordingSink{}
				tr := scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: raw}}}, {text: "done"}})
				opts := testOptions(t, tr, &echoTool{}, sink)
				opts.Tools["codemode"] = tc.tool
				opts.ToolOrder = append(opts.ToolOrder, "codemode")
				opts.Jobs.OnIdle = core.OnIdleHold
				s := newTestSession(t, opts, expectScriptOverlap(t, "list", "inspect"))
				runSession(t, s, "compose")
				var text string
				var deps []core.ScriptRef
				var failed bool
				if bg {
					waitJobEnd(t, sink)
					r := jobEndedRecord(t, sink)
					text, deps = r.Text, r.ScriptDeps
					// A codemode tool call reports script failures through its
					// result text, not its outcome, so a background job ends ok.
					failed = strings.Contains(text, "the script failed")
				} else {
					r := codemodeResult(t, sink)
					text, deps, failed = r.Text, r.ScriptDeps, r.IsError
				}
				if !failed || !strings.Contains(text, "values=11,22") || !strings.Contains(text, `unknown saved script "helper"`) {
					t.Fatalf("expected a failed run naming both values and the unknown script: failed=%t text=%s", failed, text)
				}
				want := []core.ScriptRef{
					{Name: "helper", Engine: "codemode", Revision: 1, Sha256: scriptHashForTest(tc.first)},
					{Name: "helper", Engine: "codemode", Revision: 2, Sha256: scriptHashForTest(tc.second)},
				}
				if !slices.Equal(deps, want) {
					t.Fatalf("script_deps = %+v, want %+v", deps, want)
				}
				runSession(t, s, "check library")
				requests := tr.Requests()
				if !strings.Contains(promptMessages(requests[len(requests)-1].Messages), "No saved scripts remain in this session.") {
					t.Error("next run did not announce the empty library")
				}
			})
		}
	}
}

func TestParallelScriptWritesToSameName(t *testing.T) {
	const script = `
const saves = await parallel(() => [
  tools.scripts({action:"save", name:"dup", script:"return 1"}),
  tools.scripts({action:"save", name:"dup", script:"return 2"}),
]);
const def = await tools.scripts({action:"inspect", name:"dup"});
return [saves[0].ok, saves[1].ok, def.text];`
	sink := &recordingSink{}
	s := quickjsSession(t, script, nil, sink)
	runSession(t, s, "save twice")
	if r := codemodeResult(t, sink); r.IsError || !strings.Contains(r.Text, `[true,true,`) {
		t.Fatalf("expected both same-name saves to commit: %s", r.Text)
	}
	if sink.count("script.saved") != 2 {
		t.Fatalf("script.saved count = %d, want 2", sink.count("script.saved"))
	}
	revisions := 0
	for _, rec := range sink.allRecords() {
		if save, ok := rec.(*core.ScriptSavedRecord); ok && save.Name == "dup" {
			revisions++
			if save.Revision != revisions {
				t.Fatalf("save revision = %d, want %d", save.Revision, revisions)
			}
		}
	}
}

func TestNestedScriptsSaveAskByMode(t *testing.T) {
	for _, bg := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", bg), func(t *testing.T) {
			asker := &allowAsker{asks: make(chan perm.Ask, 4)}
			policy, err := perm.New(perm.Options{
				Rules: []perm.Rule{
					{Tool: "codemode", Action: perm.ActionAllow},
					{Tool: core.ScriptsToolName, ToolAction: "save", Action: perm.ActionAsk},
				},
				Askers:   []perm.Asker{asker},
				Fallback: perm.ActionDeny,
			})
			if err != nil {
				t.Fatal(err)
			}
			const script = `const saved = await tools.scripts({action:"save", name:"h", script:"return 7"});
return [saved.ok, saved.outcome];`
			raw, err := json.Marshal(map[string]any{"script": script, "background": bg})
			if err != nil {
				t.Fatal(err)
			}
			sink := &recordingSink{}
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: raw}}}, {text: "done"}})
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Tools["codemode"] = codemode.New(quickjs.New())
			opts.ToolOrder = append(opts.ToolOrder, "codemode")
			opts.Policy = policy
			opts.Jobs.OnIdle = core.OnIdleHold
			s := newTestSession(t, opts)
			runSession(t, s, "ask about a save")
			if bg {
				waitJobEnd(t, sink)
				r := jobEndedRecord(t, sink)
				if !strings.Contains(r.Text, `[false,"denied"]`) {
					t.Fatalf("background ask should deny without prompting: %s", r.Text)
				}
				if len(asker.asks) != 0 {
					t.Fatalf("background ask invoked the asker %d time(s)", len(asker.asks))
				}
				if sink.count("script.saved") != 0 || sink.count("permission.asked") != 0 {
					t.Fatalf("background ask wrote records: saved=%d asked=%d", sink.count("script.saved"), sink.count("permission.asked"))
				}
				return
			}
			r := codemodeResult(t, sink)
			if r.IsError || !strings.Contains(r.Text, `[true,"ok"]`) {
				t.Fatalf("foreground ask should approve the save: %+v %s", r, r.Text)
			}
			select {
			case ask := <-asker.asks:
				if ask.Tool != core.ScriptsToolName || ask.Action != "save" {
					t.Fatalf("asker saw %+v", ask)
				}
			default:
				t.Fatal("foreground save did not reach the asker")
			}
			if sink.count("script.saved") != 1 {
				t.Fatalf("script.saved count = %d, want 1", sink.count("script.saved"))
			}
		})
	}
}

func TestNestedScriptsDeniedWritesAreData(t *testing.T) {
	policy, err := perm.New(perm.Options{Rules: []perm.Rule{
		{Tool: "codemode", Action: perm.ActionAllow},
		{Tool: "scripts", ToolAction: "list", Action: perm.ActionAllow},
		{Tool: "scripts", ToolAction: "inspect", Action: perm.ActionAllow},
		{Tool: "scripts", ToolAction: "save", Action: perm.ActionDeny},
		{Tool: "scripts", ToolAction: "remove", Action: perm.ActionDeny},
		{Tool: "scripts", Action: perm.ActionAllow},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const script = `
const save = await tools.scripts({action:"save", name:"helper", script:"return 0"});
const remove = await tools.scripts({action:"remove", name:"helper"});
const list = await tools.scripts({action:"list"});
const def = await tools.scripts({action:"inspect", name:"helper"});
return [save.ok, save.outcome, remove.ok, remove.outcome, list.ok, def.ok, await scripts.call("helper")];`
	args, err := json.Marshal(map[string]string{"script": script})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: args}}}, {text: "done"}})
	opts := restoreOptions(t, tr, sink)
	opts.Tools["codemode"] = codemode.New(quickjs.New())
	opts.ToolOrder = append(opts.ToolOrder, "codemode")
	opts.Policy = policy
	const source = "return 42"
	s, _, err := core.Restore(opts, []core.Record{header("test"), &core.ScriptSavedRecord{
		RecordMeta: core.NewRecordMeta("script.saved"), Name: "helper", Engine: "codemode", Source: source, Sha256: scriptHashForTest(source), Revision: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runSession(t, s, "check permissions")
	if r := codemodeResult(t, sink); r.IsError || !strings.Contains(r.Text, `[false,"denied",false,"denied",true,true,42]`) {
		t.Fatalf("expected denied writes and the original helper: %s", r.Text)
	}
	if sink.count("script.saved") != 0 || sink.count("script.removed") != 0 {
		t.Fatal("denied writes changed the library")
	}
}

func TestParallelScriptSaves(t *testing.T) {
	const script = `
const saves = await parallel(() => [
  tools.scripts({action:"save", name:"a", script:"return 10"}),
  tools.scripts({action:"save", name:"b", script:"return 20"}),
]);
return [saves[0].ok, saves[1].ok, await scripts.call("a"), await scripts.call("b")];`
	sink := &recordingSink{}
	s := quickjsSession(t, script, nil, sink, expectScriptOverlap(t, "save"))
	runSession(t, s, "save both")
	if r := codemodeResult(t, sink); r.IsError || !strings.Contains(r.Text, `[true,true,10,20]`) || sink.count("script.saved") != 2 {
		t.Fatalf("expected both saves to commit: %s", r.Text)
	}
	runSession(t, s, "check library")
	for _, rec := range sink.allRecords() {
		m, ok := rec.(*core.MessageRecord)
		if !ok || m.Origin != core.OriginNotice {
			continue
		}
		text := recordText(m)
		if strings.Contains(text, "- a (codemode, revision 1)") && strings.Contains(text, "- b (codemode, revision 1)") {
			return
		}
	}
	t.Fatal("next run did not announce both scripts")
}
