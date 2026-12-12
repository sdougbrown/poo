// Package base holds the data every client of poo's wire starts from.
//
// The intent table says which actions the view surface can take and when each
// one is available; the keymap says which key raises which action in which
// focus scope. Both are data rather than code, so a client in another language
// reads the same table, and so a plugin extends what the TUI renders from
// rather than beside it. The contract's reference page — the conditions each
// rule reads, the scopes, the versioning — is docs/extending/client-contract.md,
// linked from the embedder's page in the same directory.
//
// The package embeds the files and nothing else, and imports the standard
// library: the bytes are the contract, and a reader parses them with whatever
// umpire implementation its language has.
package base

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
)

// Intents is the intent table: an umpire availability schema whose fields are
// the intents and whose rules gate them on the conditions client.Conditions
// derives.
//
// The one condition the table reads that no state answers is ask_outstanding,
// which gates the protected intents. Approving or denying a permission ask is a
// decision only the person in front of the terminal makes, so it is reachable
// from the client's own ask UI, and no plugin or key binding can name it.
//
// A rule's reason is what a client shows when the intent is unavailable, so the
// reasons are written as the answer to "why not".
//
//go:embed intents.umpire.json
var Intents []byte

// Keymap is the base keymap: an ordered list of bindings, each naming a key
// within a focus scope and the actions that key tries in order, the first
// available one winning.
//
// An action is an intent from Intents, or a local.* name for what changes no
// session state — scrolling, focus, opening the palette or the jobs panel,
// closing an overlay, a line break in the draft. Local actions are the client's own: the keymap names them
// so every client binds the same keys, and this package holds no behaviour
// behind them.
//
// The protected intents appear only in the overlay.ask scope, where the client
// draws the ask they answer.
//
//go:embed keymap.json
var Keymap []byte

// ProtectedIntents are the intents that answer a permission ask: consent is
// the person's at the client's own ask UI, so no route, key binding or
// palette entry outside that UI reaches one. The list is the base table's
// own contract, held beside the table it guards.
var ProtectedIntents = []string{"ask.allow", "ask.deny"}

// ThemeToken is one color of the base theme, named for the role it paints,
// in both forms a terminal can take: a 256-color index and an RGB value. A
// client renders the RGB on a truecolor terminal and the index otherwise.
type ThemeToken struct {
	Name  string `json:"name"`
	Index uint8  `json:"index"`
	RGB   string `json:"rgb"`
	Ref   string `json:"ref,omitempty"`
}

// Each role references an earlier token so clients can apply overrides in one pass.
//
//go:embed theme.json
var themeJSON []byte

var themeTable = func() []ThemeToken {
	var tokens []ThemeToken
	if err := json.Unmarshal(themeJSON, &tokens); err != nil {
		panic(fmt.Sprintf("base: the theme table does not decode: %v", err))
	}
	seen := make(map[string]ThemeToken, len(tokens))
	for i, token := range tokens {
		if token.Ref != "" {
			parent, ok := seen[token.Ref]
			if !ok {
				panic(fmt.Sprintf("base: %s references missing or later token %s", token.Name, token.Ref))
			}
			token.Index, token.RGB = parent.Index, parent.RGB
			tokens[i] = token
		}
		seen[token.Name] = token
	}
	return tokens
}()

// Theme reads the base theme's tokens.
func Theme() []ThemeToken {
	return slices.Clone(themeTable)
}
