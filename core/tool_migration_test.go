package core_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
)

func TestToolMigrationValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		migrations []core.ToolMigration
	}{
		{"duplicate", []core.ToolMigration{{From: "old", To: "new"}, {From: "old", To: "modern"}}},
		{"missing destination", []core.ToolMigration{{From: "old", To: "absent"}}},
		{"cycle", []core.ToolMigration{{From: "a", To: "b"}, {From: "b", To: "a"}}},
		{"chain", []core.ToolMigration{{From: "a", To: "b"}, {From: "b", To: "new"}}},
		{"unknown source class", []core.ToolMigration{{From: "old", To: "new", FromClass: "unknown", ToClass: core.ClassReadOnly}}},
		{"unknown target class", []core.ToolMigration{{From: "old", To: "new", FromClass: core.ClassReadOnly, ToClass: "unknown"}}},
		{"reserved unlinked source", []core.ToolMigration{{From: core.JobsToolName, To: "new"}}},
		{"linked source", []core.ToolMigration{{From: "modern", To: "new"}}},
		{"missing source class", []core.ToolMigration{{From: "old", To: "new", ToClass: core.ClassSideEffecting}}},
		{"missing target class", []core.ToolMigration{{From: "old", To: "new", FromClass: core.ClassReadOnly}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := resumeOptions(t, scripted(nil), &resumeTool{name: "modern"}, &resumeTool{name: "new"})
			opts.ToolMigrations = tc.migrations
			if s, err := core.New(opts); err == nil {
				s.Close()
				t.Fatal("New accepted invalid migrations")
			}
			if s, _, err := core.Restore(opts, []core.Record{resumeHeader(t)}); err == nil {
				s.Close()
				t.Fatal("Restore accepted invalid migrations")
			}
		})
	}
}

func TestConsumerMigrationCannotTargetCoreTool(t *testing.T) {
	opts, _ := migrationOptions(t, core.ToolMigration{From: "legacy", To: core.JobsToolName})
	if s, err := core.New(opts); err == nil {
		s.Close()
		t.Fatal("a consumer migration claimed a core job tool")
	}
}

func TestToolMigrationHeaderCompatibility(t *testing.T) {
	const read, write = core.ClassReadOnly, core.ClassSideEffecting
	for _, tc := range []struct {
		name                      string
		from, to                  core.ToolKind
		background                core.Background
		idempotent, missing, want bool
	}{
		{name: "exact", from: read, to: write, want: true},
		{name: "no exception"},
		{name: "wrong source", from: write, to: write},
		{name: "wrong target", from: read, to: read},
		{name: "missing target", from: read, to: write, missing: true},
		{name: "changed background", from: read, to: write, background: core.BackgroundAlways},
		{name: "lost idempotence", from: read, to: write, idempotent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := resumeHeader(t, &resumeTool{name: "old", class: read, idempotent: tc.idempotent})
			header.Tools[0].Background = tc.background
			opts := resumeOptions(t, scripted(nil), &resumeTool{name: "new", class: write})
			m := core.ToolMigration{From: "old", To: "new", FromClass: tc.from, ToClass: tc.to}
			if tc.missing {
				m.To = "absent"
			}
			opts.ToolMigrations = []core.ToolMigration{m}
			s, restored, err := core.Restore(opts, []core.Record{header})
			if s != nil {
				defer s.Close()
			}
			if (err == nil) != tc.want {
				t.Fatalf("restore: %v, want compatible=%t", err, tc.want)
			}
			if err == nil && restored.Metadata.Tools[0].Name != "old" {
				t.Fatal("restore rewrote history")
			}
		})
	}
}

const migrationDeadline = "2099-03-04T05:06:07Z"

func migrationOptions(t *testing.T, m core.ToolMigration) (core.Options, *allowAsker) {
	t.Helper()
	asker := &allowAsker{asks: make(chan perm.Ask, 4)}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}, Fallback: perm.ActionDeny})
	if err != nil {
		t.Fatal(err)
	}
	opts := resumeOptions(t, scripted([]fakeResponse{{text: "done"}}), &resumeTool{name: "job"})
	opts.Tools["job"] = classifiedJob{class: core.ClassSideEffecting}
	opts.ToolMigrations = []core.ToolMigration{m}
	opts.Policy = policy
	return opts, asker
}

