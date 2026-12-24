package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"
)

// Format is a settings file's format.
type Format string

const (
	// FormatJSON is the JSON format.
	FormatJSON Format = "json"
	// FormatTOML is the TOML format.
	FormatTOML Format = "toml"
	// FormatYAML is the YAML format.
	FormatYAML Format = "yaml"
)

// FormatFor returns the format a settings file's name says.
//
// The extension decides: .toml is TOML, .yaml and .yml are YAML, and
// everything else is JSON. The settings are JSON first, so a name
// without an extension is JSON.
func FormatFor(path string) Format {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".toml":
		return FormatTOML
	case ".yaml", ".yml":
		return FormatYAML
	default:
		return FormatJSON
	}
}

// LoadDefaults returns the settings a run has when discovery finds no
// file.
//
// They are what a written settings file in poo's own directory would
// load with. The credential file resolves where poo keeps its own, and
// the built-in providers apply. A machine with no config directory
// answers the working directory the way a document held in memory does.
// A credential it cannot resolve is what a request reports.
func LoadDefaults() (*Settings, error) {
	settings := &Settings{Version: 1}
	dir, err := UserConfigDir()
	if err != nil {
		dir = ""
	}
	if err := settings.importPi(dir); err != nil {
		return nil, err
	}
	return settings, nil
}

// Load reads the settings file at path, decodes it and checks it.
//
// The file's name says its format. A file that does not decode is a
// failure, and so is a key the settings do not have when it reads as a
// misspelling; a genuinely unknown key is a warning the settings keep
// for their reader, so a file a newer release wrote still loads here.
// LoadStrict is the reader that refuses it.
//
// The file's own directory answers for its relative paths: a models_file,
// a system_prompt.base_file and a finish.schema_file resolve against it,
// and a models.json beside the settings file is imported when the
// settings name none.
func Load(path string) (*Settings, error) {
	return readFile(path, false)
}

// LoadStrict reads the settings file at path and refuses every key the
// settings do not have, even one a newer release would accept.
func LoadStrict(path string) (*Settings, error) {
	return readFile(path, true)
}

// readFile reads the settings file at path and decodes it, strictly or
// not; see Parse for what the two words mean.
func readFile(path string, strict bool) (*Settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: reading %s: %w", path, err)
	}
	settings, err := parse(data, FormatFor(path), filepath.Dir(path), strict)
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return settings, nil
}

// Parse decodes the settings in the given format and checks them.
//
// The document is normalized to JSON and decoded: a key the settings do
// not have is not a failure unless it reads as a misspelling of one —
// a key a newer poo names is a warning the settings keep, and a key a
// neighbor nearly spells fails the load. A key of the wrong shape is
// still an error, as is a value the checks refuse.
//
// A document held in memory has no directory of its own, so the relative paths
// it names resolve against the working directory: a relative models file,
// prompt base file and finish schema. No models file is discovered beside
// it. Load is the reader that knows where the file came from.
func Parse(data []byte, format Format) (*Settings, error) {
	return parse(data, format, "", false)
}

// ParseStrict decodes the settings in the given format and refuses every
// key the settings do not have, even one a newer release would accept.
func ParseStrict(data []byte, format Format) (*Settings, error) {
	return parse(data, format, "", true)
}

// parse decodes and checks one document.
//
// dir is the directory the document was read from, and empty for a document
// that was not read from a file: a models file beside it is imported when the
// settings name none, so a document with no directory discovers nothing.
// strict says the load refuses a key the settings do not have, even one
// a newer poo would accept.
func parse(data []byte, format Format, dir string, strict bool) (*Settings, error) {
	settings, _, err := decode(data, format, dir, strict)
	if err != nil {
		return nil, err
	}
	if err := settings.importPi(dir); err != nil {
		return nil, err
	}
	if err := settings.Check(); err != nil {
		return nil, err
	}
	return settings, nil
}

