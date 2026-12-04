package viewhost

import (
	"encoding/json"
	"fmt"
	"maps"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// baseTheme is the token set every view starts from, read from the base
// data client/base holds, so the host's chrome and every client's fallback
// paint from one table.
func baseTheme() []base.ThemeToken {
	return base.Theme()
}

// staticView is what every view of a connection shares and nothing in a
// session changes: the theme, the keymap, the intents and the palette.
type staticView struct {
	evaluator *client.IntentEvaluator
	theme     protocol.Theme
	keymap    []protocol.KeyBinding
	intents   map[string]protocol.IntentInfo
	palette   []protocol.PaletteEntry
}

// newStaticView builds the shared parts from the base data and the plugins'
// additions to it: their theme tokens over the base's, their bindings ahead of
// the base keymap, and their intents and palette commands after the base's.
// The palette opens each of the forms the host serves.
func newStaticView(plugins *plugin.Set, forms []string) staticView {
	evaluator, err := client.NewIntentEvaluator()
	if err != nil {
		panic(fmt.Sprintf("viewhost: %v", err))
	}
	theme := protocol.Theme{Tokens: make(map[string]protocol.ThemeToken, len(baseTheme()))}
	for _, token := range baseTheme() {
		index := token.Index
		theme.Tokens[token.Name] = protocol.ThemeToken{Index: &index, RGB: token.RGB}
	}
	maps.Copy(theme.Tokens, plugins.Theme())
	var keymap struct {
		Bindings []protocol.KeyBinding `json:"bindings"`
	}
	if err := json.Unmarshal(base.Keymap, &keymap); err != nil {
		panic(fmt.Sprintf("viewhost: the base keymap does not decode: %v", err))
	}
	infos := make(map[string]protocol.IntentInfo, len(intents))
	var palette []protocol.PaletteEntry
	for _, id := range evaluator.Order() {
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
	for _, form := range forms {
		args, err := json.Marshal(map[string]string{"form": form})
		if err != nil {
			panic(fmt.Sprintf("viewhost: the %s form's arguments do not encode: %v", form, err))
		}
		palette = append(palette, protocol.PaletteEntry{ID: "form." + form, Title: formTitles[form], Intent: "form.open", Args: args})
	}
	maps.Copy(infos, plugins.Intents())
	return staticView{
		evaluator: evaluator,
		theme:     theme,
		keymap:    append(plugins.Bindings(), keymap.Bindings...),
		intents:   infos,
		palette:   append(palette, plugins.Commands()...),
	}
}
