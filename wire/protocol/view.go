package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The view surface: the opt-in methods a client calls to render a host's
// chrome, intents, keymap, palette and forms for one session.
//
// A view is scoped to one session on one connection. Every view/open starts a
// new generation, and the updates the server pushes name the generation and a
// revision, so a client keeps the newest and drops the rest.

// ViewVersion is the version of the view surface this build speaks.
const ViewVersion = 1

// The slot names the view surface's v1 declares. A client that renders
// others ignores the names it does not know; a host renders only these.
const (
	SlotHeader       = "header"
	SlotFooterLeft   = "footer.left"
	SlotFooterRight  = "footer.right"
	SlotWidgetsAbove = "widgets.above_editor"
	SlotPanel        = "panel"
)

// DeclaredSlots is the slot vocabulary in the order a capability lists it.
// The client's declared-slots capability and anything that validates a slot
// name read this one declaration, so the three can never drift apart.
var DeclaredSlots = []string{SlotHeader, SlotFooterLeft, SlotFooterRight, SlotWidgetsAbove, SlotPanel}

// ViewCapability is what a client declares to ask for the view surface.
//
// The server negotiates it only alongside live_state: a client that declares
// view without live_state is announced no view, and its view/* calls answer
// view_not_negotiated.
type ViewCapability struct {
	// Version is the view surface version the client speaks.
	Version int `json:"version"`
	// Slots are the slots the client renders for the fixed layout. A host
	// may render others; the client ignores them for the fixed layout. A
	// client that supports live panels follows Panel.Slot separately. The
	// server does not yet surface this list to the host, so a host that
	// needs it must negotiate it out of band.
	Slots []string `json:"slots,omitempty"`
}

// ViewServerCapability is what the server announces when it negotiated the
// view surface.
type ViewServerCapability struct {
	// Version is the view surface version the server speaks.
	Version int `json:"version"`
}

// ViewOpenParams are the params of view/open.
type ViewOpenParams struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
	// Width is the client's width in cells.
	Width int `json:"width"`
	// Height is the client's height in cells.
	Height int `json:"height"`
}

// ViewResizeParams are the params of view/resize.
type ViewResizeParams struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
	// Width is the client's width in cells.
	Width int `json:"width"`
	// Height is the client's height in cells.
	Height int `json:"height"`
}

// ViewResizeResult is the result of view/resize.
type ViewResizeResult struct {
	// Rev is the view's revision once the resize applies.
	Rev int64 `json:"rev"`
}

// ViewIntentParams are the params of view/intent.
type ViewIntentParams struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
	// Intent names the intent, e.g. "prompt.submit".
	Intent string `json:"intent"`
	// Args are the intent's own arguments. The host decodes them strictly
	// against the intent and refuses extra fields with view_args_invalid.
	Args json.RawMessage `json:"args,omitempty"`
}

// ViewCloseParams are the params of view/close.
type ViewCloseParams struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
}

