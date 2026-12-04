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
// Both it and pi's hold their credentials at the top level, and an oauth
// entry is spelled the same in both, so the word is an api credential:
// opencode names that kind "api", and pi names it "api_key". A file that
// holds only oauth entries is read as pi's, whose entry spelling it shares,
// and the entries it holds read the same either way.
func claimsOpencodeShape(top map[string]json.RawMessage) bool {
	for _, raw := range top {
		var entry struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &entry); err == nil && entry.Type == "api" {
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
// The ids are walked sorted, so a projected id that lands on one a
// pass-through entry already holds is decided the same way every read decides
// it: the first entry read is the one kept.
func projectOpencode(credentials map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	ids := make([]string, 0, len(credentials))
	for id := range credentials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	entries := make(map[string]json.RawMessage, len(credentials))
	for _, id := range ids {
		name, entry, err := projectOpencodeEntry(id, credentials[id])
		if err != nil {
			return nil, err
		}
		if entry == nil {
			continue
		}
		if _, held := entries[name]; held {
			continue
		}
		entries[name] = entry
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
