package tui

import (
	"encoding/json"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The focus scopes the keymap binds keys in. A key resolves in the scope the
// focus is in, and the global scope always applies on top of it.
const (
	scopeGlobal         = "global"
	scopeEditor         = "editor"
	scopeTranscript     = "transcript"
	scopeJobs           = "jobs"
	scopeOverlayAsk     = "overlay.ask"
	scopeOverlayPalette = "overlay.palette"
	scopeOverlayForm    = "overlay.form"
)

// protectedIntents are the intents that answer a permission ask. They resolve
// only inside the ask overlay, for the ask it shows: a plugin's binding, a
// palette entry or a stray key can never approve a call.
var protectedIntents = map[string]bool{
	"ask.allow": true,
	"ask.deny":  true,
}

// isProtected reports whether an intent answers a permission ask.
func isProtected(intent string) bool { return protectedIntents[intent] }

// binding is one keymap entry: a key, the scope it applies in, and the actions
// it tries in order.
type binding struct {
	// Scope is the focus scope the entry applies in.
	Scope string
	// Key is the key the entry names, e.g. "enter" or "ctrl+j".
	Key string
	// Do are the intents and local actions, the first available one winning.
	Do []string
}

// keymap is the keys a client resolves.
//
// The base keymap is data (client/base), so every client binds the same keys;
// a host may send its own with a view, and the last one a client holds is the
// one it resolves.
type keymap struct {
	bindings []binding
}

// keymapDocument is the shape client/base embeds.
type keymapDocument struct {
	Version  int `json:"version"`
	Bindings []struct {
		Scope string   `json:"scope"`
		Key   string   `json:"key"`
		Do    []string `json:"do"`
	} `json:"bindings"`
}

// loadKeymap reads a keymap document.
func loadKeymap(raw []byte) (keymap, error) {
	var document keymapDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		return keymap{}, fmt.Errorf("tui: reading the keymap: %w", err)
	}
	out := keymap{bindings: make([]binding, 0, len(document.Bindings))}
	for _, entry := range document.Bindings {
		out.bindings = append(out.bindings, binding{Scope: entry.Scope, Key: entry.Key, Do: entry.Do})
	}
	return out, nil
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
	out := keymap{bindings: make([]binding, 0, len(sent))}
	for _, entry := range sent {
		out.bindings = append(out.bindings, binding{Scope: entry.Scope, Key: entry.Key, Do: entry.Do})
	}
	return out
}

// actions returns the actions a key tries in a scope, the scope's entries
// first and the global ones after them: a key the focus binds means what the
// focus says, and the global binding is what remains.
func (k keymap) actions(scope, key string) []string {
	var out []string
	for _, entry := range k.bindings {
		if entry.Scope == scope && entry.Key == key {
			out = append(out, entry.Do...)
		}
	}
	for _, entry := range k.bindings {
		if entry.Scope == scopeGlobal && entry.Key == key {
			out = append(out, entry.Do...)
		}
	}
	return out
}

// keyName is the name a keymap entry uses for a key press.
//
// The base keymap names keys the way a person says them — "enter", "esc",
// "ctrl+j", "G" — so the mapping is explicit rather than a serialization of
// the terminal's own encoding.
func keyName(msg tea.KeyPressMsg) string {
	key := tea.Key(msg)
	switch key.Code {
	case tea.KeyEnter:
		return "enter"
	case tea.KeyEscape:
		return "esc"
	case tea.KeyTab:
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
