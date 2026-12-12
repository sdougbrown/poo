// Package genschema generates the published JSON Schema of the wire
// protocol from the types in wire/protocol.
//
// The schema is checked in at docs/public/schema/poo-protocol-v1.schema.json
// and regenerated with `go run ./cmd/poo-schema`. The test here
// regenerates it and compares it with the checked-in file, so a
// protocol type that changes without the schema being regenerated
// fails the run.
package genschema

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// SchemaPath is where the published schema is checked in, relative to
// the repository root.
const SchemaPath = "docs/public/schema/poo-protocol-v1.schema.json"

// The dialect and the address the published schema speaks.
const (
	schemaDialect = "https://json-schema.org/draft/2020-12/schema"
	schemaID      = "https://poo.douggo.com/schema/poo-protocol-v1.schema.json"
)

// Generate returns the published schema: pretty-printed, with the keys
// in a stable order, and ending in a newline.
//
// The types are the source of truth. Every method's params and result,
// one schema per event type discriminated on the type, and the message
// envelope all come from the method table and the event registry in
// wire/protocol; nothing here names a shape the package does not hold.
func Generate() ([]byte, error) {
	g := &generator{defs: map[string]any{}}
	if err := g.generate(); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(g.root, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

type generator struct {
	defs map[string]any
	root map[string]any
	// eventRefs are the refs the event schemas are offered by. The
	// Event definition and the event notification's params share them.
	eventRefs []any
}

// generate walks the method table and the event registry into the root
// schema and the definitions.
func (g *generator) generate() error {
	oneOf := []any{}
	methods := map[string]any{}

	events, eventRefs, err := g.eventSchemas()
	if err != nil {
		return err
	}
	g.eventRefs = eventRefs
	g.defs["events"] = events

	for _, name := range sortedMethodNames() {
		shape := protocol.Methods[name]
		params, err := g.paramsSchema(shape, eventRefs)
		if err != nil {
			return fmt.Errorf("genschema: %s: %w", name, err)
		}
		entry := map[string]any{"params": params}
		if !shape.Notification {
			result, err := g.resultSchema(shape)
			if err != nil {
				return fmt.Errorf("genschema: %s: %w", name, err)
			}
			entry["result"] = result
			oneOf = append(oneOf, g.request(name, params))
		} else {
			oneOf = append(oneOf, g.notification(name, params))
		}
		methods[name] = entry
	}

	g.defs["methods"] = methods

	if _, err := g.schema(reflect.TypeOf(protocol.Error{})); err != nil {
		return err
	}
	oneOf = append(oneOf, g.response())

	g.root = map[string]any{
		"$schema":     schemaDialect,
		"$id":         schemaID,
		"title":       "poo wire protocol v" + itoa(protocol.Version),
		"description": "The wire contract of a poo server: JSON-RPC 2.0 over a byte stream, one JSON object per line. The schema is generated from the Go types in wire/protocol, and a line of the wire matches exactly one alternative.",
		"oneOf":       oneOf,
		"$defs":       g.defs,
	}
	return nil
}

// paramsSchema returns the schema of one method's params object. The
// event notification's params are the event schemas, offered by the
// refs the caller built with them.
func (g *generator) paramsSchema(shape protocol.MethodShape, eventRefs []any) (any, error) {
	if _, ok := shape.Params.(protocol.Event); ok {
		return map[string]any{"oneOf": eventRefs}, nil
	}
	if shape.Params == nil {
		return map[string]any{"type": "object", "additionalProperties": false}, nil
	}
	return g.schema(reflect.TypeOf(shape.Params))
}

// resultSchema returns the schema of one method's result.
func (g *generator) resultSchema(shape protocol.MethodShape) (any, error) {
	if shape.Result == nil {
		// The method answers with the empty object.
		return map[string]any{"type": "object", "additionalProperties": false}, nil
	}
	return g.schema(reflect.TypeOf(shape.Result))
}

// request returns the schema of one request on the wire: the
// envelope's constants, the id, and the params the method table names.
// A request's params may be omitted, so they are not required.
func (g *generator) request(method string, params any) map[string]any {
	return object(map[string]any{
		"jsonrpc": map[string]any{"const": "2.0"},
		"id":      map[string]any{},
		"method":  map[string]any{"const": method},
		"params":  params,
	}, []string{"jsonrpc", "id", "method"})
}

// notification returns the schema of one notification the server sends:
// the envelope's constants and the params, with no id and no answer.
func (g *generator) notification(method string, params any) map[string]any {
	return object(map[string]any{
		"jsonrpc": map[string]any{"const": "2.0"},
		"method":  map[string]any{"const": method},
		"params":  params,
	}, []string{"jsonrpc", "method", "params"})
}

// response returns the schema of one response: the envelope's
// constants, the id, and exactly one of a result and an error.
func (g *generator) response() map[string]any {
	schema := object(map[string]any{
		"jsonrpc": map[string]any{"const": "2.0"},
		"id":      map[string]any{},
		"result":  map[string]any{},
		"error":   map[string]any{"$ref": "#/$defs/Error"},
	}, []string{"jsonrpc", "id"})
	schema["anyOf"] = []any{
		map[string]any{"required": []string{"result"}},
		map[string]any{"required": []string{"error"}},
	}
	return schema
}

// eventSchemas returns one flat schema per event type, and the refs
// the event notification's params offer them by.
func (g *generator) eventSchemas() (map[string]any, []any, error) {
	events := map[string]any{}
	var refs []any
	for _, name := range sortedEventNames() {
		schema, err := g.eventSchema(name, protocol.EventPayloads[name])
		if err != nil {
			return nil, nil, fmt.Errorf("genschema: the %s event: %w", name, err)
		}
		events[name] = schema
		refs = append(refs, map[string]any{"$ref": "#/$defs/events/" + name})
	}
	return events, refs, nil
}

// registerStruct walks a struct type into a definition the name holds,
// and returns nothing: the caller reads the definition it registered.
func (g *generator) registerStruct(name string, t reflect.Type) error {
	fields, required, err := g.structFields(t)
	if err != nil {
		return err
	}
	g.defs[name] = object(fields, required)
	return nil
}

// liveStateDefs registers the live state's three forms: the full state
// the struct walks into, and the summary and minimal forms Fit fits the
// state into, named for the unexported types that encode them. The
// state's definition is the one of the three the wire carries.
func (g *generator) liveStateDefs() error {
	if _, ok := g.defs["LiveState"]; ok {
		return nil
	}
	if err := g.registerStruct("LiveStateFull", reflect.TypeOf(protocol.LiveState{})); err != nil {
		return err
	}
	g.defs["LiveStateSummaryModel"] = object(map[string]any{
		"chat":           map[string]any{"type": "string"},
		"reasoning":      map[string]any{"type": "string"},
		"reasoning_mode": map[string]any{"type": "string"},
		"context_limit":  map[string]any{"type": "integer"},
		"input_limit":    map[string]any{"type": "integer"},
		"max_output":     map[string]any{"type": "integer"},
	}, []string{"chat", "context_limit"})
	g.defs["LiveStateSummary"] = object(map[string]any{
		"session":   map[string]any{"$ref": "#/$defs/LiveSession"},
		"admission": map[string]any{"type": "string"},
		"run":       map[string]any{"$ref": "#/$defs/LiveRun", "type": []string{"object", "null"}},
		"model":     map[string]any{"$ref": "#/$defs/LiveStateSummaryModel"},
		"context":   map[string]any{"$ref": "#/$defs/LiveContext"},
		"rev":       map[string]any{"type": "integer"},
		"counts":    map[string]any{"type": []string{"object", "null"}, "additionalProperties": map[string]any{"type": "integer"}},
		"truncated": map[string]any{"type": "boolean"},
	}, []string{"admission", "context", "model", "rev", "session", "truncated"})
	g.defs["LiveStateMinimalSession"] = object(map[string]any{
		"id": map[string]any{"type": "string"},
	}, []string{"id"})
	g.defs["LiveStateMinimal"] = object(map[string]any{
		"session":   map[string]any{"$ref": "#/$defs/LiveStateMinimalSession"},
		"admission": map[string]any{"type": "string"},
		"run":       map[string]any{"$ref": "#/$defs/LiveRun", "type": []string{"object", "null"}},
		"rev":       map[string]any{"type": "integer"},
		"truncated": map[string]any{"type": "boolean"},
	}, []string{"admission", "rev", "session", "truncated"})
	g.defs["LiveState"] = map[string]any{"oneOf": []any{
		map[string]any{"$ref": "#/$defs/LiveStateFull"},
		map[string]any{"$ref": "#/$defs/LiveStateSummary"},
		map[string]any{"$ref": "#/$defs/LiveStateMinimal"},
	}}
	return nil
}

// eventSchema returns the flat schema of one event: the envelope
// fields from the Event struct itself, the type as the discriminator,
// and the payload struct's fields beside them. The struct is the one
// owner of the envelope shape, so an envelope field the contract adds
// reaches the schema without a second hand-copied list.
func (g *generator) eventSchema(name string, payload any) (map[string]any, error) {
	props, required, err := g.structFields(reflect.TypeOf(protocol.Event{}))
	if err != nil {
		return nil, err
	}
	props["type"] = map[string]any{"const": name}
	fields, fieldRequired, err := g.structFields(reflect.TypeOf(payload))
	if err != nil {
		return nil, err
	}
	for field, schema := range fields {
		if _, clash := props[field]; clash {
			return nil, fmt.Errorf("genschema: the %s event's payload names the envelope field %q", name, field)
		}
		props[field] = schema
	}
	required = append(required, fieldRequired...)
	return object(props, required), nil
}

// schema returns the schema of a type. A named struct becomes a
// definition the first time it is walked and a reference afterwards,
// so shared shapes are defined once.
func (g *generator) schema(t reflect.Type) (any, error) {
	switch {
	case t == reflect.TypeOf(json.RawMessage(nil)):
		// A raw JSON value: any JSON is allowed.
		return map[string]any{}, nil
	case t == reflect.TypeOf(protocol.Event{}):
		// The event's wire form is the flat shape: the envelope fields
		// and the payload's own beside them, one schema per type. The
		// struct itself never walks, so the definition holds every
		// event the registry names.
		if _, ok := g.defs["Event"]; !ok {
			g.defs["Event"] = map[string]any{"oneOf": g.eventRefs}
		}
		return map[string]any{"$ref": "#/$defs/Event"}, nil
	case t == reflect.TypeOf(time.Time{}):
		return map[string]any{"type": "string", "format": "date-time"}, nil
	case t == reflect.TypeOf(protocol.Color{}):
		// A color is a theme token or an RGB value written "#rrggbb",
		// or a 0–255 palette index.
		return map[string]any{"oneOf": []any{
			map[string]any{"type": "string"},
			map[string]any{"type": "integer", "minimum": 0, "maximum": 255},
		}}, nil
	}
	if t.Kind() == reflect.Pointer {
		return g.schema(t.Elem())
	}
	switch t.Kind() {
	case reflect.Struct:
		if t.Name() == "" {
			return nil, fmt.Errorf("genschema: %s holds an anonymous struct", t)
		}
		if t == reflect.TypeOf(protocol.LiveState{}) {
			// The state encodes in three forms: the full state, and
			// the two fitted forms Fit measures. The definition is the
			// one of them the state on the wire carries.
			if err := g.liveStateDefs(); err != nil {
				return nil, err
			}
			return map[string]any{"$ref": "#/$defs/LiveState"}, nil
		}
		if _, ok := g.defs[t.Name()]; !ok {
			if err := g.registerStruct(t.Name(), t); err != nil {
				return nil, err
			}
		}
		return map[string]any{"$ref": "#/$defs/" + t.Name()}, nil
	case reflect.Map:
		elem, err := g.schema(t.Elem())
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "object", "additionalProperties": elem}, nil
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{}, nil
		}
		elem, err := g.schema(t.Elem())
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "array", "items": elem}, nil
	case reflect.String:
		return map[string]any{"type": "string"}, nil
	case reflect.Bool:
		return map[string]any{"type": "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}, nil
	case reflect.Interface:
		return map[string]any{}, nil
	}
	return nil, fmt.Errorf("genschema: the type %s is not part of the published schema", t)
}

