package genschema

import (
	"fmt"
	"strings"
)

// The validator: the check that the published schema and the recorded
// wire traffic agree.
//
// It speaks the subset of JSON Schema draft 2020-12 the generator
// emits — type, const, required, properties, additionalProperties,
// items, oneOf, $ref, enum, the nonblank pattern, minimum and maximum — and refuses the
// keywords it does not know, so a keyword the generator starts
// emitting without the validator following fails loudly rather than
// passing silently.

// Validate reports whether the value matches the schema.
func Validate(schema any, value any) error {
	return validate(schema, schema, value, "")
}

// validate walks one schema node against one value, naming the path a
// failure happened at. The root carries the definitions the $refs
// resolve through.
func validate(schema any, root any, value any, path string) error {
	node, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	for keyword := range node {
		switch keyword {
		case "$schema", "$id", "$defs", "type", "const", "required", "properties",
			"additionalProperties", "items", "oneOf", "anyOf", "$ref", "enum",
			"minimum", "maximum", "format", "description", "title":
		case "pattern":
			// Only interpret the pattern we emit. Go's regexp \S treats
			// Unicode whitespace differently from the wire decoder.
			if node[keyword] != nonBlankPattern {
				return fmt.Errorf("%s: the schema uses a pattern the validator does not know: %v", path, node[keyword])
			}
			if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
				return fmt.Errorf("%s: want a nonblank string", path)
			}
		default:
			return fmt.Errorf("%s: the schema uses the keyword %q, which the validator does not know", path, keyword)
		}
	}
	if err := validateRef(node, root, value, path); err != nil {
		return err
	}
	if err := validateOneOf(node, root, value, path); err != nil {
		return err
	}
	if err := validateAnyOf(node, root, value, path); err != nil {
		return err
	}
	if err := validateType(node, value, path); err != nil {
		return err
	}
	if err := validateConst(node, value, path); err != nil {
		return err
	}
	if err := validateEnum(node, value, path); err != nil {
		return err
	}
	if err := validateBounds(node, value, path); err != nil {
		return err
	}
	if err := validateObject(node, root, value, path); err != nil {
		return err
	}
	if err := validateArray(node, root, value, path); err != nil {
		return err
	}
	return nil
}

// resolve follows a local $ref through the definitions the schema's
// root holds. The generator only emits local refs, so a ref the root
// cannot resolve is a schema bug the walk reports.
func validateRef(node map[string]any, root any, value any, path string) error {
	reference, ok := node["$ref"].(string)
	if !ok {
		return nil
	}
	// A reference the schema marks nullable accepts a null without the
	// walk: the target's shape is about the non-null form. A bare
	// reference is a required object, and a null is the wire refusing
	// to carry what the contract says is there.
	if value == nil {
		if _, marked := node["type"]; !marked {
			return fmt.Errorf("%s: want an object, got null", path)
		}
		return validateType(node, value, path)
	}
	rootNode, ok := root.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: the schema has no root to resolve %q through", path, reference)
	}
	if _, ok := rootNode["$defs"].(map[string]any); !ok {
		return fmt.Errorf("%s: the schema has a $ref but no definitions", path)
	}
	// The pointer starts at the root: "#/$defs/..." walks the root's
	// definitions.
	var current any = root
	for _, part := range splitPointer(reference) {
		object, ok := current.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: the reference %q does not resolve", path, reference)
		}
		current, ok = object[part]
		if !ok {
			return fmt.Errorf("%s: the reference %q does not resolve", path, reference)
		}
	}
	return validate(current, root, value, path)
}

// validateOneOf requires exactly one alternative to match.
func validateOneOf(node map[string]any, root any, value any, path string) error {
	return validateAlternatives(node["oneOf"], root, value, path, 1)
}

// validateAnyOf requires at least one alternative to match.
func validateAnyOf(node map[string]any, root any, value any, path string) error {
	return validateAlternatives(node["anyOf"], root, value, path, 0)
}

// validateAlternatives requires the alternatives to match at least min
// times, and for oneOf exactly once.
func validateAlternatives(alternatives any, root any, value any, path string, min int) error {
	list, ok := alternatives.([]any)
	if !ok {
		return nil
	}
	matches := 0
	var first error
	for _, alternative := range list {
		if err := validate(alternative, root, value, path); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		matches++
	}
	if matches < min || (min == 1 && matches != 1) {
		if first != nil {
			return fmt.Errorf("%s: %d of %d alternatives match, want %s (first: %v)", path, matches, len(list), wantText(min), first)
		}
		return fmt.Errorf("%s: %d of %d alternatives match, want %s", path, matches, len(list), wantText(min))
	}
	return nil
}

// wantText says how many matches the alternatives wanted.
func wantText(min int) string {
	if min == 0 {
		return "at least 1"
	}
	return "exactly 1"
}

