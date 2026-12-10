package viewhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// gates are the conditions each routed intent waits on in the base table: the
// intent is available exactly when every one of them holds.
var gates = map[string][]string{
	"prompt.submit":   {"prompt_available"},
	"run.steer":       {"steer_available"},
	"run.cancel":      {"run_active"},
	"run.background":  {"call_backgroundable"},
	"job.cancel":      {"jobs_running"},
	"model.select":    {"prompt_available"},
	"reasoning.set":   {"prompt_available", "reasoning_settable"},
	"reasoning.cycle": {"prompt_available", "reasoning_cyclable"},
}

// TestAvailabilityFollowsTheStateFixturesConditions holds the host's
// availability to the client contract's own state fixtures: for every
// snapshot a client is expected to render, an intent is offered exactly when
// the conditions it waits on hold, a refusal says why, and the protected
// intents are left to the client.
func TestAvailabilityFollowsTheStateFixturesConditions(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "client", "testdata", "state", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("listing the client's state fixtures: %v (%d found)", err, len(paths))
	}
	evaluator, err := client.NewIntentEvaluator()
	if err != nil {
		t.Fatalf("the base table does not build: %v", err)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fixture struct {
				State      client.State   `json:"state"`
				Conditions map[string]any `json:"conditions"`
			}
			if err := json.Unmarshal(raw, &fixture); err != nil {
				t.Fatalf("decoding: %v", err)
			}
			availability := availabilityOf(evaluator, fixture.State)
			for intent, conditions := range gates {
				want := true
				for _, condition := range conditions {
					held, _ := fixture.Conditions[condition].(bool)
					want = want && held
				}
				got := availability[intent]
				if got.Enabled != want {
					t.Errorf("%s is enabled=%v, want %v from %v", intent, got.Enabled, want, conditions)
				}
				if !got.Enabled && got.Reason == "" {
					t.Errorf("%s is unavailable without a reason", intent)
				}
			}
			for _, intent := range base.ProtectedIntents {
				if _, ok := availability[intent]; ok {
					t.Errorf("the host judged the protected intent %s", intent)
				}
			}
		})
	}
}

// availabilityOf judges a fixture state the way the host does: the base
// table's own evaluator, with the ask the client answers held false, and
// the protected intents left out.
func availabilityOf(evaluator *client.IntentEvaluator, state client.State) map[string]protocol.Availability {
	judged, err := evaluator.Availability(state, false)
	if err != nil {
		panic(err)
	}
	out := make(map[string]protocol.Availability, len(judged))
	for intent, entry := range judged {
		if slices.Contains(base.ProtectedIntents, intent) {
			continue
		}
		out[intent] = entry
	}
	return out
}

// TestIntentRefusalsRouteNothing covers the narrowing the view surface makes
// over the methods it reaches: arguments the intent does not take, targets
// outside the session, and intents the surface never routes are refused, and
// nothing is dispatched for them.
func TestIntentRefusalsRouteNothing(t *testing.T) {
	state := idleState()
	activeRun(&state)
	state.Jobs = map[string]core.LiveJob{"job1": {Tool: "bash", Status: "running"}}
	th := newTestHost(t, Options{}, state)
	th.open()

	for _, tc := range []struct {
		name, intent, args, code string
	}{
		{"model.select with prompt overrides", "model.select", `{"model":"pro","prompt_overrides":{"replace":"x"}}`, protocol.DataViewArgsInvalid},
		{"model.select of a model that serves no chat", "model.select", `{"model":"embedder"}`, protocol.DataViewArgsInvalid},
		{"run.steer with another mode", "run.steer", `{"text":"go","mode":"interrupt"}`, protocol.DataViewArgsInvalid},
		{"run.steer naming another session", "run.steer", `{"text":"go","session_id":"s2"}`, protocol.DataViewArgsInvalid},
		{"job.cancel of another session's job", "job.cancel", `{"job":"job-of-s2"}`, protocol.DataViewArgsInvalid},
		{"run.cancel with arguments", "run.cancel", `{"run_id":"run9"}`, protocol.DataViewArgsInvalid},
		{"a prompt while a run is under way", "prompt.submit", `{"text":"hi"}`, protocol.DataIntentUnavailable},
		{"an ask's answer", "ask.allow", ``, protocol.DataProtectedIntent},
		{"an intent the view does not route", "session.delete", ``, protocol.DataUnknownIntent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rerr := th.intent(tc.intent, tc.args)
			if rerr == nil || rerr.Data == nil || rerr.Data.Code != tc.code {
				t.Errorf("the intent answered %v, want %s", rerr, tc.code)
			}
		})
	}
	if routed := th.conn.routed(); len(routed) != 0 {
		t.Errorf("refused intents dispatched %v", routed)
	}
}

