package viewhost

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	umpire "github.com/umpire-tools/umpire-go"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/schema"
	"github.com/sdougbrown/poo/wire/protocol"
)

// formCatalog is a catalog whose chat models disagree about reasoning: two
// effort models with disjoint levels, a budget model that declares none, and
// a model with no reasoning control.
var formCatalog = protocol.ModelsResult{Models: []protocol.ModelInfo{
	{Name: "fast", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: []string{"low", "high"}},
	{Name: "deep", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeEffort, ReasoningLevels: []string{"minimal", "maximal"}},
	{Name: "budget", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeBudget},
	{Name: "plain", Ops: []string{"chat"}, ReasoningMode: protocol.ReasoningModeNone},
	{Name: "embedder", Ops: []string{"embed"}},
}}

// newFormHost opens a view on a session running fast at low, over
// formCatalog. configure, when set, answers session/configure; settings,
// when set, answers settings/get.
func newFormHost(t *testing.T, opts Options, configure func(protocol.ConfigureParams) (json.RawMessage, *protocol.Error), settings json.RawMessage) *testHost {
	t.Helper()
	state := idleState()
	state.Model = poo.LiveModel{Chat: "fast", Reasoning: "low", ReasoningMode: "effort", ReasoningLevels: []string{"low", "high"}}
	th := newTestHost(t, opts, state)
	th.conn.answer = func(method string, params any) (json.RawMessage, *protocol.Error) {
		switch method {
		case protocol.MethodModelsList:
			encoded, err := json.Marshal(formCatalog)
			if err != nil {
				panic(err)
			}
			return encoded, nil
		case protocol.MethodSessionConfigure:
			if configure != nil {
				return configure(params.(protocol.ConfigureParams))
			}
		case protocol.MethodSettingsGet:
			if settings != nil {
				return settings, nil
			}
		}
		return json.RawMessage("{}"), nil
	}
	th.open()
	return th
}

// form answers view/form and fails on a refusal.
func (th *testHost) form(name string) protocol.FormSnapshot {
	th.t.Helper()
	snapshot, rerr := th.host.Form(protocol.FormParams{SessionID: "s1", Form: name})
	if rerr != nil {
		th.t.Fatalf("view/form %s: %v", name, rerr)
	}
	return snapshot
}

