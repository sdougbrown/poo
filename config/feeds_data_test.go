package config

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/feed"
)

func TestNegativeFeedInstanceCapIsInvalid(t *testing.T) {
	_, err := Parse([]byte("version: 1\nfeeds:\n  max_instances: -1\n"), FormatYAML)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeInvalid || failure.Field != "feeds.max_instances" {
		t.Fatalf("got %v, want an invalid feeds.max_instances error", err)
	}
}

// stateFields decodes a filter state's serialized form, so a test reads
// exactly what the decision model would be sent.
func stateFields(t *testing.T, state feedDecisionState) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("encoding the decision state: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("the decision state %s is not valid JSON", raw)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decoding the decision state %s: %v", raw, err)
	}
	return fields
}

// dataKeys returns the top-level keys of a state's data, or nil when the
// state carries no data at all.
func dataKeys(t *testing.T, fields map[string]json.RawMessage) []string {
	t.Helper()
	raw, ok := fields["data"]
	if !ok {
		return nil
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("the state's data %s is not an object: %v", raw, err)
	}
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	return keys
}

// TestTheFilterStateCarriesOnlyTheAllowedData covers the allowlist: the
// state shows the keys the filter named, omits one the record does not
// carry, and sends no data at all when the filter names none.
func TestTheFilterStateCarriesOnlyTheAllowedData(t *testing.T) {
	record := json.RawMessage(`{"author":"umpire-bot","body":"the body","secret":"hidden"}`)
	cases := []struct {
		// name names the case.
		name string
		// keys is the filter's allowlist.
		keys []string
		// want is the data key set the state should show.
		want []string
	}{
		{name: "two of three keys", keys: []string{"author", "body"}, want: []string{"author", "body"}},
		{name: "a key the record does not carry", keys: []string{"author", "missing"}, want: []string{"author"}},
		{name: "no allowlist", keys: nil, want: nil},
		{name: "an empty allowlist", keys: []string{}, want: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state := filterState("inbox", "alice", "the note", record, c.keys, defaultFeedFilterBytes)
			fields := stateFields(t, state)
			got := dataKeys(t, fields)
			if len(got) != len(c.want) {
				t.Fatalf("the state's data keys are %v, want %v", got, c.want)
			}
			for _, key := range c.want {
				if _, ok := fields["data"]; !ok {
					t.Fatal("the state carries no data, want an object")
				}
				var data map[string]json.RawMessage
				if err := json.Unmarshal(fields["data"], &data); err != nil {
					t.Fatal(err)
				}
				if _, ok := data[key]; !ok {
					t.Errorf("the state's data is missing %q", key)
				}
			}
			if string(fields["feed"]) != `"inbox"` || string(fields["from"]) != `"alice"` || string(fields["text"]) != `"the note"` {
				t.Errorf("the state is %s, want the feed, sender and text beside the data", mustJSON(t, state))
			}
			if _, ok := fields["truncated"]; ok {
				t.Errorf("a state that fits is marked truncated: %s", mustJSON(t, state))
			}
		})
	}
}

// TestTheFilterStateNeverCarriesDataWithoutAnAllowlist covers the record's
// data when the filter names no keys: absent and empty lists both send
// none, whatever the record carries.
func TestTheFilterStateNeverCarriesDataWithoutAnAllowlist(t *testing.T) {
	for _, keys := range [][]string{nil, {}} {
		state := filterState("inbox", "", "the note", json.RawMessage(`{"author":"umpire-bot"}`), keys, defaultFeedFilterBytes)
		if _, ok := stateFields(t, state)["data"]; ok {
			t.Errorf("the state carries data for the allowlist %v", keys)
		}
	}
	// A record with no data sends none even under an allowlist.
	state := filterState("inbox", "", "the note", nil, []string{"author"}, defaultFeedFilterBytes)
	if _, ok := stateFields(t, state)["data"]; ok {
		t.Error("the state carries data for a record with none")
	}
}

// TestTheFilterStateIsTruncatedNotFailed covers the cap: a state over it
// is a bounded, valid JSON state marked truncated, with the text cut on a
// rune boundary and the record's data dropped before the text.
func TestTheFilterStateIsTruncatedNotFailed(t *testing.T) {
	const cap = 200
	text := strings.Repeat("é", 400) // 800 bytes, and no boundary is ASCII
	record := json.RawMessage(`{"body":"` + strings.Repeat("x", 400) + `"}`)
	state := filterState("inbox", "alice", text, record, []string{"body"}, cap)
	raw := mustJSON(t, state)
	if len(raw) > cap {
		t.Errorf("the state is %d bytes, over the %d-byte cap: %s", len(raw), cap, raw)
	}
	fields := stateFields(t, state)
	if _, ok := fields["truncated"]; !ok {
		t.Errorf("the truncated state is not marked: %s", raw)
	}
	if _, ok := fields["data"]; ok {
		t.Errorf("the truncated state still carries data: %s", raw)
	}
	var cut string
	if err := json.Unmarshal(fields["text"], &cut); err != nil {
		t.Fatalf("the truncated text is not a string: %v", err)
	}
	if !utf8.ValidString(cut) {
		t.Errorf("the truncated text cuts a rune: %q", cut)
	}
	if !strings.HasPrefix(text, cut) || cut == "" {
		t.Errorf("the truncated text %q is not a non-empty prefix of the message", cut)
	}
	// The sender and the feed are small and fixed, so both survive the
	// cut that shortens the text.
	if string(fields["feed"]) != `"inbox"` || string(fields["from"]) != `"alice"` {
		t.Errorf("the truncated state dropped the feed or sender: %s", raw)
	}
}