func runMigration(t *testing.T, opts core.Options, records ...core.Record) []core.Record {
	t.Helper()
	dir := writeResumeLog(t, records...)
	resumed := resumeDurable(t, resumeStore(t, dir), opts)
	if _, err := resumed.Session.ResumeRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	if result := waitResumed(t, resumed.Session); result.Reason != core.ReasonEndTurn {
		t.Fatalf("resume: %+v", result)
	}
	return readResumeLog(t, dir, "s1")
}

func TestLegacySubscribeFeedReplay(t *testing.T) {
	const old = "subscribe_feed"
	for _, tc := range []struct {
		name, args, wantErr string
		alwaysOnOnly        bool
	}{
		{name: "pending", args: `{"feed":"git-feedback","scope":{"url":"https://example.test"},"once":true}`},
		{name: "always-on only", args: `{"feed":"git-feedback","scope":{"url":"https://example.test"}}`, wantErr: `must be one of: "list", "inspect", "cancel"`, alwaysOnOnly: true},
		{name: "conflicting action", args: `{"action":"list","feed":"git-feedback"}`, wantErr: "conflicting subscription action"},
		{name: "not an object", args: `[]`, wantErr: "expected a subscription object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := resumeOptions(t, scripted([]fakeResponse{{text: "done"}}))
			if tc.alwaysOnOnly {
				opts.Feeds = []core.FeedSpec{{Name: "events", Run: waitingFeed}}
			} else {
				opts.Feeds = []core.FeedSpec{theOptionalFeedSpec(waitingFeed, "")}
			}
			header := resumeHeader(t, &resumeTool{name: old, class: core.ClassReadOnly})
			call := callRecord("r1", 1, "r1", "c1", old, tc.args)
			call.Class = core.ClassReadOnly
			recs := runMigration(t, opts, header, startedRun("r1"), userMessage("r1", 0, "work"), assistantCall("r1", 1, callBlock("c1", old, tc.args)), call)
			created := namedRecords(recs, "session.created")
			if len(created) != 1 || !slices.ContainsFunc(created[0].(*core.SessionCreatedRecord).Tools, func(info core.ToolInfo) bool { return info.Name == old }) {
				t.Fatalf("header was not preserved: %+v", created)
			}
			calls := namedRecords(recs, "tool.call")
			results := namedRecords(recs, "tool.result")
			if len(calls) != 1 || len(results) != 1 {
				t.Fatalf("calls/results: %v", recs)
			}
			original := calls[0].(*core.ToolCallRecord)
			if original.Tool != old || string(original.Arguments) != tc.args {
				t.Fatalf("rewrote history: %+v", original)
			}
			r := results[0].(*core.ToolResultRecord)
			if r.Tool != core.FeedsToolName || r.IsError != (tc.wantErr != "") || !strings.Contains(r.Text, tc.wantErr) {
				t.Fatalf("result: %+v", r)
			}
			subscribed := namedRecords(recs, "feed.subscribed")
			if tc.wantErr == "" {
				if !strings.Contains(r.Text, "feed:git-feedback") || !strings.Contains(r.Text, "first input") {
					t.Fatalf("subscription: %+v", r)
				}
				if len(subscribed) != 1 || !strings.Contains(string(subscribed[0].Meta().Origin), "feed:git-feedback") {
					t.Fatalf("feed.subscribed records: %+v", subscribed)
				}
			} else if len(subscribed) != 0 {
				t.Fatalf("unexpected subscription on failed replay: %+v", subscribed)
			}
		})
	}
}