// ViewSnapshot is the result of view/open: everything the view holds.
//
// Every collection is present, empty or not, so a client replaces what it
// holds with exactly what the snapshot says.
type ViewSnapshot struct {
	// View is the generation the open started.
	View int64 `json:"view"`
	// Rev is the view's revision within the generation.
	Rev int64 `json:"rev"`
	// Theme maps token names to colors.
	Theme Theme `json:"theme"`
	// Keymap binds keys to intents and local actions.
	Keymap []KeyBinding `json:"keymap"`
	// Palette lists the commands the client offers.
	Palette []PaletteEntry `json:"palette"`
	// Intents describe the intents the view can route, by id.
	Intents map[string]IntentInfo `json:"intents"`
	// Availability says which intents can run now, by id.
	Availability map[string]Availability `json:"availability"`
	// Slots are the rendered chrome, by slot name.
	Slots map[string]Slot `json:"slots"`
	// State is the client state the view rendered from. It carries the
	// live-state rev, so a client can tell a render is current.
	State json.RawMessage `json:"state"`
	// Diagnostics are the host's and the plugins' failures.
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// MarshalJSON writes the snapshot with every collection present.
//
// A nil collection is written empty rather than null, so a client in any
// language can iterate what the snapshot says without a nil check.
func (s ViewSnapshot) MarshalJSON() ([]byte, error) {
	type plain ViewSnapshot
	out := plain(s)
	if out.Theme.Tokens == nil {
		out.Theme.Tokens = map[string]ThemeToken{}
	}
	if out.Keymap == nil {
		out.Keymap = []KeyBinding{}
	}
	if out.Palette == nil {
		out.Palette = []PaletteEntry{}
	}
	if out.Intents == nil {
		out.Intents = map[string]IntentInfo{}
	}
	if out.Availability == nil {
		out.Availability = map[string]Availability{}
	}
	if out.Slots == nil {
		out.Slots = map[string]Slot{}
	}
	if out.State == nil {
		out.State = json.RawMessage("{}")
	}
	if out.Diagnostics == nil {
		out.Diagnostics = []Diagnostic{}
	}
	return json.Marshal(out)
}

// ViewUpdate is the params of the view/update notification.
//
// A full update replaces everything the client holds for the view. A partial
// one patches it: slots and availability entries replace by key, removed
// slots are now empty, and every other collection replaces wholesale when it
// is present. Presence is the nil test: a nil collection is absent and leaves
// what the client holds alone, and a non-nil empty one is sent and clears it.
type ViewUpdate struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
	// View is the generation the update belongs to. Generations rise per
	// session on a connection, and an older one's updates are discarded.
	View int64 `json:"view"`
	// Rev is the update's revision within the generation. A client applies
	// an update only when its rev is greater than the last one applied.
	Rev int64 `json:"rev"`
	// Full says the update is a complete snapshot.
	Full bool `json:"full"`
	// Slots are the slots that changed, by slot name.
	Slots map[string]Slot `json:"slots,omitzero"`
	// RemovedSlots are the slots that are now empty.
	RemovedSlots []string `json:"removed_slots,omitzero"`
	// Availability are the intents whose availability changed, by id.
	Availability map[string]Availability `json:"availability,omitzero"`
	// Intents replace the intents the client holds, when present.
	Intents map[string]IntentInfo `json:"intents,omitzero"`
	// Theme replaces the theme the client holds, when present.
	Theme *Theme `json:"theme,omitzero"`
	// Keymap replaces the keymap the client holds, when present.
	Keymap []KeyBinding `json:"keymap,omitzero"`
	// Palette replaces the palette the client holds, when present.
	Palette []PaletteEntry `json:"palette,omitzero"`
	// State replaces the client state the view rendered from, when present.
	State json.RawMessage `json:"state,omitzero"`
	// Diagnostics replace the diagnostics the client holds, when present.
	Diagnostics []Diagnostic `json:"diagnostics,omitzero"`
}

// NewerThan says whether u is a newer view than the generation and revision
// given: a higher generation, or the same generation with a revision the
// given one does not already cover. The client's acceptance gate and
// Coalesce both answer with it, so the ordering rule lives in one place.
func (u ViewUpdate) NewerThan(view, rev int64) bool {
	return u.View > view || (u.View == view && u.Rev > rev)
}

