package protocol_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAColorRoundTripsInEachForm covers the three forms a color takes on the
// wire: a token and an RGB value as strings, an index as a number.
func TestAColorRoundTripsInEachForm(t *testing.T) {
	rgb, err := protocol.ColorRGB("#1a2B3c")
	if err != nil {
		t.Fatalf("ColorRGB refused a valid value: %v", err)
	}
	for _, tt := range []struct {
		color protocol.Color
		wire  string
	}{
		{protocol.ColorToken("lifted"), `"lifted"`},
		{protocol.ColorIndex(0), `0`},
		{protocol.ColorIndex(255), `255`},
		{rgb, `"#1a2B3c"`},
	} {
		encoded, err := json.Marshal(tt.color)
		if err != nil {
			t.Fatalf("encoding %s: %v", tt.wire, err)
		}
		if string(encoded) != tt.wire {
			t.Errorf("encoded %s, want %s", encoded, tt.wire)
		}
		var decoded protocol.Color
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("decoding %s: %v", encoded, err)
		}
		if decoded != tt.color {
			t.Errorf("%s decoded to %+v, want %+v", encoded, decoded, tt.color)
		}
	}
}

// TestAMalformedColorIsRefused covers the values no form takes: a client
// refuses the update rather than painting a color the host never meant.
func TestAMalformedColorIsRefused(t *testing.T) {
	for _, raw := range []string{`"#12345"`, `"#1234567"`, `"#gg0000"`, `""`, `256`, `-1`, `1.5`, `{}`, `true`} {
		var color protocol.Color
		if err := json.Unmarshal([]byte(raw), &color); err == nil {
			t.Errorf("the color %s was accepted as %+v", raw, color)
		}
	}
	if _, err := protocol.ColorRGB("red"); err == nil {
		t.Error("ColorRGB accepted a token")
	}
}

// TestAnUnsetColorIsOmitted covers a segment that names no color: the
// attribute is absent, not null, so a client applies its own default.
func TestAnUnsetColorIsOmitted(t *testing.T) {
	encoded, err := json.Marshal(protocol.Segment{Text: "x", Fg: protocol.ColorIndex(196)})
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"text":"x","fg":196}` {
		t.Errorf("the segment encoded as %s", encoded)
	}
}

// TestAViewUpdateSendsAnEmptyCollection covers presence: an empty palette
// clears the client's, so it is sent, while an absent one leaves it alone.
func TestAViewUpdateSendsAnEmptyCollection(t *testing.T) {
	update := protocol.ViewUpdate{
		SessionID: "s1", View: 1, Rev: 2,
		Palette:     []protocol.PaletteEntry{},
		Diagnostics: []protocol.Diagnostic{},
	}
	encoded, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["palette"]) != "[]" || string(fields["diagnostics"]) != "[]" {
		t.Errorf("the empty collections were not sent: %s", encoded)
	}
	for _, absent := range []string{"keymap", "intents", "theme", "state", "slots", "availability"} {
		if _, ok := fields[absent]; ok {
			t.Errorf("the absent %s was sent: %s", absent, encoded)
		}
	}
	var decoded protocol.ViewUpdate
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Palette == nil || decoded.Keymap != nil {
		t.Errorf("presence did not survive the round trip: palette %v, keymap %v", decoded.Palette, decoded.Keymap)
	}
}

// TestAViewSnapshotRoundTrips covers view/open's result: every collection is
// present even when the host left it nil, and a full snapshot survives the
// wire unchanged.
func TestAViewSnapshotRoundTrips(t *testing.T) {
	encoded, err := json.Marshal(protocol.ViewSnapshot{View: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"view":1,"rev":0,"theme":{"tokens":{}},"keymap":[],"palette":[],"intents":{},"availability":{},"slots":{},"state":{},"diagnostics":[]}`
	if string(encoded) != want {
		t.Errorf("the empty snapshot encoded as\n%s\nwant\n%s", encoded, want)
	}

	index := uint8(235)
	snapshot := protocol.ViewSnapshot{
		View: 3, Rev: 7,
		Theme:   protocol.Theme{Tokens: map[string]protocol.ThemeToken{"ink": {Index: &index, RGB: "#262626"}}},
		Keymap:  []protocol.KeyBinding{{Scope: "editor", Key: "enter", Do: []string{"run.steer", "prompt.submit"}}},
		Palette: []protocol.PaletteEntry{{ID: "model", Title: "Model", Intent: "form.open", Args: json.RawMessage(`{"form":"session"}`)}},
		Intents: map[string]protocol.IntentInfo{"run.cancel": {Title: "Cancel"}},
		Availability: map[string]protocol.Availability{
			"run.cancel": {Enabled: false, Reason: "no run is active"},
		},
		Slots: map[string]protocol.Slot{"footer.left": {Lines: []protocol.Line{{
			Style: "powerline",
			Segments: []protocol.Segment{
				{Text: " π ", Fg: protocol.ColorIndex(196), Bg: protocol.ColorToken("lifted"), Bold: true},
				{Text: "81%", Priority: 1, DropBelow: 55},
			},
		}}}},
		State:       json.RawMessage(`{"rev":12}`),
		Diagnostics: []protocol.Diagnostic{{Source: "dougpro.star", Line: 4, Message: "boom"}},
	}
	encoded, err = json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded protocol.ViewSnapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, snapshot) {
		t.Errorf("the snapshot changed on the wire:\n%+v\nwant\n%+v", decoded, snapshot)
	}
}