// TestIntentsRouteWithTheViewsOwnSessionAndRun covers the params the host
// builds: the view's session, the state's current run, and the defaults the
// intents name.
func TestIntentsRouteWithTheViewsOwnSessionAndRun(t *testing.T) {
	state := idleState()
	activeRun(&state)
	state.Calls = map[string]core.LiveCall{
		"r9":  {Tool: "bash", Eligible: true},
		"r10": {Tool: "bash", Eligible: true},
		"r11": {Tool: "read"},
	}
	th := newTestHost(t, Options{}, state)
	th.open()

	state.Jobs = map[string]core.LiveJob{"job1": {Tool: "bash", Status: "running"}}
	th.src.publish(func(s *core.LiveState) { s.Jobs = state.Jobs })
	th.sync()

	route := func(intent, args string) dispatched {
		t.Helper()
		if _, rerr := th.intent(intent, args); rerr != nil {
			t.Fatalf("%s: %v", intent, rerr)
		}
		routed := th.conn.routed()
		return routed[len(routed)-1]
	}
	assertRouted(t, route("run.steer", `{"text":"look left"}`), protocol.MethodRunMessage,
		`{"session_id":"s1","text":"look left","mode":"steer"}`)
	assertRouted(t, route("run.background", ``), protocol.MethodRunBackground,
		`{"session_id":"s1","run_id":"run1","handle":"r10"}`)
	assertRouted(t, route("run.cancel", `{}`), protocol.MethodRunCancel,
		`{"session_id":"s1","run_id":"run1"}`)

	th.src.publish(settle)
	assertRouted(t, route("reasoning.cycle", ``), protocol.MethodSessionConfigure,
		`{"session_id":"s1","reasoning":"high"}`)
	assertRouted(t, route("model.select", `{"model":"pro"}`), protocol.MethodSessionConfigure,
		`{"session_id":"s1","models":{"chat":"pro"}}`)
	assertRouted(t, route("prompt.submit", `{"text":"hello there"}`), protocol.MethodRunPrompt,
		`{"session_id":"s1","text":"hello there"}`)
	assertRouted(t, route("job.cancel", `{"job":"job1"}`), protocol.MethodJobCancel,
		`{"session_id":"s1","job":"job1"}`)
	assertRouted(t, route("reasoning.set", `{"level":"low"}`), protocol.MethodSessionConfigure,
		`{"session_id":"s1","reasoning":"low"}`)
	// A level named in a different case than the catalog declares is the
	// level all the same: the cycle offers it, the configure accepts it.
	assertRouted(t, route("reasoning.set", `{"level":"Low"}`), protocol.MethodSessionConfigure,
		`{"session_id":"s1","reasoning":"Low"}`)

	if _, rerr := th.intent("reasoning.set", `{"level":"maximal"}`); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataViewArgsInvalid {
		t.Errorf("reasoning.set of an undeclared level answered %v, want view_args_invalid", rerr)
	}
}

func TestModelSelectReadsTheRefreshedCatalogBeforeTheNextLiveRevision(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	th.open()
	th.host.CatalogRefreshed(protocol.ModelsResult{Models: []protocol.ModelInfo{{Name: "fresh", Ops: []string{"chat"}}}})
	if _, err := th.intent("model.select", `{"model":"fresh"}`); err != nil {
		t.Fatal(err)
	}
	if routed := th.conn.routed(); len(routed) != 1 {
		t.Fatalf("the refreshed model did not route: %v", routed)
	} else {
		assertRouted(t, routed[0], protocol.MethodSessionConfigure, `{"session_id":"s1","models":{"chat":"fresh"}}`)
	}
}

// assertRouted compares a routed call with the method and params it should be.
func assertRouted(t *testing.T, got dispatched, method, params string) {
	t.Helper()
	var gotParams, wantParams any
	_ = json.Unmarshal(got.params, &gotParams)
	_ = json.Unmarshal([]byte(params), &wantParams)
	gotJSON, _ := json.Marshal(gotParams)
	wantJSON, _ := json.Marshal(wantParams)
	if got.method != method || !slices.Equal(gotJSON, wantJSON) {
		t.Errorf("routed %s %s, want %s %s", got.method, gotJSON, method, wantJSON)
	}
}