// Coalesce folds next onto u, an update not yet applied, and returns the one
// update a reader that skips u ends up holding the same state from.
//
// It reports false, and returns u unchanged, when next is not newer: from an
// older generation, or a revision u already covers. A full update or a newer
// generation replaces u outright; a partial patches it. The result shares no
// map or slice with u, so the caller may keep both.
func (u ViewUpdate) Coalesce(next ViewUpdate) (ViewUpdate, bool) {
	if !next.NewerThan(u.View, u.Rev) {
		return u, false
	}
	if next.Full || next.View > u.View {
		return next, true
	}
	out := u
	out.Rev = next.Rev
	out.Slots = maps.Clone(u.Slots)
	out.RemovedSlots = slices.Clone(u.RemovedSlots)
	out.Availability = maps.Clone(u.Availability)
	for _, name := range next.RemovedSlots {
		delete(out.Slots, name)
		// A full update lists every slot it holds, so a removal is only
		// carried by a partial.
		if !out.Full && !slices.Contains(out.RemovedSlots, name) {
			out.RemovedSlots = append(out.RemovedSlots, name)
		}
	}
	for name, slot := range next.Slots {
		if out.Slots == nil {
			out.Slots = map[string]Slot{}
		}
		out.Slots[name] = slot
		out.RemovedSlots = slices.DeleteFunc(out.RemovedSlots, func(removed string) bool { return removed == name })
	}
	for id, availability := range next.Availability {
		if out.Availability == nil {
			out.Availability = map[string]Availability{}
		}
		out.Availability[id] = availability
	}
	if next.Intents != nil {
		out.Intents = next.Intents
	}
	if next.Theme != nil {
		out.Theme = next.Theme
	}
	if next.Keymap != nil {
		out.Keymap = next.Keymap
	}
	if next.Palette != nil {
		out.Palette = next.Palette
	}
	if next.State != nil {
		out.State = next.State
	}
	if next.Diagnostics != nil {
		out.Diagnostics = next.Diagnostics
	}
	return out, true
}

// Slot is one region of chrome: lines of segments.
type Slot struct {
	// Lines are the slot's lines, top to bottom.
	Lines []Line `json:"lines"`
}

// Line is one line of a slot.
type Line struct {
	// Style is "plain" or "powerline": a powerline line draws transitions
	// from adjacent segments' backgrounds.
	Style string `json:"style,omitempty"`
	// Align is "left" or "right".
	Align string `json:"align,omitempty"`
	// Segments are the line's segments, in order.
	Segments []Segment `json:"segments"`
}

// Segment is one run of styled text.
//
// The text is untrusted: every client sanitizes it at its own output boundary.
type Segment struct {
	// Text is plain text.
	Text string `json:"text"`
	// Fg is the foreground color.
	Fg Color `json:"fg,omitzero"`
	// Bg is the background color.
	Bg Color `json:"bg,omitzero"`
	// Bold, Italic, Dim and Underline are text attributes.
	Bold      bool `json:"bold,omitempty"`
	Italic    bool `json:"italic,omitempty"`
	Dim       bool `json:"dim,omitempty"`
	Underline bool `json:"underline,omitempty"`
	// Priority orders what a client drops to fit: higher survives longer.
	Priority int `json:"priority,omitempty"`
	// DropBelow is the slot width under which the client drops the segment.
	DropBelow int `json:"drop_below,omitempty"`
	// MaxWidth is the width the client truncates the text to, with "…".
	MaxWidth int `json:"max_width,omitempty"`
	// Intent is the intent activating the segment sends.
	Intent string `json:"intent,omitempty"`
	// Args are the intent's arguments.
	Args json.RawMessage `json:"args,omitempty"`
}

// Color is a segment's foreground or background: a theme token, a 0–255
// palette index, or an RGB value written "#rrggbb".
//
// The zero Color is unset. The constructors are the only way to set one, so a
// Color always encodes to one of the three forms.
type Color struct {
	// kind says which form the color takes.
	kind colorKind
	// token is the theme token name, or the "#rrggbb" value.
	token string
	// index is the palette index.
	index uint8
}

// colorKind says which form a Color takes.
type colorKind uint8

const (
	colorUnset colorKind = iota
	colorToken
	colorIndex
	colorRGB
)

// ColorToken returns the color a theme token names.
func ColorToken(name string) Color {
	return Color{kind: colorToken, token: name}
}

// ColorIndex returns a 256-color palette index.
func ColorIndex(index uint8) Color {
	return Color{kind: colorIndex, index: index}
}

