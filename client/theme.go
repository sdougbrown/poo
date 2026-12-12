package client

import (
	"maps"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// ResolveTheme keeps explicit colors and fills missing roles from their parents.
// The wire carries concrete colors, including any plugin-defined tokens.
func ResolveTheme(overrides map[string]protocol.ThemeToken) map[string]protocol.ThemeToken {
	table := base.Theme()
	tokens := make(map[string]protocol.ThemeToken, len(table))
	maps.Copy(tokens, overrides)
	for _, token := range table {
		if _, ok := tokens[token.Name]; ok {
			continue
		}
		if token.Ref != "" {
			tokens[token.Name] = tokens[token.Ref]
		} else {
			index := token.Index
			tokens[token.Name] = protocol.ThemeToken{Index: &index, RGB: token.RGB}
		}
	}
	return tokens
}
