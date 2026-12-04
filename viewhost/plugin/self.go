package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	jsonmod "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
)

// self is a plugin's own state as one call sees it: the keys plugin(state =
// {...}) declared, read-only in a render.
//
// The values are JSON-shaped, copied and frozen, so a render cannot change
// self through a value it read.
type self struct {
	instance *instance
}

func (s *self) String() string        { return "self(" + s.instance.plugin.name + ")" }
func (s *self) Type() string          { return "self" }
func (s *self) Freeze()               {}
func (s *self) Truth() starlark.Bool  { return starlark.True }
func (s *self) Hash() (uint32, error) { return 0, errors.New("unhashable: self") }

// Attr reads a declared key.
func (s *self) Attr(name string) (starlark.Value, error) {
	value, ok := s.instance.self[name]
	if !ok {
		return nil, starlark.NoSuchAttrError(fmt.Sprintf("self has no key %q: plugin(state = ...) declares the keys", name))
	}
	return value, nil
}

// SetField refuses every write: nothing a render does changes self.
func (s *self) SetField(name string, value starlark.Value) error {
	return fmt.Errorf("self is read-only in a render: it cannot set %s", name)
}

// AttrNames are the declared keys.
func (s *self) AttrNames() []string {
	names := make([]string, 0, len(s.instance.self))
	for name := range s.instance.self {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// encodeJSON encodes a JSON-shaped value. Anything else — a function, a
// segment, a dict with a key that is not a string — is refused.
func encodeJSON(thread *starlark.Thread, value starlark.Value) (json.RawMessage, error) {
	if thread == nil {
		thread = &starlark.Thread{}
	}
	out, err := starlark.Call(thread, jsonmod.Module.Members["encode"], starlark.Tuple{value}, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out.(starlark.String)), nil
}

// decodeJSON decodes JSON into the values a plugin reads: objects as dicts,
// arrays as lists, and numbers as ints when they are whole.
func decodeJSON(thread *starlark.Thread, raw []byte) (starlark.Value, error) {
	if thread == nil {
		thread = &starlark.Thread{}
	}
	return starlark.Call(thread, jsonmod.Module.Members["decode"], starlark.Tuple{starlark.String(raw)}, nil)
}

// copyJSON copies a JSON-shaped value through its encoding, which refuses what
// JSON cannot hold, and freezes the copy.
func copyJSON(thread *starlark.Thread, value starlark.Value) (starlark.Value, error) {
	raw, err := encodeJSON(thread, value)
	if err != nil {
		return nil, err
	}
	copied, err := decodeJSON(thread, raw)
	if err != nil {
		return nil, err
	}
	copied.Freeze()
	return copied, nil
}