// ColorRGB returns an RGB color from its "#rrggbb" form.
func ColorRGB(hex string) (Color, error) {
	if !isRGB(hex) {
		return Color{}, fmt.Errorf("protocol: %q is not a #rrggbb color", hex)
	}
	return Color{kind: colorRGB, token: hex}, nil
}

// Token returns the theme token the color names.
func (c Color) Token() (string, bool) { return c.token, c.kind == colorToken }

// Index returns the palette index the color names.
func (c Color) Index() (uint8, bool) { return c.index, c.kind == colorIndex }

// RGB returns the "#rrggbb" form of an RGB color.
func (c Color) RGB() (string, bool) { return c.token, c.kind == colorRGB }

// IsZero reports that the color is unset.
func (c Color) IsZero() bool { return c.kind == colorUnset }

// MarshalJSON writes a token or an RGB value as a string, and an index as a
// number.
func (c Color) MarshalJSON() ([]byte, error) {
	switch c.kind {
	case colorIndex:
		return json.Marshal(c.index)
	case colorToken, colorRGB:
		return json.Marshal(c.token)
	}
	return []byte("null"), nil
}

// UnmarshalJSON reads the three forms and refuses anything else: an index
// outside 0–255, a "#" value that is not #rrggbb, or an empty token.
func (c *Color) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		switch {
		case strings.HasPrefix(text, "#"):
			rgb, err := ColorRGB(text)
			if err != nil {
				return err
			}
			*c = rgb
		case text == "":
			return errors.New("protocol: a color token is empty")
		default:
			*c = ColorToken(text)
		}
		return nil
	}
	var index int
	if err := json.Unmarshal(raw, &index); err != nil || index < 0 || index > 255 {
		return fmt.Errorf("protocol: %s is not a color token, a 0–255 index or #rrggbb", raw)
	}
	*c = ColorIndex(uint8(index))
	return nil
}

// isRGB reports that text is "#" and six hex digits.
func isRGB(text string) bool {
	if len(text) != 7 || text[0] != '#' {
		return false
	}
	for _, r := range text[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

// Theme holds colors and static presentation declarations.
type Theme struct {
	// Tokens are the theme's tokens, by name.
	Tokens map[string]ThemeToken `json:"tokens"`
	// ToolDisplays override tool presentation by exact tool name.
	ToolDisplays map[string]ToolDisplay `json:"tool_displays,omitempty"`
	// FeedMarker overrides the feed wake prefix. Nil uses the client
	// default; an empty string hides the prefix.
	FeedMarker *string `json:"feed_marker,omitempty"`
}

// ToolDisplay declares how a client presents a tool's input fields.
// It contains no tool arguments or executable plugin code.
type ToolDisplay struct {
	Fields []ToolField `json:"fields"`
	Marker string      `json:"marker,omitempty"`
}

// ToolField names an input field and its presentation role:
// summary, label, code or prompt.
type ToolField struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Role  string `json:"role"`
}

// ThemeToken is one theme color in both forms a terminal can take: a client
// renders RGB on a truecolor terminal and the index otherwise.
type ThemeToken struct {
	// Index is the 256-color palette index.
	Index *uint8 `json:"index,omitempty"`
	// RGB is the "#rrggbb" value.
	RGB string `json:"rgb,omitempty"`
}

// KeyBinding maps a key, within a focus scope, to an ordered list of intents
// and local actions: the first available one runs.
type KeyBinding struct {
	// Scope is the focus scope, e.g. "editor" or "overlay.ask".
	Scope string `json:"scope"`
	// Key is the key, e.g. "enter" or "ctrl+c".
	Key string `json:"key"`
	// Do are the intents and local actions, in order of preference.
	Do []string `json:"do"`
}

// PaletteEntry is one command the client's palette lists.
type PaletteEntry struct {
	// ID identifies the entry.
	ID string `json:"id"`
	// Title is what the palette shows.
	Title string `json:"title"`
	// Intent is the intent the entry sends.
	Intent string `json:"intent"`
	// Args are the intent's arguments.
	Args json.RawMessage `json:"args,omitempty"`
	// Group is the palette section the entry sits in.
	Group string `json:"group,omitempty"`
	// Slash is the slash name the entry answers to, when it is a slash
	// command: "/rename". The text after the name is the entry's one
	// argument, bound to Arg.
	Slash string `json:"slash,omitempty"`
	// Arg is the name of the argument the typed text binds to, when Slash
	// is set and the command takes one.
	Arg string `json:"arg,omitempty"`
}

// IntentInfo describes one intent the view can route.
type IntentInfo struct {
	// Title is what a client shows for the intent.
	Title string `json:"title,omitempty"`
	// Args is the JSON schema of the intent's arguments, absent for an
	// intent that takes none.
	Args json.RawMessage `json:"args,omitempty"`
	// Panel says the intent opens a named live panel, whose lines the
	// client draws from the slot the intent names. A slash command's
	// snapshot carries its own lines and is never marked.
	Panel bool `json:"panel,omitempty"`
}

// CommandResult is the invoking client's presentation of a plugin intent.
type CommandResult struct {
	// Notice is the command's output, ready to show.
	Notice string `json:"notice"`
	Panel  *Panel `json:"panel,omitempty"`
}

// Panel follows a named live slot or carries one snapshot in Lines.
type Panel struct {
	Title string `json:"title"`
	Slot  string `json:"slot,omitempty"`
	Lines []Line `json:"lines,omitempty"`
}

// Availability says whether an intent can run now.
type Availability struct {
	// Enabled says the intent can run.
	Enabled bool `json:"enabled"`
	// Reason says why it cannot, when it cannot.
	Reason string `json:"reason,omitempty"`
}

// Diagnostic is one failure the host or a plugin reports. A failure never
// fails a request: it is reported here, and the failing plugin's slots stay
// empty.
type Diagnostic struct {
	// Source names what failed: a plugin file or the host.
	Source string `json:"source"`
	// Line is the source line, when the failure has one.
	Line int `json:"line,omitempty"`
	// Message says what happened.
	Message string `json:"message"`
}

// FormParams are the params of view/form.
type FormParams struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
	// Form names the form, e.g. "session".
	Form string `json:"form"`
}