// decode is parse up to the models file and the checks: what one file says on
// its own, with the normalized document it said it in.
func decode(data []byte, format Format, dir string, strict bool) (*Settings, []byte, error) {
	normalized, err := Normalize(data, format)
	if err != nil {
		return nil, nil, err
	}
	// The cliregistry key was renamed to cli_registry; a settings
	// file that predates the rename still loads.
	normalized = aliasKey(normalized, "cliregistry", "cli_registry")
	// The base_url key on an endpoint was renamed to endpoint; a
	// settings file that predates the rename still loads.
	normalized = aliasEndpointKey(normalized, "base_url", "endpoint")
	// The pi_models_file key was renamed to models_file: the file's shape is
	// pi's, and the setting's name is poo's.
	normalized = aliasKey(normalized, "pi_models_file", "models_file")
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(normalized))
	if strict {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(&settings); err != nil {
		return nil, nil, decodeError(err)
	}
	if !strict {
		// The strict decode refuses the keys it does not know, so the
		// walk is the lenient decode's own: a key the settings do not
		// have is either a misspelling, and the load fails, or a key a
		// newer release names, and the settings carry it as a warning.
		warnings, err := unknownFields(normalized)
		if err != nil {
			return nil, nil, err
		}
		settings.warnings = warnings
	}
	settings.Permission.askersNamed = namesAskers(normalized)
	// The profiles files are read here, where the document's directory is
	// known: a relative name is beside the settings file, and a prompt file
	// inside one answers to the profiles file's own directory.
	if err := settings.importProfilesFiles(dir); err != nil {
		return nil, nil, err
	}
	// The hooks files are read here, where the settings' own hooks are
	// already decoded: a file's hook is a layer below them, and a relative
	// name is beside the settings file.
	if err := settings.importHooksFiles(dir); err != nil {
		return nil, nil, err
	}
	// The prompt and schema files are resolved here, where the document's
	// directory is known: a relative name is beside the settings file, and
	// every reader — the check and the build — sees one path.
	if err := settings.resolveNamedFiles(dir); err != nil {
		return nil, nil, err
	}
	return &settings, normalized, nil
}

// aliasKey renames a settings key at any depth, when the new name is
// absent and the old one is present.
//
// A key the settings renamed before v1 still loads: the decoded
// document carries the old name under the new one, and the strict
// decode sees only the new name.
func aliasKey(document []byte, from, to string) []byte {
	return rewrite(document, from, func(value any) any {
		return renameKey(value, from, to)
	})
}

// rewrite applies a change to a decoded settings document, when the
// document mentions a key. A document that does not decode, or whose
// change does not encode, is returned as it was: the strict decode then
// reports what is wrong with it.
func rewrite(document []byte, key string, change func(any) any) []byte {
	if !bytes.Contains(document, []byte(`"`+key+`"`)) {
		return document
	}
	var value any
	if err := json.Unmarshal(document, &value); err != nil {
		return document
	}
	out, err := json.Marshal(change(value))
	if err != nil {
		return document
	}
	return out
}

// renameFields returns the fields with the key renamed, when the new
// name is absent and the old one is present. The values are not
// descended into.
func renameFields(fields map[string]any, from, to string) map[string]any {
	out := make(map[string]any, len(fields))
	for key, item := range fields {
		name := key
		if key == from {
			if _, taken := fields[to]; !taken {
				name = to
			}
		}
		out[name] = item
	}
	return out
}

// aliasEndpointKey renames a key inside each entry of the endpoints
// map, when the new name is absent and the old one is present.
//
// The rename stays inside the endpoints: a key with the old name
// anywhere else in the document keeps its name.
func aliasEndpointKey(document []byte, from, to string) []byte {
	return rewrite(document, from, func(value any) any {
		root, ok := value.(map[string]any)
		if !ok {
			return value
		}
		endpoints, ok := root["endpoints"].(map[string]any)
		if !ok {
			return value
		}
		for name, entry := range endpoints {
			if fields, ok := entry.(map[string]any); ok {
				endpoints[name] = renameFields(fields, from, to)
			}
		}
		return root
	})
}