func TestLegacySubscribeFeedLiveAsk(t *testing.T) {
	const old, args = "subscribe_feed", `{"feed":"audit"}`
	opts := resumeOptions(t, scripted([]fakeResponse{{text: "done"}}))
	opts.Feeds = []core.FeedSpec{{Name: "audit", Optional: true, Run: waitingFeed}}
	asker := &allowAsker{asks: make(chan perm.Ask, 1)}
	policy, err := perm.New(perm.Options{Rules: []perm.Rule{{Tool: core.FeedsToolName, ToolAction: "subscribe", Action: perm.ActionAsk}}, Askers: []perm.Asker{asker}, Fallback: perm.ActionDeny})
	if err != nil {
		t.Fatal(err)
	}
	opts.Policy = policy
	header := resumeHeader(t, &resumeTool{name: old, class: core.ClassReadOnly})
	call := callRecord("r1", 1, "r1", "c1", old, args)
	call.Class = core.ClassReadOnly
	recs := runMigration(t, opts, header, startedRun("r1"), assistantCall("r1", 1, callBlock("c1", old, args)), call, askedRecord("r1", "a1", "r1", old, string(core.ClassReadOnly), migrationDeadline, "allow"))
	select {
	case ask := <-asker.asks:
		if ask.AskID != "a1" || ask.Tool != core.FeedsToolName || ask.Action != "subscribe" {
			t.Fatalf("restored ask: %+v", ask)
		}
	default:
		t.Fatal("missing restored subscription ask")
	}
	if results := namedRecords(recs, "tool.result"); len(results) != 1 || results[0].(*core.ToolResultRecord).Outcome != core.OutcomeOK {
		t.Fatalf("results: %+v", results)
	}
}

func TestToolMigrationReplaysCallsAndLiveAsks(t *testing.T) {
	legacy := &resumeTool{name: "legacy", class: core.ClassSideEffecting}
	m := core.ToolMigration{From: "legacy", To: "job", RewriteArgs: func(raw json.RawMessage) (json.RawMessage, error) {
		switch string(raw) {
		case `{"id":1}`:
			return json.RawMessage(`{"text":"list"}`), nil
		case `{"id":2}`:
			return json.RawMessage(`{"text":"remove"}`), nil
		}
		return nil, errors.New("unexpected legacy arguments")
	}}
	opts, asker := migrationOptions(t, m)
	recs := runMigration(t, opts, resumeHeader(t, legacy), startedRun("r1"), userMessage("r1", 0, "work"),
		assistantCall("r1", 1, callBlock("c1", "legacy", `{"id":1}`), callBlock("c2", "legacy", `{"id":2}`)),
		callRecord("r1", 1, "r1", "c1", "legacy", `{"id":1}`), callRecord("r1", 1, "r2", "c2", "legacy", `{"id":2}`),
		askedRecord("r1", "original", "r2", "legacy", string(core.ClassSideEffecting), migrationDeadline, "allow"))
	results := namedRecords(recs, "tool.result")
	if len(results) != 2 || len(namedRecords(recs, "tool.call")) != 2 {
		t.Fatalf("calls/results: %+v", recs)
	}
	for i, want := range []core.ToolKind{core.ClassReadOnly, core.ClassSideEffecting} {
		r := results[i].(*core.ToolResultRecord)
		if r.Tool != "job" || r.Class != want || r.Outcome != core.OutcomeOK || r.Handle != []string{"r1", "r2"}[i] || r.CallID != []string{"c1", "c2"}[i] {
			t.Fatalf("result %d: %+v", i, r)
		}
	}
	asks := namedRecords(recs, "permission.asked")
	if len(asks) != 2 || len(asker.asks) != 1 {
		t.Fatal("expected one re-ask")
	}
	ask := asks[1].(*core.PermissionAskedRecord)
	if ask.Tool != "job" || ask.AskID != "original" || ask.Deadline != migrationDeadline || ask.Fallback != "allow" || ask.Handle != "r2" || ask.CallID != "c2" {
		t.Fatalf("re-ask: %+v", ask)
	}
	if got := <-asker.asks; got.AskID != "original" || got.Summary != "remove" {
		t.Fatalf("asker received %+v", got)
	}

	// Lose the process after the migrated effect starts but before its result.
	for i, rec := range recs {
		if _, ok := rec.(*core.ToolStartedRecord); !ok {
			continue
		}
		opts, _ := migrationOptions(t, m)
		again := runMigration(t, opts, recs[:i+1]...)
		if len(namedRecords(again, "tool.started")) != 1 {
			t.Fatal("second crash repeated the effect")
		}
		results := namedRecords(again, "tool.result")
		if len(results) != 2 || results[1].(*core.ToolResultRecord).Outcome != core.OutcomeInterrupted {
			t.Fatalf("after second crash: %+v", results)
		}
		return
	}
	t.Fatal("no durable start")
}

