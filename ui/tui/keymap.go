package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The focus scopes the keymap binds keys in. A key resolves in the scope the
// focus is in, and the global scope always applies on top of it.
const (
	scopeGlobal         = "global"
	scopeEditor         = "editor"
	scopeJobs           = "jobs"
	scopeOverlayAsk     = "overlay.ask"
	scopeOverlayPalette = "overlay.palette"
	scopeOverlayPanel   = "overlay.panel"
	scopeOverlayForm    = "overlay.form"
)

// isProtected reports whether an intent answers a permission ask. The
// protected ones resolve only inside the ask overlay, for the ask it shows:
// a plugin's binding, a palette entry or a stray key can never approve a
// call. The list is the base data's own, so one edit protects an intent on
// every surface.
func isProtected(intent string) bool {
	return slices.Contains(base.ProtectedIntents, intent)
}

// keymap is the keys a client resolves.
//
// The base keymap is data (client/base), so every client binds the same keys;
// a host may send its own with a view, and the last one a client holds is the
// one it resolves. The entries are the protocol's own shape — the document the
// base embeds and the list a host sends are one contract.
type keymap struct {
	bindings []protocol.KeyBinding
}

// loadKeymap reads a keymap document.
func loadKeymap(raw []byte) (keymap, error) {
	var document struct {
		Version  int                   `json:"version"`
		Bindings []protocol.KeyBinding `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return keymap{}, fmt.Errorf("tui: reading the keymap: %w", err)
	}
	return keymap{bindings: document.Bindings}, nil
}

// baseKeymap returns the keymap every client starts from.
func baseKeymap() keymap {
	keys, err := loadKeymap(base.Keymap)
	if err != nil {
		// The base keymap is embedded in the binary: a document that will
		// not parse is a build fault, and no keystroke resolves without it.
		panic(err)
	}
	return keys
}

// withBindings returns the keymap a host sent, or the receiver when the host
// sent none: an empty keymap is a host that renders chrome and leaves the keys
// to the client.
func (k keymap) withBindings(sent []protocol.KeyBinding) keymap {
	if len(sent) == 0 {
		return k
	}
	return keymap{bindings: sent}
}

// actions returns the actions a key tries in a scope, the scope's entries
// first and the global ones after them: a key the focus binds means what the
// focus says, and the global binding is what remains.
func (k keymap) actions(scope, key string) []string {
	return append(k.bound(scope, key), k.bound(scopeGlobal, key)...)
}

// bound returns the actions a scope's own entries bind a key to.
func (k keymap) bound(scope, key string) []string {
	var out []string
	for _, entry := range k.bindings {
		if entry.Scope == scope && entry.Key == key {
			out = append(out, entry.Do...)
		}
	}
	return out
}

// keyName is the name a keymap entry uses for a key press.
//
// The base keymap names keys the way a person says them — "enter", "esc",
// "ctrl+j", "alt+j", "G" — so the mapping is explicit rather than a
// serialization of the terminal's own encoding.
func keyName(msg tea.KeyPressMsg) string {
	key := tea.Key(msg)
	// Alt is a modifier on the key's own name. A terminal sends alt+j as ESC
	// then j, or as a keyboard-protocol report, and both arrive as j with the
	// alt flag and no text; a shifted letter arrives lowercase with the shift
	// flag too, and is named by its capital, as "G" is.
	if key.Mod.Contains(tea.ModAlt) {
		key.Mod &^= tea.ModAlt
		key.Text = ""
		if key.Mod.Contains(tea.ModShift) && key.Code >= 'a' && key.Code <= 'z' {
			key.Mod &^= tea.ModShift
			key.Text = string(key.Code - 'a' + 'A')
		}
		name := keyName(tea.KeyPressMsg(key))
		if rest, ok := strings.CutPrefix(name, "ctrl+"); ok {
			return "ctrl+alt+" + rest
		}
		return "alt+" + name
	}
	switch key.Code {
	case tea.KeyEnter:
		return "enter"
	case tea.KeyEscape:
		return "esc"
	case tea.KeyTab:
		if key.Mod.Contains(tea.ModShift) {
			return "shift+tab"
		}
		return "tab"
	case tea.KeySpace:
		return "space"
	case tea.KeyBackspace:
		return "backspace"
	case tea.KeyUp:
		return "up"
	case tea.KeyDown:
		return "down"
	case tea.KeyLeft:
		return "left"
	case tea.KeyRight:
		return "right"
	}
	// A control byte is the terminal's own delivery of a modified key:
	// ctrl+j arrives as 0x0a and ctrl+p as 0x10, with or without the
	// modifier flag the synthetic shapes carry. Both read as the binding's
	// name.
	if key.Code >= 0x01 && key.Code <= 0x1a {
		return "ctrl+" + string(rune(key.Code+'a'-1))
	}
	if key.Mod.Contains(tea.ModCtrl) && key.Code >= 'a' && key.Code <= 'z' {
		return "ctrl+" + string(key.Code)
	}
	if key.Text != "" {
		return key.Text
	}
	return string(key.Code)
}

// isLocal reports whether an action changes no session state: the client's own
// scrolling, focus and overlays.
func isLocal(action string) bool {
	return len(action) > len("local.") && action[:len("local.")] == "local."
}