func renameKey(value any, from, to string) any {
	switch v := value.(type) {
	case map[string]any:
		out := renameFields(v, from, to)
		for key, item := range out {
			out[key] = renameKey(item, from, to)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = renameKey(item, from, to)
		}
		return out
	default:
		return value
	}
}

// namesAskers reports whether the document names the asker chain, even
// an empty one.
//
// The settings hold a list, and an empty list decodes the same as an
// absent one: the document is read a second time for the key's
// presence, and the first read is the values.
func namesAskers(document []byte) bool {
	var named struct {
		Permission struct {
			Askers *[]string `json:"askers"`
		} `json:"permission"`
	}
	if err := json.Unmarshal(document, &named); err != nil {
		return false
	}
	return named.Permission.Askers != nil
}

// unknownFields walks the normalized document against the Settings
// schema and returns the keys the schema does not have.
//
// A key a known field nearly spells is a likely typo, and the walk
// fails with the key and its nearest neighbor; the rest come back as
// the warnings the settings carry. A document that does not decode has
// nothing to add: the decode already failed on it.
func unknownFields(document []byte) ([]string, error) {
	var value any
	if err := json.Unmarshal(document, &value); err != nil {
		return nil, nil
	}
	var warnings []string
	if err := walkFields(value, reflect.TypeOf(Settings{}), "", &warnings); err != nil {
		return nil, err
	}
	return warnings, nil
}

// walkFields walks one decoded value against its schema type, naming
// the keys it finds by the path that reaches them.
//
// A struct level matches its keys against the struct's JSON field names
// and descends into the fields the names pick. A map's own keys are the
// operator's — endpoint names, model names, role names — so they are
// never checked, and the walk descends into the values: a struct inside
// a map is still a struct the keys of which the settings know. A
// slice's elements are walked one by one.
func walkFields(value any, t reflect.Type, path string, warnings *[]string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		fields, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		known, names := jsonFields(t)
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			full := key
			if path != "" {
				full = path + "." + key
			}
			fieldType := known[key]
			if fieldType == nil {
				// Like encoding/json, prefer exact names, then the first folded match.
				for _, name := range names {
					if strings.EqualFold(key, name) {
						fieldType = known[name]
						break
					}
				}
			}
			if fieldType != nil {
				if err := walkFields(fields[key], fieldType, full, warnings); err != nil {
					return err
				}
				continue
			}
			closest, distance := nearestField(key, known)
			if likelyTypo(key, distance) {
				return &Error{
					Code:    CodeUnknownField,
					Field:   full,
					Message: fmt.Sprintf("the settings do not have this key; did you mean %q?", closest),
				}
			}
			*warnings = append(*warnings, fmt.Sprintf("settings: unknown key %q (ignored; upgrade poo or check spelling)", full))
		}
	case reflect.Map:
		items, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		elem := t.Elem()
		for _, key := range slices.Sorted(maps.Keys(items)) {
			full := key
			if path != "" {
				full = path + "." + key
			}
			if err := walkFields(items[key], elem, full, warnings); err != nil {
				return err
			}
		}
	case reflect.Slice:
		items, ok := value.([]any)
		if !ok {
			return nil
		}
		elem := t.Elem()
		for i, item := range items {
			if err := walkFields(item, elem, fmt.Sprintf("%s.%d", path, i), warnings); err != nil {
				return err
			}
		}
	}
	return nil
}

// jsonFields returns field types by JSON name and the names in declaration order.
func jsonFields(t reflect.Type) (map[string]reflect.Type, []string) {
	fields := make(map[string]reflect.Type, t.NumField())
	names := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath != "" {
			continue
		}
		name := field.Name
		if tag, tagged := field.Tag.Lookup("json"); tagged {
			name, _, _ = strings.Cut(tag, ",")
			if name == "-" {
				continue
			}
		}
		if name != "" {
			fields[name] = field.Type
			names = append(names, name)
		}
	}
	return fields, names
}