func TestToolMigrationUsesPreparedClassForLegacySameNameCall(t *testing.T) {
	for _, action := range []string{"list", "remove"} {
		t.Run(action, func(t *testing.T) {
			opts, asker := migrationOptions(t, core.ToolMigration{
				From: "job", To: "job", FromClass: core.ClassReadOnly, ToClass: core.ClassSideEffecting,
				RewriteArgs: func(json.RawMessage) (json.RawMessage, error) {
					return json.Marshal(classifiedJobInput{Text: action})
				},
			})
			recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "job"}), startedRun("r1"),
				assistantCall("r1", 1, callBlock("c1", "job", `{}`)), callRecord("r1", 1, "r1", "c1", "job", `{}`))
			results := namedRecords(recs, "tool.result")
			if len(results) != 1 || len(asker.asks) != 0 || len(namedRecords(recs, "tool.started")) != 0 {
				t.Fatal("legacy read-only call acquired side effects")
			}
			want := core.OutcomeOK
			if action == "remove" {
				want = core.OutcomeError
			}
			if got := results[0].(*core.ToolResultRecord).Outcome; got != want {
				t.Errorf("outcome = %q, want %q", got, want)
			}
		})
	}
}

func TestSameNameMigrationReplaysLegacyAndCurrentCalls(t *testing.T) {
	opts, asker := migrationOptions(t, core.ToolMigration{
		From: "job", To: "job", FromClass: core.ClassReadOnly, ToClass: core.ClassSideEffecting,
		RewriteArgs: func(raw json.RawMessage) (json.RawMessage, error) {
			if string(raw) == `{"id":1}` {
				return json.RawMessage(`{"text":"list"}`), nil
			}
			return nil, nil // Already in the current format.
		},
	})
	const legacy, current = `{"id":1}`, `{"text":"remove"}`
	fresh := callRecord("r1", 1, "r2", "c2", "job", current)
	fresh.Class = core.ClassSideEffecting
	recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "job"}), startedRun("r1"),
		assistantCall("r1", 1, callBlock("c1", "job", legacy), callBlock("c2", "job", current)),
		callRecord("r1", 1, "r1", "c1", "job", legacy), fresh)
	results := namedRecords(recs, "tool.result")
	if len(results) != 2 {
		t.Fatalf("got %d results, want both calls", len(results))
	}
	for i, class := range []core.ToolKind{core.ClassReadOnly, core.ClassSideEffecting} {
		if got := results[i].(*core.ToolResultRecord); got.Outcome != core.OutcomeOK || got.Class != class {
			t.Errorf("result %d: %+v", i, got)
		}
	}
	if len(asker.asks) != 1 || (<-asker.asks).Summary != "remove" {
		t.Fatal("current call did not reach admission with its original arguments")
	}
}