// validateType checks the value against the type, or the list of
// types, the schema names.
func validateType(node map[string]any, value any, path string) error {
	switch name := node["type"].(type) {
	case string:
		return checkType(name, value, path)
	case []string:
		return checkOneOfType(name, value, path)
	case []any:
		names := make([]string, 0, len(name))
		for _, one := range name {
			text, ok := one.(string)
			if !ok {
				return fmt.Errorf("%s: the schema names a type that is not a string", path)
			}
			names = append(names, text)
		}
		return checkOneOfType(names, value, path)
	}
	return nil
}

// checkOneOfType requires the value to match one of the type names.
func checkOneOfType(names []string, value any, path string) error {
	var err error
	for _, one := range names {
		if err = checkType(one, value, path); err == nil {
			return nil
		}
	}
	return err
}

// checkType reports whether one JSON value matches one type name.
func checkType(name string, value any, path string) error {
	switch name {
	case "object":
		if _, ok := value.(map[string]any); !ok {
			return fmt.Errorf("%s: want an object, got %s", path, jsonKind(value))
		}
	case "array":
		if _, ok := value.([]any); !ok {
			return fmt.Errorf("%s: want an array, got %s", path, jsonKind(value))
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("%s: want a string, got %s", path, jsonKind(value))
		}
	case "integer":
		number, ok := value.(float64)
		if !ok {
			return fmt.Errorf("%s: want an integer, got %s", path, jsonKind(value))
		}
		if number != float64(int64(number)) {
			return fmt.Errorf("%s: want an integer, got %v", path, number)
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return fmt.Errorf("%s: want a number, got %s", path, jsonKind(value))
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s: want a boolean, got %s", path, jsonKind(value))
		}
	case "null":
		if value != nil {
			return fmt.Errorf("%s: want null, got %s", path, jsonKind(value))
		}
	default:
		return fmt.Errorf("%s: the schema names the unknown type %q", path, name)
	}
	return nil
}

// validateConst requires the exact value the schema names.
func validateConst(node map[string]any, value any, path string) error {
	want, ok := node["const"]
	if !ok {
		return nil
	}
	if fmt.Sprint(want) != fmt.Sprint(value) {
		return fmt.Errorf("%s: want %v, got %v", path, want, value)
	}
	return nil
}

// validateEnum requires the value to be one the schema names.
func validateEnum(node map[string]any, value any, path string) error {
	options, ok := node["enum"].([]any)
	if !ok {
		return nil
	}
	for _, option := range options {
		if fmt.Sprint(option) == fmt.Sprint(value) {
			return nil
		}
	}
	return fmt.Errorf("%s: %v is none of the values the schema names", path, value)
}

// validateBounds checks the numeric bounds the schema names.
func validateBounds(node map[string]any, value any, path string) error {
	number, ok := value.(float64)
	if !ok {
		return nil
	}
	if minimum, ok := node["minimum"].(float64); ok && number < minimum {
		return fmt.Errorf("%s: %v is below the minimum %v", path, number, minimum)
	}
	if maximum, ok := node["maximum"].(float64); ok && number > maximum {
		return fmt.Errorf("%s: %v is above the maximum %v", path, number, maximum)
	}
	return nil
}

// validateObject checks an object's required names and its
// additionalProperties rule.
func validateObject(node map[string]any, root any, value any, path string) error {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	required, _ := node["required"].([]any)
	for _, name := range required {
		if _, ok := object[name.(string)]; !ok {
			return fmt.Errorf("%s: the object holds no %q", path, name.(string))
		}
	}
	properties, _ := node["properties"].(map[string]any)
	switch additional := node["additionalProperties"].(type) {
	case bool:
		if !additional {
			for name := range object {
				if _, ok := properties[name]; !ok {
					return fmt.Errorf("%s: the object holds the unknown field %q", path, name)
				}
			}
		}
	case map[string]any:
		for name, item := range object {
			if _, ok := properties[name]; ok {
				continue
			}
			if err := validate(additional, root, item, path+"."+name); err != nil {
				return err
			}
		}
	}
	for name, item := range object {
		schema, ok := properties[name]
		if !ok {
			continue
		}
		if err := validate(schema, root, item, path+"."+name); err != nil {
			return err
		}
	}
	return nil
}

// validateArray checks an array's items rule.
func validateArray(node map[string]any, root any, value any, path string) error {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	schema, ok := node["items"]
	if !ok {
		return nil
	}
	for i, item := range items {
		if err := validate(schema, root, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// splitPointer splits a JSON pointer into its parts. The references
// the generator emits are local, so the fragment's leading "#" and the
// pointer's empty root segment are dropped.
func splitPointer(reference string) []string {
	var parts []string
	for _, part := range strings.Split(strings.TrimPrefix(reference, "#"), "/") {
		if part == "" {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

// jsonKind names a value's JSON type, for the failures.
func jsonKind(value any) string {
	switch value.(type) {
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case float64:
		return "a number"
	case bool:
		return "a boolean"
	case nil:
		return "null"
	}
	return "an unknown value"
}