// nearestField returns the known name an unknown key is closest to, and
// the edit distance between them.
func nearestField(key string, known map[string]reflect.Type) (string, int) {
	closest := ""
	best := len(key) + 1
	for name := range known {
		if distance := editDistance(key, name); distance < best || (distance == best && name < closest) {
			closest, best = name, distance
		}
	}
	return closest, best
}

// likelyTypo reports whether an unknown key reads as a misspelling of a
// known one, at the edit distance the walk measured.
//
// A key of four letters or more is a typo when two edits or fewer
// separate it from a known name. A shorter key is held tighter: at two
// or three letters a single edit separates names that have nothing to
// do with each other, such as ui and id, so a key of one or two letters
// is never a typo, and a key of three is one only at one edit.
func likelyTypo(key string, distance int) bool {
	switch n := utf8.RuneCountInString(key); {
	case n >= 4:
		return distance <= 2
	case n == 3:
		return distance <= 1
	default:
		return false
	}
}

// editDistance is the Levenshtein distance between two words: the fewest
// insertions, deletions and replacements that turn one into the other.
func editDistance(from, to string) int {
	fromRunes := []rune(from)
	toRunes := []rune(to)
	previous := make([]int, len(toRunes)+1)
	current := make([]int, len(toRunes)+1)
	for j := range previous {
		previous[j] = j
	}
	for i, a := range fromRunes {
		current[0] = i + 1
		for j, b := range toRunes {
			cost := current[j] + 1
			if deletion := previous[j+1] + 1; deletion < cost {
				cost = deletion
			}
			if substitution := previous[j] + 1; a != b && substitution < cost {
				cost = substitution
			} else if a == b && previous[j] < cost {
				cost = previous[j]
			}
			current[j+1] = cost
		}
		previous, current = current, previous
	}
	return previous[len(toRunes)]
}

// unknownField matches the field a strict decode did not recognize.
var unknownField = regexp.MustCompile(`unknown field "([^"]+)"`)

// decodeError turns a decode failure into a settings failure.
//
// A key the settings do not have is a failure of its own: the field is
// named, so the operator knows which key to remove.
func decodeError(err error) error {
	if match := unknownField.FindStringSubmatch(err.Error()); match != nil {
		return &Error{
			Code:    CodeUnknownField,
			Field:   match[1],
			Message: "the settings do not have this key",
			Err:     err,
		}
	}
	return &Error{Code: CodeDecode, Message: "the settings do not decode", Err: err}
}

// Normalize converts a settings document to JSON.
//
// The three formats hold the same settings, so they normalize to the
// same JSON: the keys are sorted, and a number is a number whatever
// format it came in.
func Normalize(data []byte, format Format) ([]byte, error) {
	return normalize(data, format, "the settings")
}

// normalize converts a document of any of the formats to JSON.
//
// what names the document in a failure, because the same pipeline reads more than
// the settings: a models file is YAML too, and a message about the settings would be
// a message about a file the operator did not write.
func normalize(data []byte, format Format, what string) ([]byte, error) {
	var value any
	switch format {
	case FormatTOML:
		if err := toml.Unmarshal(data, &value); err != nil {
			return nil, &Error{Code: CodeDecode, Message: what + " are not TOML", Err: err}
		}
	case FormatYAML:
		if err := yaml.Unmarshal(data, &value); err != nil {
			return nil, &Error{Code: CodeDecode, Message: what + " are not YAML", Err: err}
		}
	case FormatJSON:
		if err := json.Unmarshal(data, &value); err != nil {
			return nil, &Error{Code: CodeDecode, Message: what + " are not JSON", Err: err}
		}
	default:
		return nil, &Error{Code: CodeDecode, Message: fmt.Sprintf("%s format %q is not known", what, format)}
	}
	canonical, err := canonicalValue(value)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(canonical)
	if err != nil {
		return nil, &Error{Code: CodeDecode, Message: what + " do not normalize to JSON", Err: err}
	}
	return out, nil
}