func TestSameNameMigrationResumesMessageOnlyLiveAsk(t *testing.T) {
	const current = `{"text":"remove"}`
	for _, tc := range []struct{ name, args string }{
		{"current", current}, {"legacy", `{"id":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, asker := migrationOptions(t, core.ToolMigration{
				From: "job", To: "job", FromClass: core.ClassReadOnly, ToClass: core.ClassSideEffecting,
				RewriteArgs: func(raw json.RawMessage) (json.RawMessage, error) {
					if string(raw) == current {
						return nil, nil
					}
					return json.RawMessage(current), nil
				},
			})
			ask := askedRecord("r1", "original", "r1", "job", string(core.ClassSideEffecting), migrationDeadline, "deny")
			ask.CallID = "c1"
			recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "job", class: core.ClassReadOnly}), startedRun("r1"),
				assistantCall("r1", 1, callBlock("c1", "job", tc.args)), ask)
			results := namedRecords(recs, "tool.result")
			if len(results) != 1 {
				t.Fatalf("got %d results, want one", len(results))
			}
			result := results[0].(*core.ToolResultRecord)
			starts := len(namedRecords(recs, "tool.started"))
			if tc.args == current {
				if result.Outcome != core.OutcomeOK || result.Class != core.ClassSideEffecting || starts != 1 || len(asker.asks) != 1 || (<-asker.asks).AskID != "original" {
					t.Fatalf("current call did not resume its approval: %+v", result)
				}
			} else if result.Outcome != core.OutcomeError || !strings.Contains(result.Text, "cannot replay the read-only") || starts != 0 || len(asker.asks) != 0 {
				t.Fatalf("legacy escalation was not refused: %+v", result)
			}
		})
	}
}

func TestReplayCannotEscalateAMessageOnlyRead(t *testing.T) {
	opts := resumeOptions(t, scripted([]fakeResponse{{text: "done"}}), &resumeTool{name: "job"})
	opts.Tools["job"] = classifiedJob{class: core.ClassReadOnly}
	recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "job"}), startedRun("r1"),
		assistantCall("r1", 1, callBlock("c1", "job", `{"text":"remove"}`)))
	results := namedRecords(recs, "tool.result")
	if len(namedRecords(recs, "tool.started")) != 0 || len(results) != 1 || results[0].(*core.ToolResultRecord).Outcome != core.OutcomeError {
		t.Fatal("a message-only replay started an effect under a read-only header")
	}
}

func TestToolMigrationRefusesUnsafeReplay(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rewriteErr bool
		ask        bool
	}{
		{"effect escalation", false, false}, {"rewrite failed", true, false}, {"live escalation", false, true}, {"live rewrite failed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := core.ToolMigration{From: "legacy", To: "job", FromClass: core.ClassReadOnly, ToClass: core.ClassSideEffecting,
				RewriteArgs: func(json.RawMessage) (json.RawMessage, error) {
					if tc.rewriteErr {
						return nil, errors.New("bad legacy input")
					}
					return json.RawMessage(`{"text":"remove"}`), nil
				}}
			opts, asker := migrationOptions(t, m)
			call := callRecord("r1", 1, "r1", "c1", "legacy", `{}`)
			call.Class = core.ClassReadOnly
			recs := []core.Record{resumeHeader(t, &resumeTool{name: "legacy"}), startedRun("r1"), assistantCall("r1", 1, callBlock("c1", "legacy", `{}`)), call}
			if tc.ask {
				recs = append(recs, askedRecord("r1", "old", "r1", "legacy", string(core.ClassReadOnly), migrationDeadline, "allow"))
			}
			got := runMigration(t, opts, recs...)
			results := namedRecords(got, "tool.result")
			if len(results) != 1 || len(namedRecords(got, "tool.started")) != 0 || len(asker.asks) != 0 {
				t.Fatal("unsafe call reached admission or execution")
			}
			r := results[0].(*core.ToolResultRecord)
			if r.Outcome != core.OutcomeError || !r.IsError || (tc.rewriteErr && !strings.Contains(r.Text, "bad legacy input")) {
				t.Fatalf("result: %+v", r)
			}
			if tc.ask {
				answers := namedRecords(got, "permission.answered")
				if len(answers) != 1 || answers[0].(*core.PermissionAnsweredRecord).Decision != "deny" {
					t.Fatal("live ask not denied")
				}
			}
		})
	}
}

func TestToolMigrationNeverRepeatsStartedActionWithLiveAsk(t *testing.T) {
	opts, asker := migrationOptions(t, core.ToolMigration{From: "legacy", To: "job"})
	args := `{"text":"remove"}`
	call := callRecord("r1", 1, "r1", "c1", "legacy", args)
	call.Class = core.ClassSideEffecting
	recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "legacy", class: core.ClassSideEffecting}), startedRun("r1"),
		assistantCall("r1", 1, callBlock("c1", "legacy", args)), call,
		askedRecord("r1", "a1", "r1", "legacy", string(core.ClassSideEffecting), migrationDeadline, "allow"),
		startedCall("r1", 1, "r1", "c1", "job"))
	results := namedRecords(recs, "tool.result")
	if len(asker.asks) != 0 || len(namedRecords(recs, "tool.started")) != 1 || len(results) != 1 || results[0].(*core.ToolResultRecord).Outcome != core.OutcomeInterrupted {
		t.Fatal("a live ask bypassed the recorded start")
	}
}

func TestStartedClasslessCallWithHandlelessAskGetsAResult(t *testing.T) {
	for _, source := range []string{"legacy", "job"} {
		t.Run(source, func(t *testing.T) {
			opts, asker := migrationOptions(t, core.ToolMigration{From: source, To: "job"})
			if source == "job" {
				opts.ToolMigrations = nil
			}
			const args = `{"text":"remove"}`
			recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: source, class: core.ClassSideEffecting}), startedRun("r1"),
				assistantCall("r1", 1, callBlock("c1", source, args)), callRecord("r1", 1, "r1", "c1", source, args),
				askedRecord("r1", "a1", "", source, string(core.ClassSideEffecting), migrationDeadline, "allow"),
				startedCall("r1", 1, "r1", "c1", source))
			results := namedRecords(recs, "tool.result")
			if len(results) != 1 || len(asker.asks) != 0 || len(namedRecords(recs, "tool.started")) != 1 {
				t.Fatalf("started call got %d results, %d asks", len(results), len(asker.asks))
			}
			if r := results[0].(*core.ToolResultRecord); r.CallID != "c1" || r.Outcome != core.OutcomeInterrupted {
				t.Fatalf("expected interruption for c1, got %+v", r)
			}
			answers := namedRecords(recs, "permission.answered")
			if len(answers) != 1 || answers[0].(*core.PermissionAnsweredRecord).Decision != "deny" {
				t.Fatal("the stale ask was not closed")
			}
		})
	}
}

func TestStartedClasslessReplayKeepsOnlyUnmigratedHandlelessAsk(t *testing.T) {
	for _, source := range []string{"legacy", "job"} {
		t.Run(source, func(t *testing.T) {
			opts, asker := migrationOptions(t, core.ToolMigration{From: "legacy", To: "job"})
			opts.Tools["job"] = &resumeTool{name: "job", class: core.ClassSideEffecting, idempotent: true}
			original := &resumeTool{name: source, class: core.ClassSideEffecting, idempotent: true}
			const args = `{"text":"retry"}`
			recs := runMigration(t, opts, resumeHeader(t, original), startedRun("r1"),
				assistantCall("r1", 1, callBlock("c1", source, args)), callRecord("r1", 1, "r1", "c1", source, args),
				askedRecord("r1", "original", "", source, string(core.ClassSideEffecting), migrationDeadline, "allow"),
				startedCall("r1", 1, "r1", "c1", source))
			results := namedRecords(recs, "tool.result")
			if len(results) != 1 || results[0].(*core.ToolResultRecord).Outcome != core.OutcomeOK {
				t.Fatal("the idempotent call did not finish")
			}
			if len(asker.asks) != 1 || ((<-asker.asks).AskID == "original") != (source == "job") {
				t.Fatal("only an unmigrated replay should keep the original ask")
			}
		})
	}
}

func TestReplayCannotTakeAnotherCallsHandlelessAsk(t *testing.T) {
	opts, asker := migrationOptions(t, core.ToolMigration{From: "legacy", To: "job"})
	const args = `{"text":"remove"}`
	recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "job", class: core.ClassSideEffecting}), startedRun("r1"),
		assistantCall("r1", 1, callBlock("c1", "job", args), callBlock("c2", "job", args)),
		callRecord("r1", 1, "r1", "c1", "job", args), callRecord("r1", 1, "r2", "c2", "job", args),
		askedRecord("r1", "original", "", "job", string(core.ClassSideEffecting), migrationDeadline, "allow"))
	asks := namedRecords(recs, "permission.asked")
	if len(asks) != 3 || len(asker.asks) != 2 {
		t.Fatal("expected both calls to reach admission")
	}
	first, second := asks[1].(*core.PermissionAskedRecord), asks[2].(*core.PermissionAskedRecord)
	if first.Handle != "r1" || first.AskID == "original" || first.Deadline == migrationDeadline || first.Fallback != "deny" {
		t.Fatalf("r1 inherited r2's approval: %+v", first)
	}
	if second.Handle != "r2" || second.AskID != "original" || second.Deadline != migrationDeadline || second.Fallback != "allow" {
		t.Fatalf("r2 lost its approval: %+v", second)
	}
}

func TestMigratedCallCannotTakeDestinationHandlelessAsk(t *testing.T) {
	opts, asker := migrationOptions(t, core.ToolMigration{From: "legacy", To: "job"})
	const args = `{"text":"remove"}`
	recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "legacy", class: core.ClassSideEffecting}), startedRun("r1"),
		assistantCall("r1", 1, callBlock("c1", "legacy", args)), callRecord("r1", 1, "r1", "c1", "legacy", args),
		askedRecord("r1", "a1", "", "job", string(core.ClassSideEffecting), migrationDeadline, "allow"))
	asks := namedRecords(recs, "permission.asked")
	if len(asks) != 2 || len(asker.asks) != 1 {
		t.Fatal("expected one fresh ask for the migrated call")
	}
	fresh := asks[1].(*core.PermissionAskedRecord)
	if fresh.AskID == "a1" || fresh.AskID != (<-asker.asks).AskID || fresh.Fallback != "deny" || fresh.Deadline == migrationDeadline {
		t.Fatalf("the migrated call inherited an unrelated approval: %+v", fresh)
	}
	answers := namedRecords(recs, "permission.answered")
	if len(answers) != 2 || answers[0].(*core.PermissionAnsweredRecord).AskID != "a1" || answers[0].(*core.PermissionAnsweredRecord).Decision != "deny" {
		t.Fatal("the unrelated ask was not denied separately")
	}
	if results := namedRecords(recs, "tool.result"); len(results) != 1 || results[0].(*core.ToolResultRecord).Outcome != core.OutcomeOK {
		t.Fatal("expected one successful result for the freshly approved call")
	}
}

func TestMigratedLiveAskClosesUnrelatedDestinationAsk(t *testing.T) {
	opts, asker := migrationOptions(t, core.ToolMigration{From: "legacy", To: "job"})
	const args = `{"text":"remove"}`
	recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: "legacy", class: core.ClassSideEffecting}), startedRun("r1"),
		assistantCall("r1", 1, callBlock("c1", "legacy", args)), callRecord("r1", 1, "r1", "c1", "legacy", args),
		askedRecord("r1", "a1", "", "job", string(core.ClassSideEffecting), migrationDeadline, "allow"),
		askedRecord("r1", "linked", "r1", "legacy", string(core.ClassSideEffecting), migrationDeadline, "deny"))
	if len(asker.asks) != 1 || (<-asker.asks).AskID != "linked" {
		t.Fatal("did not re-ask the approval that names the call")
	}
	answers := namedRecords(recs, "permission.answered")
	if len(answers) != 2 || answers[0].(*core.PermissionAnsweredRecord).AskID != "a1" || answers[0].(*core.PermissionAnsweredRecord).Decision != "deny" {
		t.Fatal("the destination ask was left unanswered")
	}
}

func TestToolMigrationExpiresAmbiguousHandlelessAsk(t *testing.T) {
	for _, source := range []string{"legacy", "job"} {
		t.Run(source, func(t *testing.T) {
			opts, asker := migrationOptions(t, core.ToolMigration{From: source, To: "job"})
			args := `{"text":"remove"}`
			recs := runMigration(t, opts, resumeHeader(t, &resumeTool{name: source, class: core.ClassSideEffecting}), startedRun("r1"),
				assistantCall("r1", 1, callBlock("c1", "job", args)), callRecord("r1", 1, "r1", "c1", "job", args),
				askedRecord("r1", "a1", "", source, string(core.ClassSideEffecting), migrationDeadline, "allow"))
			answers := namedRecords(recs, "permission.answered")
			if len(answers) != 2 {
				t.Fatalf("expected denial and a fresh answer, got %+v", answers)
			}
			first := answers[0].(*core.PermissionAnsweredRecord)
			if first.AskID != "a1" || first.Decision != "deny" {
				t.Fatalf("legacy ask: %+v", first)
			}
			if len(asker.asks) != 1 || (<-asker.asks).AskID == "a1" {
				t.Fatal("new action did not get a fresh ask")
			}
			asks := namedRecords(recs, "permission.asked")
			if len(asks) != 2 {
				t.Fatal("missing fresh ask")
			}
			if fresh := asks[1].(*core.PermissionAskedRecord); fresh.AskID == "a1" || fresh.Fallback != "deny" || fresh.Deadline == migrationDeadline {
				t.Fatalf("stale authority: %+v", fresh)
			}
			// Crash after expiring the old ask but before issuing the new one.
			for i, rec := range recs {
				if rec != first {
					continue
				}
				opts, second := migrationOptions(t, core.ToolMigration{From: source, To: "job"})
				runMigration(t, opts, recs[:i+1]...)
				if len(second.asks) != 1 || (<-second.asks).AskID == "a1" {
					t.Fatal("the next crash revived a stale ask id")
				}
				break
			}
		})
	}
}
