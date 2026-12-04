package viewhost

import (
	"encoding/json"
	"fmt"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// baseTheme is the token set every view starts from, each with a 256-color
// index and an RGB value: a client renders the RGB on a truecolor terminal and
// the index otherwise.
var baseTheme = []struct {
	name  string
	index uint8
	rgb   string
}{
	{"fg", 252, "#d0d0d0"},
	{"bg", 234, "#1c1c1c"},
	{"ink", 235, "#262626"},
	{"surface", 236, "#303030"},
	{"raised", 238, "#444444"},
	{"lifted", 246, "#949494"},
	{"muted", 245, "#8a8a8a"},
	{"accent", 75, "#5fafff"},
	{"ok", 71, "#5faf5f"},
	{"warn", 214, "#ffaf00"},
	{"alert", 160, "#d70000"},
	{"blue", 33, "#0087ff"},
	{"green", 71, "#5faf5f"},
	{"gold", 220, "#ffd700"},
	{"orange", 208, "#ff8700"},
	{"red", 196, "#ff0000"},
}

// staticView is what every view of a connection shares and nothing in a
// session changes: the theme, the keymap, the intents and the palette.
type staticView struct {
	table   *intentTable
	theme   protocol.Theme
	keymap  []protocol.KeyBinding
	intents map[string]protocol.IntentInfo
	palette []protocol.PaletteEntry
}

// newStaticView builds the shared parts from the base data.
func newStaticView() staticView {
	table := newIntentTable()
	theme := protocol.Theme{Tokens: make(map[string]protocol.ThemeToken, len(baseTheme))}
	for _, token := range baseTheme {
		index := token.index
		theme.Tokens[token.name] = protocol.ThemeToken{Index: &index, RGB: token.rgb}
	}
	var keymap struct {
		Bindings []protocol.KeyBinding `json:"bindings"`
	}
	if err := json.Unmarshal(base.Keymap, &keymap); err != nil {
		panic(fmt.Sprintf("viewhost: the base keymap does not decode: %v", err))
	}
	infos := make(map[string]protocol.IntentInfo, len(intents))
	var palette []protocol.PaletteEntry
	for _, id := range table.order {
		spec, ok := intents[id]
		if !ok {
			continue
		}
		infos[id] = protocol.IntentInfo{Title: spec.title, Args: spec.args}
		// The palette offers what a person can run without typing
		// arguments: the intents that take none.
		if spec.args == nil {
			palette = append(palette, protocol.PaletteEntry{ID: id, Title: spec.title, Intent: id})
		}
	}
	return staticView{
		table:   table,
		theme:   theme,
		keymap:  keymap.Bindings,
		intents: infos,
		palette: palette,
	}
}