// canonicalValue turns a decoded document into the value the JSON
// encoder writes.
//
// The numbers are the numbers: an integer in one format and the same
// integer in another are the same value, and the JSON is the same
// either way. A value the settings do not use is a failure: a
// document that holds one does not describe a configuration.
func canonicalValue(value any) (any, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case bool:
		return v, nil
	case string:
		return v, nil
	case int:
		return float64(v), nil
	case int8:
		return float64(v), nil
	case int16:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case uint:
		return float64(v), nil
	case uint8:
		return float64(v), nil
	case uint16:
		return float64(v), nil
	case uint32:
		return float64(v), nil
	case uint64:
		return float64(v), nil
	case float32:
		return float64(v), nil
	case float64:
		return v, nil
	case time.Time:
		// A date and a time are not settings values. The text is kept
		// so the JSON is well formed, and the strict decode refuses
		// the key it lands in.
		return v.Format(time.RFC3339Nano), nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			canonical, err := canonicalValue(item)
			if err != nil {
				return nil, err
			}
			out[key] = canonical
		}
		return out, nil
	case map[any]any:
		return scalarKeyedMap(v)
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			canonical, err := canonicalValue(item)
			if err != nil {
				return nil, err
			}
			out = append(out, canonical)
		}
		return out, nil
	default:
		return nil, &Error{
			Code:    CodeDecode,
			Message: fmt.Sprintf("the settings hold a value of a type the settings do not use (%T)", value),
		}
	}
}

// scalarKeyedMap turns a YAML mapping into the JSON object the settings
// hold.
//
// YAML reads an unquoted true or false as a boolean, and an unquoted 0
// as a number: a hook's bool question names its descriptions "true" and
// "false", and its score question names its branches "0" to "N-1". A
// boolean or a whole-number key is the text it is spelled with, and a
// key of any other type is a value the settings do not use, the same as
// everywhere else.
//
// Two keys that spell the same text are refused rather than kept one at
// random: YAML compares the keys it reads, so a pair that spells
// differently and resolves alike, such as True and "true", is the
// load's own to catch.
func scalarKeyedMap(fields map[any]any) (any, error) {
	out := make(map[string]any, len(fields))
	for key, item := range fields {
		var name string
		switch k := key.(type) {
		case string:
			name = k
		case bool:
			name = strconv.FormatBool(k)
		case int:
			name = strconv.Itoa(k)
		case int8:
			name = strconv.FormatInt(int64(k), 10)
		case int16:
			name = strconv.FormatInt(int64(k), 10)
		case int32:
			name = strconv.FormatInt(int64(k), 10)
		case int64:
			name = strconv.FormatInt(k, 10)
		case uint:
			name = strconv.FormatUint(uint64(k), 10)
		case uint8:
			name = strconv.FormatUint(uint64(k), 10)
		case uint16:
			name = strconv.FormatUint(uint64(k), 10)
		case uint32:
			name = strconv.FormatUint(uint64(k), 10)
		case uint64:
			name = strconv.FormatUint(k, 10)
		default:
			return nil, &Error{
				Code:    CodeDecode,
				Message: fmt.Sprintf("the settings hold a key of a type the settings do not use (%T)", key),
			}
		}
		if _, repeated := out[name]; repeated {
			return nil, &Error{
				Code:    CodeDecode,
				Message: fmt.Sprintf("the settings hold two keys that spell %q", name),
			}
		}
		canonical, err := canonicalValue(item)
		if err != nil {
			return nil, err
		}
		out[name] = canonical
	}
	return out, nil
}