// TestTheFilterStateMeasuresTheEscapedLength covers the cap's measure: the
// serialized bytes, so a quote that doubles under escaping is counted.
func TestTheFilterStateMeasuresTheEscapedLength(t *testing.T) {
	const cap = 96
	text := strings.Repeat(`"`, 200) // 400 bytes once escaped
	state := filterState("inbox", "", text, nil, nil, cap)
	raw := mustJSON(t, state)
	if len(raw) > cap {
		t.Errorf("the state is %d bytes, over the %d-byte cap: %s", len(raw), cap, raw)
	}
	fields := stateFields(t, state)
	if _, ok := fields["truncated"]; !ok {
		t.Errorf("the escaped state is not marked truncated: %s", raw)
	}
}

// TestTheFilterPromptReplacesTheManifestData covers the runtime prompt's
// allowlist: the prompt's list is the one that applies while it is set,
// including an absent one, and the manifest's list is restored after.
func TestTheFilterPromptReplacesTheManifestData(t *testing.T) {
	manifest := &feed.Filter{
		Question:         "Does this message need attention?",
		MinNoProbability: 0.9,
		Data:             []string{"author"},
	}
	prompt := core.FeedFilterPrompt{Question: "Only the body matters."}
	set := func(p core.FeedFilterPrompt) core.FeedIO {
		return core.FeedIO{FilterPrompt: func() (core.FeedFilterPrompt, bool) { return p, true }}
	}

	fromPrompt, asked := questionOf(set(prompt), manifest)
	if !asked {
		t.Fatal("the prompt's question was not asked")
	}
	if fromPrompt.Data != nil {
		t.Errorf("the prompt inherited the manifest's data %v", fromPrompt.Data)
	}

	prompt.Data = []string{"body"}
	fromPrompt, _ = questionOf(set(prompt), manifest)
	if len(fromPrompt.Data) != 1 || fromPrompt.Data[0] != "body" {
		t.Errorf("the prompt's data is %v, want the body alone", fromPrompt.Data)
	}

	fromManifest, asked := questionOf(core.FeedIO{}, manifest)
	if !asked {
		t.Fatal("the manifest's question was not asked")
	}
	if len(fromManifest.Data) != 1 || fromManifest.Data[0] != "author" {
		t.Errorf("the manifest's data is %v, want the author alone", fromManifest.Data)
	}
}

// TestTheFeedFilterMaxBytesIsChecked covers the settings key: an absent key
// takes the default, a value at the minimum loads, and a smaller one is
// refused under the key the operator wrote.
func TestTheFeedFilterMaxBytesIsChecked(t *testing.T) {
	settings, err := Parse([]byte("version: 1\n"), FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	if settings.Feeds.Filter.MaxBytes != nil {
		t.Errorf("an absent feeds.filter.max_bytes is %v, want absent", *settings.Feeds.Filter.MaxBytes)
	}

	settings, err = Parse([]byte("version: 1\nfeeds:\n  filter:\n    max_bytes: 64\n"), FormatYAML)
	if err != nil {
		t.Fatalf("decoding the minimum: %v", err)
	}
	if got := settings.Feeds.Filter.MaxBytes; got == nil || *got != 64 {
		t.Errorf("the settings hold %v, want 64", got)
	}

	_, err = Parse([]byte("version: 1\nfeeds:\n  filter:\n    max_bytes: 63\n"), FormatYAML)
	if err == nil {
		t.Fatal("a cap below the minimum decoded, want a failure")
	}
	code, ok := CodeOf(err)
	if !ok || code != CodeInvalid {
		t.Fatalf("the failure is %v, want an invalid value", err)
	}
	var failure *Error
	if !errors.As(err, &failure) {
		t.Fatalf("the failure is %T, want a settings error", err)
	}
	if failure.Field != "feeds.filter.max_bytes" {
		t.Errorf("the failure names %q, want feeds.filter.max_bytes", failure.Field)
	}

	// The key reaches the discovery engine: a settings file that sets it
	// reports the leaf as set, the way every sibling key reports itself.
	settings, err = Parse([]byte("version: 1\nfeeds:\n  filter:\n    max_bytes: 16384\n"), FormatYAML)
	if err != nil {
		t.Fatalf("decoding the satisfied value: %v", err)
	}
	if available := Check(fieldsOf(settings), SettingsConditions{}, SettingsFields{}); !available.FeedsFilterMaxBytes.Satisfied {
		t.Errorf("a set feeds.filter.max_bytes is not satisfied: %+v", available.FeedsFilterMaxBytes)
	}
}

// mustJSON renders a state, failing the test when it does not encode.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %v: %v", value, err)
	}
	return string(raw)
}
