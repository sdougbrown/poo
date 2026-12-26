package plugin

import (
	"errors"
	"fmt"

	"github.com/charmbracelet/x/ansi"
	jsonmod "go.starlark.net/lib/json"
	"go.starlark.net/starlark"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// builtins are what every plugin file is given: the view surface's builtins
// and the json module, and nothing that reaches past the plugin. Each reads
// the call it runs in from its thread, so one frozen set serves every load,
// render and handler.
var builtins = starlark.StringDict{
	"plugin":       starlark.NewBuiltin("plugin", pluginBuiltin),
	"slot":         starlark.NewBuiltin("slot", slotBuiltin),
	"panel":        starlark.NewBuiltin("panel", panelBuiltin),
	"every":        starlark.NewBuiltin("every", everyBuiltin),
	"intent":       starlark.NewBuiltin("intent", intentBuiltin),
	"bind":         starlark.NewBuiltin("bind", bindBuiltin),
	"command":      starlark.NewBuiltin("command", commandBuiltin),
	"slash":        starlark.NewBuiltin("slash", slashBuiltin),
	"theme":        starlark.NewBuiltin("theme", themeBuiltin),
	"rename":       starlark.NewBuiltin("rename", renameBuiltin),
	"tool_display": starlark.NewBuiltin("tool_display", toolDisplayBuiltin),
	"publish":      starlark.NewBuiltin("publish", publishBuiltin),
	"seg":          starlark.NewBuiltin("seg", segBuiltin),
	"line":         starlark.NewBuiltin("line", lineBuiltin),
	"trunc":        starlark.NewBuiltin("trunc", truncBuiltin),
	"tokens":       starlark.NewBuiltin("tokens", tokensBuiltin),
	"pct":          starlark.NewBuiltin("pct", pctBuiltin),
	"json":         jsonmod.Module,
}

// segment is a segment a plugin built: its text already sanitized and its
// intent already checked.
type segment struct{ seg protocol.Segment }

func (s *segment) String() string        { return fmt.Sprintf("seg(%q)", s.seg.Text) }
func (s *segment) Type() string          { return "segment" }
func (s *segment) Freeze()               {}
func (s *segment) Truth() starlark.Bool  { return starlark.True }
func (s *segment) Hash() (uint32, error) { return 0, errors.New("unhashable: segment") }

// line is a line of segments a plugin built.
type line struct{ line protocol.Line }

func (l *line) String() string        { return fmt.Sprintf("line(%d segments)", len(l.line.Segments)) }
func (l *line) Type() string          { return "line" }
func (l *line) Freeze()               {}
func (l *line) Truth() starlark.Bool  { return starlark.True }
func (l *line) Hash() (uint32, error) { return 0, errors.New("unhashable: line") }

// segBuiltin builds a segment: seg(text, fg = ?, bg = ?, bold = ?, ...).
//
// The text loses its escape sequences and its controls here, through the one
// filter every surface draws untrusted text with, so nothing a plugin writes
// reaches a terminal as anything but text. A segment's intent passes the
// check a binding's does: it cannot name a protected intent, or one neither
// the base table nor a plugin declares.
func segBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		text                         string
		fg, bg, value                starlark.Value = starlark.None, starlark.None, starlark.None
		bold, italic, dim, underline bool
		priority, dropBelow, maxW    int
		intent                       string
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs,
		"text", &text, "fg?", &fg, "bg?", &bg,
		"bold?", &bold, "italic?", &italic, "dim?", &dim, "underline?", &underline,
		"priority?", &priority, "drop_below?", &dropBelow, "max_width?", &maxW,
		"intent?", &intent, "args?", &value); err != nil {
		return nil, err
	}
	s := protocol.Segment{
		Text: sanitize.Line(text),
		Bold: bold, Italic: italic, Dim: dim, Underline: underline,
		Priority: priority, DropBelow: dropBelow, MaxWidth: maxW,
	}
	var err error
	if s.Fg, err = optionalColor(fg); err != nil {
		return nil, fmt.Errorf("seg fg: %w", err)
	}
	if s.Bg, err = optionalColor(bg); err != nil {
		return nil, fmt.Errorf("seg bg: %w", err)
	}
	if intent != "" {
		c := callOf(thread)
		var own *plugin
		if c.loader != nil {
			own = c.loader.plugin
		}
		if err := c.set.checkIntent(intent, own); err != nil {
			return nil, err
		}
		s.Intent = intent
		if value != starlark.None {
			if s.Args, err = encodeJSON(thread, value); err != nil {
				return nil, fmt.Errorf("seg args: %w", err)
			}
		}
	}
	return &segment{seg: s}, nil
}

