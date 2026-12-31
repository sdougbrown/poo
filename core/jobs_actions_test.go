package core_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
)

func TestJobsPrepareRejectsInvalidActions(t *testing.T) {
	tool := &core.JobTool{}
	if schema := string(tool.Spec().Schema); strings.Contains(schema, "detach") {
		t.Errorf("jobs schema mentions detach when detaching is unavailable: %s", schema)
	}
	for _, raw := range []string{`{"action":"list","job":""}`, `{"action":""}`, `{"action":"detach","job":"j1"}`, `{"action":"list","unknown":1}`, `{"action":"cancel"}`} {
		if _, err := tool.Prepare([]byte(raw), core.PrepareEnv{}); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// TestJobsPrepareRefusesDetachWithoutExecutorCapability holds an explicit
// detach request to the executor-capability refusal when detaching is
// unavailable, instead of generic wording or a silent no-op.
func TestJobsPrepareRefusesDetachWithoutExecutorCapability(t *testing.T) {
	const want = "detach isn't supported by this workspace's executor"
	tool := &core.JobTool{}
	for _, raw := range []string{`{"action":"detach","job":"j1"}`, `{"action":"detach"}`} {
		if _, err := tool.Prepare([]byte(raw), core.PrepareEnv{}); err == nil || err.Error() != want {
			t.Errorf("%s: error = %v, want %q", raw, err, want)
		}
	}
}

func TestJobsPermissions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules []perm.Rule
	}{
		{"ask", nil},
		{"allow action", []perm.Rule{{Tool: "jobs", ToolAction: "detach", Action: perm.ActionAllow}}},
		{"allow tool", []perm.Rule{{Tool: "jobs", Action: perm.ActionAllow}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asker := &allowAsker{asks: make(chan perm.Ask, 4)}
			policy, err := perm.New(perm.Options{Rules: append([]perm.Rule{{Tool: "job", Action: perm.ActionAllow}}, tc.rules...), Askers: []perm.Asker{asker}, Fallback: perm.ActionDeny})
			if err != nil {
				t.Fatal(err)
			}
			tr := scripted([]fakeResponse{{calls: []core.ToolCall{jobCall("service", false)}}, {calls: []core.ToolCall{
				{CallID: "list", Name: "jobs", Arguments: []byte(`{}`)},
				{CallID: "cancel", Name: "jobs", Arguments: []byte(`{"action":"cancel","job":"j9"}`)},
				{CallID: "detach", Name: "jobs", Arguments: []byte(`{"action":"detach","job":"j1"}`)},
			}}, {text: "done"}})
			sink := &recordingSink{}
			opts := jobOptions(t, tr, newServiceTool(), sink)
			opts.Policy = policy
			s := newTestSession(t, opts)
			runSession(t, s, "start")
			results := toolResults(sink, "jobs")
			if len(results) != 3 || !strings.Contains(results[0].Text, "running (service)") || strings.Contains(results[0].Text, core.RunningJobsHintText) || results[0].Class != core.ClassReadOnly || results[1].Class != core.ClassReadOnly || results[2].Class != core.ClassSideEffecting || !strings.Contains(results[2].Text, privateReceipt) {
				for _, result := range results {
					t.Errorf("jobs result: %+v", result)
				}
				t.Fatalf("got %d jobs results", len(results))
			}
			if tc.rules == nil {
				select {
				case ask := <-asker.asks:
					if ask.Tool != "jobs" || ask.Class != core.ClassSideEffecting || ask.Action != "detach" || ask.Summary != "detach j1" {
						t.Fatalf("ask: %+v", ask)
					}
				default:
					t.Fatal("detach did not ask")
				}
			}
			if len(asker.asks) != 0 {
				t.Fatalf("unexpected ask: %+v", <-asker.asks)
			}
		})
	}
}

func TestJobsRestoreLegacyCancel(t *testing.T) {
	for _, tc := range []struct {
		name           string
		contained, ask bool
	}{{"same class", true, false}, {"widened", false, false}, {"live ask", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			opts, asker := migrationOptions(t, core.ToolMigration{})
			opts.ToolMigrations = nil
			tool := newServiceTool()
			tool.containedOnly = tc.contained
			opts.Tools["job"] = tool
			header := resumeHeader(t, &resumeTool{name: "jobs", class: core.ClassReadOnly}, &resumeTool{name: "cancel_job", class: core.ClassReadOnly})
			header.Build.Version = "0.32.0"
			const args = `{"job":"j9"}`
			call := callRecord("r1", 1, "r1", "c1", "cancel_job", args)
			call.Class = core.ClassReadOnly
			records := []core.Record{header, startedRun("r1"), assistantCall("r1", 1, callBlock("c1", "cancel_job", args)), call}
			if tc.ask {
				policy, err := perm.New(perm.Options{Rules: []perm.Rule{{Tool: "jobs", ToolAction: "cancel", Action: perm.ActionAsk}}, Askers: []perm.Asker{asker}, Fallback: perm.ActionDeny})
				if err != nil {
					t.Fatal(err)
				}
				opts.Policy = policy
				records = append(records, askedRecord("r1", "a1", "r1", "cancel_job", string(core.ClassReadOnly), migrationDeadline, "allow"))
			}
			recs := runMigration(t, opts, records...)
			results := namedRecords(recs, "tool.result")
			if len(results) != 1 {
				t.Fatalf("results: %+v", results)
			}
			r := results[0].(*core.ToolResultRecord)
			if r.Tool != "jobs" || r.Class != core.ClassReadOnly || r.Outcome != core.OutcomeError || !strings.Contains(r.Text, core.ErrUnknownJob.Error()) {
				t.Fatalf("cancel: %+v", r)
			}
			if tc.ask {
				select {
				case a := <-asker.asks:
					if a.AskID != "a1" || a.Tool != "jobs" || a.Action != "cancel" || a.Summary != "cancel j9" {
						t.Fatalf("restored ask: %+v", a)
					}
				default:
					t.Fatal("missing restored ask")
				}
			}
		})
	}
}

func TestJobsRestoreCurrentDetach(t *testing.T) {
	for _, started := range []bool{false, true} {
		opts, asker := migrationOptions(t, core.ToolMigration{})
		opts.ToolMigrations = nil
		opts.Tools["job"] = newServiceTool()
		header := resumeHeader(t, &resumeTool{name: "jobs", class: core.ClassSideEffecting})
		const args = `{"action":"detach","job":"j1"}`
		records := []core.Record{header, startedRun("r1"), assistantCall("r1", 1, callBlock("c1", "jobs", args))}
		if started {
			call := callRecord("r1", 1, "r1", "c1", "jobs", args)
			call.Class = core.ClassSideEffecting
			records = append(records, call, startedCall("r1", 1, "r1", "c1", "jobs"))
		}
		recs := runMigration(t, opts, records...)
		results := namedRecords(recs, "tool.result")
		if len(results) != 1 || len(namedRecords(recs, "tool.started")) != 1 {
			t.Fatalf("detach replay: %+v", recs)
		}
		r := results[0].(*core.ToolResultRecord)
		if started && (r.Outcome != core.OutcomeInterrupted || len(asker.asks) != 0) || !started && len(asker.asks) != 1 {
			t.Fatalf("started=%t: %+v, asks=%d", started, r, len(asker.asks))
		}
	}
}