// structFields returns the properties and the required names a struct
// type's JSON object holds, from its fields' json tags.
//
// A field the tag marks omitempty or omitzero, and a field whose zero
// value encodes as absent or null — a pointer, a slice, a map or an
// interface — is optional; every other field is required.
func (g *generator) structFields(t reflect.Type) (map[string]any, []string, error) {
	props := map[string]any{}
	var required []string
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath != "" {
			// An unexported field is never encoded.
			continue
		}
		parts := strings.Split(field.Tag.Get("json"), ",")
		name := parts[0]
		if name == "-" {
			continue
		}
		optional := false
		if name == "" {
			name = field.Name
			optional = true
		}
		for _, option := range parts[1:] {
			if option == "omitempty" || option == "omitzero" {
				optional = true
			}
		}
		fieldSchema, err := g.schema(field.Type)
		if err != nil {
			return nil, nil, err
		}
		// A nil pointer, slice or map encodes as JSON null whenever
		// the key is present, so the schema takes the null beside the
		// shape.
		if isAbsentWhenZero(field.Type) {
			fieldSchema = nullable(fieldSchema)
		}
		props[name] = fieldSchema
		if !optional && !isAbsentWhenZero(field.Type) {
			required = append(required, name)
		}
	}
	sort.Strings(required)
	return props, required, nil
}