// FormSnapshot is the result of view/form: what a client needs to render and
// validate the form locally.
type FormSnapshot struct {
	// Form names the form.
	Form string `json:"form"`
	// Schema is the form's umpire schema, or absent for a form the client
	// does not evaluate locally: a read-only display form has nothing to
	// submit, so it carries no rules.
	Schema json.RawMessage `json:"schema,omitempty"`
	// Values are the form's current values, by field.
	Values map[string]any `json:"values"`
	// Fields are the form's fields, in render order.
	Fields []FormField `json:"fields"`
	// Conditions are the condition values that do not depend on a draft
	// field.
	Conditions map[string]any `json:"conditions"`
	// Derived are the conditions that depend on a draft field, by name.
	Derived map[string]DerivedCondition `json:"derived"`
}

// FormField is one field's UI metadata.
type FormField struct {
	// Name is the field's key in the schema and in the values.
	Name string `json:"name"`
	// Label is what the form shows.
	Label string `json:"label"`
	// Kind is "text", "number", "bool", "select" or "list".
	Kind string `json:"kind"`
	// Options are a select field's choices.
	Options []string `json:"options,omitempty"`
	// Masked says the client hides the value.
	Masked bool `json:"masked,omitempty"`
}

// DerivedCondition is a condition whose value follows a draft field, as a
// lookup table the client applies on every edit.
type DerivedCondition struct {
	// From names the draft field the condition follows.
	From string `json:"from"`
	// Table maps each value of the field to the condition's value.
	Table map[string]any `json:"table"`
}

// FormSubmitParams are the params of view/form_submit.
type FormSubmitParams struct {
	// SessionID identifies the session the view renders.
	SessionID string `json:"session_id"`
	// Form names the form.
	Form string `json:"form"`
	// Values are the submitted values, by field.
	Values map[string]any `json:"values"`
}
