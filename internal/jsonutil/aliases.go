package jsonutil

import (
	"encoding/json"
	"sort"
)

// PathAliases maps the cross-harness spellings of a file path to the
// canonical "path" argument.
var PathAliases = map[string]string{
	"file_path":     "path",
	"filePath":      "path",
	"filename":      "path",
	"file":          "path",
	"absolute_path": "path",
}

// WithPathAliases returns a new alias map holding PathAliases plus extra, so
// a tool can add its own aliases without mutating the shared map.
func WithPathAliases(extra map[string]string) map[string]string {
	out := make(map[string]string, len(PathAliases)+len(extra))
	for alias, canonical := range PathAliases {
		out[alias] = canonical
	}
	for alias, canonical := range extra {
		out[alias] = canonical
	}
	return out
}

// RewriteAliases rewrites known aliases in raw to their canonical keys.
//
// An alias moves only when its canonical key is absent and is deleted once
// moved. When both the canonical key and an alias are present, the alias is
// left untouched so strict schema validation rejects the ambiguous call.
// Invalid or non-object JSON, and a call with nothing to rewrite, come back
// unchanged so schema validation reports the ordinary error.
func RewriteAliases(raw json.RawMessage, aliases map[string]string) json.RawMessage {
	return RewriteObject(raw, func(m map[string]any) bool {
		return RewriteAliasMap(m, aliases)
	})
}

// RewriteAliasMap moves each alias key in m to its canonical key, only when
// the canonical key is absent. A canonical key already present leaves the
// alias untouched. Aliases are visited in sorted order, so two aliases for one
// canonical key resolve deterministically. It reports whether m changed.
func RewriteAliasMap(m map[string]any, aliases map[string]string) bool {
	if len(m) == 0 || len(aliases) == 0 {
		return false
	}
	keys := make([]string, 0, len(aliases))
	for alias := range aliases {
		keys = append(keys, alias)
	}
	sort.Strings(keys)
	changed := false
	for _, alias := range keys {
		value, ok := m[alias]
		if !ok {
			continue
		}
		canonical := aliases[alias]
		if _, present := m[canonical]; present {
			continue
		}
		m[canonical] = value
		delete(m, alias)
		changed = true
	}
	return changed
}

// RewriteObject decodes raw as a JSON object, passes the map to rewrite, and
// returns the re-encoded JSON when rewrite reports a change. Invalid JSON,
// JSON that is not an object, and a call that changed nothing return raw
// unchanged.
func RewriteObject(raw json.RawMessage, rewrite func(map[string]any) bool) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return raw
	}
	if !rewrite(m) {
		return raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}