// lineBuiltin builds a line: line([segments], style = "plain", align = "left").
func lineBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		segs         starlark.Iterable
		style, align = "plain", "left"
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "segments", &segs, "style?", &style, "align?", &align); err != nil {
		return nil, err
	}
	if style != "plain" && style != "powerline" {
		return nil, fmt.Errorf("line style %q is plain or powerline", style)
	}
	if align != "left" && align != "right" {
		return nil, fmt.Errorf("line align %q is left or right", align)
	}
	l := protocol.Line{Style: style, Align: align, Segments: []protocol.Segment{}}
	iter := segs.Iterate()
	defer iter.Done()
	var v starlark.Value
	for iter.Next(&v) {
		s, ok := v.(*segment)
		if !ok {
			return nil, fmt.Errorf("line takes segments, not %s", v.Type())
		}
		l.Segments = append(l.Segments, s.seg)
	}
	return &line{line: l}, nil
}

// truncBuiltin cuts text to a width with "…": trunc(s, n).
func truncBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		s string
		n int
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "s", &s, "n", &n); err != nil {
		return nil, err
	}
	return starlark.String(ansi.Truncate(s, n, "…")), nil
}

// tokensBuiltin writes a token count the way the built-in chrome does:
// tokens(1234) is "1.2k".
func tokensBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var n int
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "n", &n); err != nil {
		return nil, err
	}
	return starlark.String(client.Tokens(n)), nil
}

// pctBuiltin writes a share from 0 to 1 as a percentage: pct(0.81, 1) is
// "81.0%".
func pctBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		x      starlark.Value
		digits int
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "x", &x, "digits?", &digits); err != nil {
		return nil, err
	}
	f, ok := starlark.AsFloat(x)
	if !ok {
		return nil, fmt.Errorf("pct takes a number, not %s", x.Type())
	}
	if digits < 0 || digits > 6 {
		return nil, fmt.Errorf("pct takes 0 to 6 digits, not %d", digits)
	}
	return starlark.String(fmt.Sprintf("%.*f%%", digits, 100*f)), nil
}

// publishBuiltin publishes a value other plugins read as
// ui.pub["<plugin>.<key>"]: publish(key, value), in a handler.
func publishBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var (
		key   string
		value starlark.Value
	)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "key", &key, "value", &value); err != nil {
		return nil, err
	}
	c := callOf(thread)
	if c == nil || c.phase != phaseHandler {
		return nil, errors.New("publish runs in a timer or an intent handler")
	}
	if key == "" {
		return nil, errors.New("publish takes a key")
	}
	copied, err := copyJSON(thread, value)
	if err != nil {
		return nil, fmt.Errorf("publish %q: %w", key, err)
	}
	full := c.instance.plugin.name + "." + key
	if !c.session.mayPublish(c.instance.plugin.name, key) {
		return nil, fmt.Errorf("publish %q: the plugin holds its quota of %d published keys", key, publishQuota)
	}
	c.session.store(c.session.published, full, copied)
	return starlark.None, nil
}

// optionalColor reads a color a plugin may leave out.
func optionalColor(v starlark.Value) (protocol.Color, error) {
	if v == starlark.None {
		return protocol.Color{}, nil
	}
	return colorOf(v)
}

// colorOf reads a color: a theme token's name, "#rrggbb", or a 0–255 index.
func colorOf(v starlark.Value) (protocol.Color, error) {
	if s, ok := starlark.AsString(v); ok {
		if s == "" {
			return protocol.Color{}, errors.New("a color token is empty")
		}
		if s[0] == '#' {
			return protocol.ColorRGB(s)
		}
		return protocol.ColorToken(s), nil
	}
	var index int
	if err := starlark.AsInt(v, &index); err != nil || index < 0 || index > 255 {
		return protocol.Color{}, fmt.Errorf("%s is not a token, a 0–255 index or #rrggbb", v)
	}
	return protocol.ColorIndex(uint8(index)), nil
}

// renameBuiltin names the session: rename(name).
//
// It runs in a handler phase only. A render reads state and changes nothing,
// so a rename in one is refused; a timer or an intent may name the session,
// and a slash command's before-handler is an intent.
//
// The call asks; it does not write. The host applies the name after the
// handler returns, off the view's owner goroutine, so the handler never waits
// on the session's store, and a slash command's name lands only when its
// registered command runs.
func renameBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	c := callOf(thread)
	if c == nil || c.session == nil {
		return nil, errors.New("rename runs inside a plugin")
	}
	if c.phase != phaseHandler {
		return nil, errors.New("rename runs in an intent or a timer, not in a render")
	}
	var name string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name); err != nil {
		return nil, err
	}
	name, err := core.ValidateSessionName(name)
	if err != nil {
		return nil, err
	}
	c.session.renames = append(c.session.renames, Rename{Plugin: c.instance.plugin.name, Name: name})
	return starlark.None, nil
}
