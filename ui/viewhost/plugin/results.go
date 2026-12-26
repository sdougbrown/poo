package plugin

import (
	"errors"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
	"go.starlark.net/starlark"
)

// SlashResult holds one command's frozen answer, not its stderr or failure envelope.
type SlashResult struct {
	name  string
	value starlark.Value
}

// NewSlashResult decodes off the view owner, before the render budget starts.
func NewSlashResult(name, text string, err error) SlashResult {
	var value starlark.Value
	if err == nil && len(text) <= 256<<10 {
		value, err = decodeJSON(nil, []byte(text))
	}
	if err != nil || value == nil {
		return SlashResult{name: name}
	}
	value.Freeze()
	return SlashResult{name: name, value: value}
}

// RenderSlash runs on the view owner with the same restrictions as a slot.
func (s *Session) RenderSlash(id string, view View, results []SlashResult) (string, *protocol.Error) {
	inst, decl, ok := s.intent(id)
	if !ok || decl.slash == nil || decl.slash.render == nil || inst.fault != nil {
		return "", protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "%s: renderer unavailable", id)
	}
	dict := starlark.NewDict(len(results))
	for _, result := range results {
		value := result.value
		if value == nil {
			value = starlark.None
		}
		dict.SetKey(starlark.String(result.name), record(starlark.StringDict{"ok": starlark.Bool(result.value != nil), "value": value}))
	}
	dict.Freeze()
	out, err := s.call(inst, phaseRender, decl.slash.render, s.uiState(view).value(s), dict)
	if err == nil {
		if text, ok := starlark.AsString(out); ok && len(text) <= 64<<10 {
			return sanitize.Text(text), nil
		}
		err = errors.New("slash render must return a string of at most 64 KiB")
	}
	s.fault(inst, err)
	return "", protocol.Errorf(protocol.CodeServerError, protocol.DataIntentUnavailable, "%s: render failed: %s", id, sanitize.Line(err.Error()))
}