// judge evaluates a draft the way a client does with its umpire port: the
// snapshot's schema, its fixed conditions, and each derived condition looked
// up for the draft's value of the field it follows.
func judge(t *testing.T, snapshot protocol.FormSnapshot, draft map[string]any) umpire.AvailabilityMap {
	t.Helper()
	parsed, err := umpire.ParseSchema(snapshot.Schema)
	if err != nil {
		t.Fatalf("the %s form's schema does not parse: %v", snapshot.Form, err)
	}
	engine, err := umpire.NewFromSchema(parsed)
	if err != nil {
		t.Fatalf("the %s form's schema does not build: %v", snapshot.Form, err)
	}
	// The snapshot crosses the wire as JSON, so the client reads lists as
	// JSON arrays.
	var wire struct {
		Conditions map[string]any                       `json:"conditions"`
		Derived    map[string]protocol.DerivedCondition `json:"derived"`
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	conditions := map[string]any{}
	for name, value := range wire.Conditions {
		conditions[name] = value
	}
	for name, derived := range wire.Derived {
		key, _ := draft[derived.From].(string)
		conditions[name] = derived.Table[key]
	}
	judged, err := engine.Check(draft, conditions, nil)
	if err != nil {
		t.Fatalf("judging %v: %v", draft, err)
	}
	return judged
}

// judgeSettings evaluates a settings form's values and conditions with the
// check generated from the same schema the form carries. The Go umpire
// evaluator does not read every operator the settings schema uses, and the
// generated check does, so it stands in for a client's umpire port here.
func judgeSettings(t *testing.T, snapshot protocol.FormSnapshot) config.SettingsAvailability {
	t.Helper()
	var fields config.SettingsFields
	var conditions config.SettingsConditions
	for from, to := range map[any]any{&snapshot.Values: &fields, &snapshot.Conditions: &conditions} {
		encoded, err := json.Marshal(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, to); err != nil {
			t.Fatalf("the settings form does not read as the check's input: %v", err)
		}
	}
	return config.Check(fields, conditions, config.SettingsFields{})
}

// TestSwitchingTheDraftModelChangesTheFairLevels covers the derived table: a
// level is fair for the model drafted beside it, so switching the draft from
// one model to another with disjoint levels moves which levels are fair.
func TestSwitchingTheDraftModelChangesTheFairLevels(t *testing.T) {
	th := newFormHost(t, Options{}, nil, nil)
	snapshot := th.form(formSession)
	if snapshot.Values[fieldChatModel] != "fast" || snapshot.Values[fieldReasoning] != "low" {
		t.Errorf("the form's values are %v, want the session's fast at low", snapshot.Values)
	}
	if models := snapshot.Fields[0].Options; !slices.Equal(models, []string{"budget", "deep", "fast", "plain"}) {
		t.Errorf("the form offers %v, want the catalog's chat models", models)
	}

	for _, tc := range []struct {
		model, level string
		fair         bool
	}{
		{"fast", "high", true},
		{"fast", "maximal", false},
		{"deep", "maximal", true},
		{"deep", "high", false},
	} {
		status := judge(t, snapshot, map[string]any{fieldChatModel: tc.model, fieldReasoning: tc.level})[fieldReasoning]
		if status.Fair != tc.fair {
			t.Errorf("%s at %s is fair=%v, want %v (%s)", tc.model, tc.level, status.Fair, tc.fair, status.Reason)
		}
	}
}

// TestAModelWithoutLevelsOffersNone covers the two models the derived table
// gives nothing to pick: a budget model that declares no levels has no fair
// level, and a model with no reasoning control hides the field.
func TestAModelWithoutLevelsOffersNone(t *testing.T) {
	th := newFormHost(t, Options{}, nil, nil)
	snapshot := th.form(formSession)

	budget := judge(t, snapshot, map[string]any{fieldChatModel: "budget", fieldReasoning: "high"})[fieldReasoning]
	if !budget.Enabled || budget.Fair {
		t.Errorf("a level for the budget model is enabled=%v fair=%v, want enabled and unfair", budget.Enabled, budget.Fair)
	}
	plain := judge(t, snapshot, map[string]any{fieldChatModel: "plain"})[fieldReasoning]
	if plain.Enabled {
		t.Error("the reasoning field is enabled for a model with no reasoning control")
	}
}

// TestASubmitRoutesToConfigureAndUpdatesTheState covers the round trip: a
// fair draft reaches session/configure with exactly the form's two fields,
// the configure's result is the submit's, and the form reads the state the
// configure published.
func TestASubmitRoutesToConfigureAndUpdatesTheState(t *testing.T) {
	var th *testHost
	th = newFormHost(t, Options{}, func(params protocol.ConfigureParams) (json.RawMessage, *protocol.Error) {
		th.src.publish(func(state *poo.LiveState) {
			state.Model.Chat = params.Models.Chat
			state.Model.Reasoning = params.Reasoning
		})
		return json.RawMessage(`{"models":{"chat":"deep"},"reasoning":"maximal"}`), nil
	}, nil)

	result, rerr := th.host.FormSubmit(protocol.FormSubmitParams{SessionID: "s1", Form: formSession,
		Values: map[string]any{fieldChatModel: "deep", fieldReasoning: "maximal"}})
	if rerr != nil {
		t.Fatalf("submitting a fair draft: %v", rerr)
	}
	if string(result) != `{"models":{"chat":"deep"},"reasoning":"maximal"}` {
		t.Errorf("the submit answered %s, not the configure's result", result)
	}
	routed := th.conn.routed()
	if len(routed) != 1 || routed[0].method != protocol.MethodSessionConfigure {
		t.Fatalf("the submit routed %v, want one session/configure", routed)
	}
	if got := string(routed[0].params); got != `{"session_id":"s1","models":{"chat":"deep"},"reasoning":"maximal"}` {
		t.Errorf("the configure's params are %s", got)
	}
	after := th.form(formSession)
	if after.Values[fieldChatModel] != "deep" || after.Values[fieldReasoning] != "maximal" {
		t.Errorf("after the submit the form reads %v", after.Values)
	}
}

// TestASubmittedLevelComparesWithoutCase covers the level names' comparison:
// a level that differs from a declared one only in case is judged fair and
// routes the declared name, the way the reasoning.set intent reads it.
func TestASubmittedLevelComparesWithoutCase(t *testing.T) {
	var th *testHost
	th = newFormHost(t, Options{}, func(params protocol.ConfigureParams) (json.RawMessage, *protocol.Error) {
		th.src.publish(func(state *poo.LiveState) {
			state.Model.Reasoning = params.Reasoning
		})
		return json.RawMessage(`{"reasoning":"high"}`), nil
	}, nil)

	if _, rerr := th.host.FormSubmit(protocol.FormSubmitParams{SessionID: "s1", Form: formSession,
		Values: map[string]any{fieldReasoning: "High"}}); rerr != nil {
		t.Fatalf("submitting a level in another case: %v", rerr)
	}
	routed := th.conn.routed()
	if len(routed) != 1 {
		t.Fatalf("the submit routed %v, want one session/configure", routed)
	}
	if !strings.Contains(string(routed[0].params), `"reasoning":"high"`) {
		t.Errorf("the configure's params are %s, want the declared level's name", routed[0].params)
	}
	after := th.form(formSession)
	if after.Values[fieldReasoning] != "high" {
		t.Errorf("after the submit the form reads %v, want the declared name", after.Values)
	}
}

// TestTheSessionSchemaAgreesWithTheIntentTable covers the two places the
// reasoning rules are written: the session form's schema and the base intent
// table's reasoning.set rules. Both are judged in production, so a condition
// the form names must be one the intent's contract declares, and where both
// write a rule for one condition the reason must be the same — a one-sided
// edit of the reasoning contract fails here.
func TestTheSessionSchemaAgreesWithTheIntentTable(t *testing.T) {
	var schema struct {
		Conditions map[string]any `json:"conditions"`
		Rules      []struct {
			Field  string         `json:"field"`
			When   map[string]any `json:"when"`
			Reason string         `json:"reason"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(sessionSchema, &schema); err != nil {
		t.Fatal(err)
	}
	var table struct {
		Conditions map[string]any `json:"conditions"`
		Rules      []struct {
			Field  string         `json:"field"`
			When   map[string]any `json:"when"`
			Reason string         `json:"reason"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(base.Intents, &table); err != nil {
		t.Fatal(err)
	}

	for condition := range schema.Conditions {
		if _, ok := table.Conditions[condition]; !ok {
			t.Errorf("the session form names the condition %q, which the intent table does not declare", condition)
		}
	}
	settable := map[string]string{}
	for _, rule := range table.Rules {
		if rule.Field != "reasoning.set" {
			continue
		}
		if condition, ok := rule.When["condition"].(string); ok {
			settable[condition] = rule.Reason
		}
	}
	// A form rule with no table counterpart is one the intent's route checks
	// in code — the level's fairness, which reads the same condition the
	// table declares. Each must be named here, so a renamed condition fails.
	routed := map[string]bool{"reasoning_levels": true}
	matched := 0
	for _, rule := range schema.Rules {
		condition, ok := rule.When["condition"].(string)
		if !ok {
			continue
		}
		if routed[condition] {
			delete(routed, condition)
			continue
		}
		reason, ok := settable[condition]
		if !ok {
			t.Errorf("the form judges %s, but the intent table's reasoning.set rules do not name it", condition)
			continue
		}
		matched++
		if reason != rule.Reason {
			t.Errorf("the form's %s rule says %q, the intent's says %q", condition, rule.Reason, reason)
		}
	}
	if len(routed) != 0 {
		t.Errorf("the form judges conditions the intent contract does not name: %v", routed)
	}
	if matched == 0 {
		t.Error("no rule of the session form matches one of the intent table's: the schemas have drifted")
	}
}

// TestASubmitTheFormDoesNotAllowIsRefused covers the host's own judgement of
// a draft: what the form does not name, offer or find fair answers
// form_invalid, with the umpire's reason for an unfair level, and routes
// nothing.
func TestASubmitTheFormDoesNotAllowIsRefused(t *testing.T) {
	settings := json.RawMessage(`{"version":1}`)
	th := newFormHost(t, Options{DisplaySettings: config.DisplaySettings}, nil, settings)
	for _, tc := range []struct {
		name   string
		form   string
		values map[string]any
		reason string
	}{
		{"an unfair level", formSession, map[string]any{fieldChatModel: "deep", fieldReasoning: "high"}, "the chat model does not declare this level"},
		{"a level for a model without control", formSession, map[string]any{fieldChatModel: "plain", fieldReasoning: "high"}, "does not control its reasoning"},
		{"an unknown field", formSession, map[string]any{fieldChatModel: "fast", "temperature": 1.0}, "temperature"},
		{"another role", formSession, map[string]any{"models.decider": "fast"}, "models.decider"},
		{"a model the catalog does not serve for chat", formSession, map[string]any{fieldChatModel: "embedder"}, "embedder"},
		{"the read-only settings", formSettings, map[string]any{"ui": "tui"}, "read-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rerr := th.host.FormSubmit(protocol.FormSubmitParams{SessionID: "s1", Form: tc.form, Values: tc.values})
			if rerr == nil {
				t.Fatal("the submit was taken")
			}
			if data := rerr.Data; data == nil || data.Code != protocol.DataFormInvalid {
				t.Errorf("the refusal is %v, want form_invalid", rerr)
			}
			if !strings.Contains(rerr.Message, tc.reason) {
				t.Errorf("the refusal %q does not say %q", rerr.Message, tc.reason)
			}
		})
	}
	if routed := th.conn.routed(); len(routed) != 0 {
		t.Errorf("a refused submit routed %v", routed)
	}
}

// TestTheSettingsFormNeverCarriesFreeText covers the display projection: the
// form shows the leaves the settings schema declares and nothing else of the
// document, a list stays a list, and a free-text leaf is masked with its
// value left behind in the host.
func TestTheSettingsFormNeverCarriesFreeText(t *testing.T) {
	const secret = "sk-sentinel-4b1d"
	settings := json.RawMessage(`{
		"version": 1,
		"ui": "tui",
		"system_prompt": {"append": "the key is ` + secret + `"},
		"tools": {"fetch": {"user_agent": "` + secret + `"}, "env": {"passthrough": ["HOME", "PATH"]}},
		"endpoints": {"home": {"endpoint": "http://localhost:1", "api_key": "` + secret + `"}}
	}`)
	th := newFormHost(t, Options{DisplaySettings: config.DisplaySettings}, nil, settings)
	snapshot := th.form(formSettings)

	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secret) {
		t.Fatalf("the serialized settings form carries the secret: %s", encoded)
	}
	for _, name := range []string{"system_prompt.append", "tools.fetch.user_agent"} {
		i := slices.IndexFunc(snapshot.Fields, func(f protocol.FormField) bool { return f.Name == name })
		if i < 0 || !snapshot.Fields[i].Masked {
			t.Errorf("%s is not a masked field", name)
		}
		if _, ok := snapshot.Values[name]; ok {
			t.Errorf("%s has a value in the form", name)
		}
	}
	if snapshot.Values["ui"] != "tui" {
		t.Errorf("ui reads %v, want the name it holds", snapshot.Values["ui"])
	}
	if got, _ := json.Marshal(snapshot.Values["tools.env.passthrough"]); string(got) != `["HOME","PATH"]` {
		t.Errorf("tools.env.passthrough reads %s, want the list", got)
	}
	// The display form carries no umpire schema: the settings rules speak a
	// contains op the client's evaluator does not, and there is nothing to
	// submit. The schema is absent on the wire, not an unparsable null.
	encoded, err = json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"schema"`) {
		t.Errorf("the settings form carries a schema: %s", encoded)
	}
}

// TestTheUnmaskedTextNamesDeclaredLeaves holds the masking list to the
// embedded schema: every name the form shows is a text leaf the schema
// declares, so a leaf the schema renames or drops fails here instead of
// silently masking an operator's value. The list's other direction — a
// schema leaf that gains a closed vocabulary — is a human decision the
// schema does not carry as data.
func TestTheUnmaskedTextNamesDeclaredLeaves(t *testing.T) {
	var declared struct {
		Fields map[string]struct {
			IsEmpty string `json:"isEmpty"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(schema.Settings, &declared); err != nil {
		t.Fatal(err)
	}
	for _, name := range unmaskedText {
		field, ok := declared.Fields[name]
		if !ok {
			t.Errorf("the unmasked list names %q, which the settings schema does not declare", name)
			continue
		}
		if field.IsEmpty != string(umpire.EmptyString) {
			t.Errorf("the unmasked list names %q, a %s leaf, want text", name, field.IsEmpty)
		}
	}
}

// TestTheWireAskerRuleFollowsTheClientsCapability covers the runtime
// condition: the settings form carries whether this connection's client
// answers asks, so a chain naming the wire asker is judged unfair exactly
// when it does not.
func TestTheWireAskerRuleFollowsTheClientsCapability(t *testing.T) {
	settings := json.RawMessage(`{"version":1,"permission":{"askers":["wire"]}}`)
	th := newFormHost(t, Options{DisplaySettings: config.DisplaySettings}, nil, settings)

	for _, answers := range []bool{false, true} {
		th.conn.mu.Lock()
		th.conn.permissionAnswers = answers
		th.conn.mu.Unlock()
		status := judgeSettings(t, th.form(formSettings)).PermissionAskers
		if status.Fair != answers {
			t.Errorf("with permission_answers=%v the wire asker is fair=%v", answers, status.Fair)
		}
		reason := ""
		if status.Reason != nil {
			reason = *status.Reason
		}
		if !answers && !strings.Contains(reason, "needs a wire client") {
			t.Errorf("the unfair chain says %q", reason)
		}
	}
}

// TestFormOpenAnswersTheFormsThePaletteOffers covers form.open through
// view/intent: every form the palette offers opens to its snapshot, and the
// intent's arguments are checked as strictly as every other intent's.
func TestFormOpenAnswersTheFormsThePaletteOffers(t *testing.T) {
	th := newFormHost(t, Options{DisplaySettings: config.DisplaySettings}, nil, json.RawMessage(`{"version":1}`))
	snapshot := th.open()
	var opened []string
	for _, entry := range snapshot.Palette {
		if entry.Intent != "form.open" {
			continue
		}
		raw, rerr := th.intent(entry.Intent, string(entry.Args))
		if rerr != nil {
			t.Fatalf("the palette's %s did not open: %v", entry.ID, rerr)
		}
		var form protocol.FormSnapshot
		if err := json.Unmarshal(raw, &form); err != nil {
			t.Fatalf("decoding the %s form: %v", entry.ID, err)
		}
		opened = append(opened, form.Form)
	}
	if !slices.Equal(opened, []string{formSession, formSettings}) {
		t.Errorf("the palette opened %v, want both forms", opened)
	}

	for _, args := range []string{`{}`, `{"form":"session","session_id":"s2"}`} {
		if _, rerr := th.intent("form.open", args); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataViewArgsInvalid {
			t.Errorf("form.open with %s answered %v, want view_args_invalid", args, rerr)
		}
	}
	if _, rerr := th.intent("form.open", `{"form":"ghost"}`); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataUnknownForm {
		t.Errorf("form.open of an unknown form answered %v, want unknown_form", rerr)
	}
}
