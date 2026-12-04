package auth

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// The names the two opencode stores are reported by.
const (
	// FormatOpencode is opencode 1.x's auth.json: its credentials at the
	// file's top level.
	FormatOpencode = "opencode"
	// FormatOpencodeDB is opencode 2.x's SQLite database: one row per
	// credential, in the database opencode owns.
	FormatOpencodeDB = "opencode-db"
)

// opencodeMethodField is the field an opencode oauth credential names its
// sign-in method by. The ChatGPT-plan methods grant the credential the Codex
// provider reads.
const opencodeMethodField = "methodID"

// opencodeFormat is the shape opencode 1.x wrote its auth.json with: every
// provider's credential at the file's top level, under the integration id.
//
// The file is opencode's, and opencode 2.x no longer reads it — it imports
// the file into its database once and leaves it behind. poo reads it and
// never writes it back, so an entry read here is a credential another tool
// granted.
type opencodeFormat struct{}

// name is the shape's own name, for a report to say which file it read.
func (opencodeFormat) name() string { return FormatOpencode }

// claimsOpencodeShape answers whether a file's top level carries the shape
// opencode 1.x wrote.
//
// Both it and pi's hold their credentials at the top level, and an entry is
// spelled the same in both. So the word is one of the things pi's spelling
// has no room for: an api credential, which opencode names "api" and pi
// names "api_key". Or an oauth entry that names its sign-in method. Or an
// entry under an integration id pi does not store.
//
// The ChatGPT-plan grant is opencode's word even bare. Pi stores its own
// under "openai-codex", so an oauth entry under "openai" is opencode's, not
// pi's.
func claimsOpencodeShape(top map[string]json.RawMessage) bool {
	for id, raw := range top {
		var entry struct {
			Type     string `json:"type"`
			MethodID string `json:"methodID"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			continue
		}
		if entry.Type == "api" || entry.MethodID != "" ||
			id == "opencode-go" || (id == "openai" && entry.Type == "oauth") {
			return true
		}
	}
	return false
}

// credentials returns the file's credentials, projected into the ids and
// entry spelling the other files use.
func (opencodeFormat) credentials(top map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	return projectOpencode(top)
}

// neverWritten is true: the file is opencode's, and poo reads it and never
// writes it back.
func (opencodeFormat) neverWritten() bool { return true }

// envelope is the last line of a rule the store applies earlier — a read-only
// store before any write, and a write into a file another tool owns refused
// before that — and refuses here all the same.
func (opencodeFormat) envelope(map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	return nil, fmt.Errorf("opencode's auth.json is never written by poo")
}

// marshal refuses, by the same word the envelope refuses.
func (opencodeFormat) marshal(path string, _ map[string]json.RawMessage) ([]byte, error) {
	return nil, fmt.Errorf("%s: opencode's auth.json is never written by poo", path)
}

// projectOpencode maps opencode's credentials onto the ids and entry spelling
// the other files use.
//
// The ids are walked twice, both times sorted: first the entries that keep
// opencode's id, then the projections. An entry already stored under the id
// the other files use is read before any projection, so it is the one kept,
// and a projection fills only an id nothing held.
func projectOpencode(credentials map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	ids := make([]string, 0, len(credentials))
	for id := range credentials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	entries := make(map[string]json.RawMessage, len(credentials))
	for _, passThrough := range []bool{true, false} {
		for _, id := range ids {
			name, entry, err := projectOpencodeEntry(id, credentials[id])
			if err != nil {
				return nil, err
			}
			if entry == nil || (name == id) != passThrough {
				continue
			}
			if _, held := entries[name]; !held {
				entries[name] = entry
			}
		}
	}
	return entries, nil
}

// projectOpencodeEntry maps one opencode credential onto the id and the entry
// spelling the other files use. A value that is not an object, or a kind
// that is not a credential poo reads — opencode's well-known credentials are
// not — answers no entry.
func projectOpencodeEntry(id string, raw json.RawMessage) (string, json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", nil, nil
	}
	switch opencodeField(fields, "type") {
	case "api", "key":
		// opencode names its api-key kind "api" in the file and "key" in the
		// database; the entry both other files spell is "api_key".
		fields["type"] = json.RawMessage(`"api_key"`)
	case "oauth":
	default:
		return "", nil, nil
	}
	name := opencodeEntryID(id, fields)
	entry, err := json.Marshal(fields)
	if err != nil {
		return "", nil, fmt.Errorf("the %s credential: %v", id, err)
	}
	return name, entry, nil
}

// opencodeEntryID is the provider id a credential is read under: the
// integration id opencode stores it under, except where poo's provider holds
// the same credential under its own.
//
// The ChatGPT-plan grant opencode keeps under "openai" is the credential the
// Codex provider reads — the same token pair, traded at the same endpoint —
// and it is stored under that provider's id. An oauth method that is not one
// of the ChatGPT-plan ones keeps opencode's id. The console key opencode
// keeps under "opencode-go" is the credential poo's opencode provider reads,
// and it is stored under that provider's id.
func opencodeEntryID(id string, fields map[string]json.RawMessage) string {
	switch id {
	case "openai":
		if opencodeField(fields, "type") == "oauth" {
			method := opencodeField(fields, opencodeMethodField)
			if method == "" || strings.HasPrefix(method, "chatgpt") {
				return ProviderCodex
			}
		}
	case "opencode-go":
		return ProviderOpencode
	}
	return id
}

// opencodeField reads one credential field as text. A field that is not text
// names none.
func opencodeField(fields map[string]json.RawMessage, name string) string {
	var value string
	if err := json.Unmarshal(fields[name], &value); err != nil {
		return ""
	}
	return value
}
