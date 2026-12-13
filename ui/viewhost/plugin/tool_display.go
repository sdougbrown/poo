package plugin

import (
	"fmt"
	"strings"

	"go.starlark.net/starlark"

	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

func toolDisplayBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	_, p, err := declaring(thread, b)
	if err != nil {
		return nil, err
	}
	var name, marker string
	var fields *starlark.List
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "fields", &fields, "marker?", &marker); err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("tool_display takes a nonempty tool name")
	}
	display := protocol.ToolDisplay{Fields: []protocol.ToolField{}, Marker: sanitize.Line(marker)}
	seen := map[string]bool{}
	for i := 0; i < fields.Len(); i++ {
		dict, ok := fields.Index(i).(*starlark.Dict)
		if !ok {
			return nil, fmt.Errorf("tool_display field %d takes a dictionary", i)
		}
		field := protocol.ToolField{}
		for _, item := range dict.Items() {
			key, ok := starlark.AsString(item[0])
			if !ok {
				return nil, fmt.Errorf("tool_display field %d keys are strings", i)
			}
			value, ok := starlark.AsString(item[1])
			if !ok {
				return nil, fmt.Errorf("tool_display field %d %s takes a string", i, key)
			}
			switch key {
			case "name":
				field.Name = value
			case "label":
				field.Label = sanitize.Line(value)
			case "role":
				field.Role = value
			default:
				return nil, fmt.Errorf("tool_display field %d has unknown key %q", i, key)
			}
		}
		if strings.TrimSpace(field.Name) == "" {
			return nil, fmt.Errorf("tool_display field %d takes a nonempty name", i)
		}
		switch field.Role {
		case "summary", "label", "code", "prompt":
		default:
			return nil, fmt.Errorf("tool_display field %q role is summary, label, code or prompt", field.Name)
		}
		if seen[field.Name] {
			return nil, fmt.Errorf("tool_display field %q is declared twice", field.Name)
		}
		seen[field.Name] = true
		display.Fields = append(display.Fields, field)
	}
	p.setToolDisplay(name, display)
	return starlark.None, nil
}

func (p *plugin) setToolDisplay(name string, display protocol.ToolDisplay) {
	if p.toolDisplays == nil {
		p.toolDisplays = map[string]protocol.ToolDisplay{}
	}
	p.toolDisplays[name] = display
}