// nullable widens a schema to also accept null, for a value whose Go
// zero value encodes as null.
func nullable(schema any) any {
	object, ok := schema.(map[string]any)
	if !ok {
		return schema
	}
	if ref, ok := object["$ref"]; ok {
		// A reference stands for a struct, so the null beside it is an
		// object's.
		return map[string]any{"$ref": ref, "type": []string{"object", "null"}}
	}
	switch value := object["type"].(type) {
	case string:
		out := make(map[string]any, len(object)+1)
		for key, item := range object {
			out[key] = item
		}
		out["type"] = []string{value, "null"}
		return out
	case []string:
		// Already nullable.
		return schema
	}
	return schema
}

// isAbsentWhenZero reports whether a value of the type encodes as
// absent or null when it is a zero value.
func isAbsentWhenZero(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface:
		return true
	}
	return false
}

// object returns an object schema with the properties and the required
// names given, closed to the properties it names.
func object(properties map[string]any, required []string) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		sorted := append([]string(nil), required...)
		sort.Strings(sorted)
		schema["required"] = sorted
	}
	return schema
}

// sortedMethodNames returns the method table's names, in order.
func sortedMethodNames() []string {
	names := make([]string, 0, len(protocol.Methods))
	for name := range protocol.Methods {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// sortedEventNames returns the event registry's names, in order.
func sortedEventNames() []string {
	names := make([]string, 0, len(protocol.EventPayloads))
	for name := range protocol.EventPayloads {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// itoa renders a small integer for the title.
func itoa(n int) string {
	return strconv.Itoa(n)
}
