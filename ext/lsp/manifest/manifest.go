// Package manifest loads lsp.json manifests.
//
// A manifest declares the language servers a session may start: a
// top-level `servers` object keyed by server name. Each entry names the
// command the server runs, its arguments, and the file extensions the
// server answers for. poo starts the stdio servers and nothing else.
//
// The file is poo's own shape. MCP keeps Claude Code's `mcpServers`
// shape because other harnesses read that file too; no other harness
// reads an lsp.json, so the manifest carries no compatibility block.
//
// The package is JSON only, and it knows nothing of a transport or a
// process. It hands the config layer the servers a session may start.
package manifest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	climanifest "github.com/sdougbrown/cli-registry/manifest"
	mcptemplate "github.com/sdougbrown/poo/ext/mcp/manifest"
)

// Template is one manifest value with its references parsed: the
// command, one of its arguments. The type is the MCP manifests' own —
// one template grammar across the manifest families — aliased here so
// a reader does not chase the package for the spelling.
type Template = mcptemplate.Template

// ParseTemplate parses one manifest value into the pieces it resolves.
var ParseTemplate = mcptemplate.ParseTemplate

// serverNamePattern is the shape of a server's name: the entry's key,
// and the name a header reports a row answered by.
var serverNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Server is one validated `servers` entry: the process a session
// starts, and the files it answers for.
type Server struct {
	// Name is the name the server answers to: the entry's key.
	Name string
	// Command is the process the server runs. Its references resolve
	// when the server launches, never when the manifest loads.
	Command Template
	// Args are the command's arguments, in the order the entry gives
	// them. Each resolves when the server launches.
	Args []Template
	// Extensions are the file extensions the server answers for, each
	// lowercased with its leading dot. Two servers claiming one
	// extension fail the load: a file has to mean one server.
	Extensions []string
}

// Set is the set of servers the manifests declare.
//
// The set is immutable after Load, so every reader may read it
// concurrently.
type Set struct {
	// servers are the servers poo starts, in name order.
	servers []Server
	// byExt maps one lowercased file extension to the server that
	// answers for it.
	byExt map[string]string
	// warnings are the entries poo does not start, sorted by file and
	// then by server name. Load currently starts every well-formed
	// entry, so a warning names an entry with a command poo cannot
	// resolve — a future field's word, kept for the shape MCP keeps.
	warnings []string
}

// Names returns the server names the set declares, in name order.
func (s *Set) Names() []string {
	names := make([]string, 0, len(s.servers))
	for _, server := range s.servers {
		names = append(names, server.Name)
	}
	return names
}

// Lookup returns the named server, and whether the set declares it.
func (s *Set) Lookup(name string) (Server, bool) {
	for _, server := range s.servers {
		if server.Name == name {
			return server, true
		}
	}
	return Server{}, false
}

// ForExtension returns the server that answers for the file extension,
// and whether one does. The extension is matched lowercased, with or
// without its leading dot.
func (s *Set) ForExtension(ext string) (Server, bool) {
	ext = strings.ToLower(ext)
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	name, ok := s.byExt[ext]
	if !ok {
		return Server{}, false
	}
	return s.Lookup(name)
}

// Select returns a set keeping only the named servers, with their
// extension claims. A name the set does not declare is absent from the
// result; the warnings carry over unchanged.
func (s *Set) Select(keep map[string]bool) *Set {
	out := &Set{byExt: map[string]string{}, warnings: append([]string(nil), s.warnings...)}
	for _, server := range s.servers {
		if !keep[server.Name] {
			continue
		}
		out.servers = append(out.servers, server)
		for _, ext := range server.Extensions {
			out.byExt[ext] = server.Name
		}
	}
	return out
}

// Warnings returns the entries poo does not start, in load order.
func (s *Set) Warnings() []string {
	return append([]string(nil), s.warnings...)
}

// entry is one server's declaration, as the manifest wrote it.
type entry struct {
	Command    string   `json:"command"`
	Args       []string `json:"args,omitempty"`
	Extensions []string `json:"extensions"`
}

// UnknownKeyError reports a manifest field the shape does not define.
type UnknownKeyError struct {
	File string
	Key  string
}

func (e *UnknownKeyError) Error() string {
	return fmt.Sprintf("%s: unknown field %q", e.File, e.Key)
}

// Load reads the lsp.json manifests reachable from paths and validates
// them.
//
// A path is a manifest file or a directory of them; a directory
// contributes the `.json` files it holds and skips the rest. A server
// name two files define fails the load naming both files, and so does
// one extension two servers claim: a file has to mean one server. An
// entry that names no command or no extensions fails the load, and an
// unknown field anywhere fails it too: the manifest is poo's own file,
// so an unknown key is a typo to name, not a field to skip.
func Load(paths ...string) (*Set, error) {
	set := &Set{byExt: map[string]string{}}
	seen := map[string]string{} // server name -> file that defined it
	files, err := discover(paths)
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		if err := loadFile(set, path, seen); err != nil {
			return nil, err
		}
	}
	sort.Slice(set.servers, func(i, j int) bool {
		return set.servers[i].Name < set.servers[j].Name
	})
	return set, nil
}

// discover resolves the paths into the manifest files they name: a
// named file is the operator's own word, and a directory contributes
// the `.json` files the cli-registry scanner finds, with the
// case-insensitive check the mcp manifests' discovery applies — the
// same directory listed under both families loads the same file set.
// Every other manifest format is skipped there: a file beside an
// lsp.json belongs to another tool, and a scan that failed on it would
// make poo refuse a directory it shares.
func discover(paths []string) ([]string, error) {
	seen := make(map[string]bool, len(paths))
	var files []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("lsp manifest path: %w", err)
		}
		if !info.IsDir() && !isJSON(path) {
			return nil, fmt.Errorf("%s is not a .json file, and an lsp manifest is JSON", path)
		}
		found, err := climanifest.Discover(path)
		if err != nil {
			return nil, err
		}
		for _, file := range found {
			if seen[file] || !isJSON(file) {
				continue
			}
			seen[file] = true
			files = append(files, file)
		}
	}
	sort.Strings(files)
	return files, nil
}

// isJSON reports whether the path names a .json file.
func isJSON(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".json")
}

// loadFile reads and validates one manifest into the set. seen holds
// the file each already-loaded server name came from, so a duplicate
// names both files.
func loadFile(set *Set, path string, seen map[string]string) error {
	base := filepath.Base(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("lsp manifest: %w", err)
	}
	// The duplicate-key check runs on the raw bytes before any decode:
	// a decode collapses duplicate keys (last wins), and the reference
	// page's rejection is the mcp manifests' own.
	if err := mcptemplate.DetectDuplicateKeys(data); err != nil {
		return fmt.Errorf("%s: %w", base, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("%s: %w", base, err)
	}
	for key := range raw {
		if key != "servers" {
			return &UnknownKeyError{File: base, Key: key}
		}
	}
	if _, ok := raw["servers"]; !ok {
		return fmt.Errorf("%s: the manifest names no servers", base)
	}
	var entries map[string]entry
	if err := json.Unmarshal(raw["servers"], &entries); err != nil {
		return fmt.Errorf("%s: %w", base, err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("%s: the manifest names no servers", base)
	}
	// A field an entry does not define is a typo the same way a
	// top-level one is. Decode each entry's raw object against the
	// known keys.
	var rawEntries map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw["servers"], &rawEntries); err != nil {
		return fmt.Errorf("%s: %w", base, err)
	}
	known := map[string]bool{"command": true, "args": true, "extensions": true}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !serverNamePattern.MatchString(name) {
			return fmt.Errorf("%s: server name %q is not letters, digits, _ or -", base, name)
		}
		for key := range rawEntries[name] {
			if !known[key] {
				return &UnknownKeyError{File: base, Key: "servers." + name + "." + key}
			}
		}
		entry := entries[name]
		if strings.TrimSpace(entry.Command) == "" {
			return fmt.Errorf("%s: server %q names no command", base, name)
		}
		if len(entry.Extensions) == 0 {
			return fmt.Errorf("%s: server %q claims no extensions", base, name)
		}
		exts := make([]string, 0, len(entry.Extensions))
		for _, ext := range entry.Extensions {
			ext = strings.ToLower(strings.TrimSpace(ext))
			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}
			exts = append(exts, ext)
		}
		sort.Strings(exts)
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("%s and %s both define the server %q", prev, base, name)
		}
		seen[name] = base
		for _, ext := range exts {
			if holder, ok := set.byExt[ext]; ok {
				return fmt.Errorf("%s and %s both claim %s files: %q and %q", seen[holder], base, ext, holder, name)
			}
		}
		command, err := ParseTemplate(entry.Command)
		if err != nil {
			return fmt.Errorf("%s: server %q command: %w", base, name, err)
		}
		args := make([]Template, 0, len(entry.Args))
		for i, arg := range entry.Args {
			parsed, err := ParseTemplate(arg)
			if err != nil {
				return fmt.Errorf("%s: server %q arg %d: %w", base, name, i, err)
			}
			args = append(args, parsed)
		}
		server := Server{Name: name, Command: command, Args: args, Extensions: exts}
		set.servers = append(set.servers, server)
		for _, ext := range exts {
			set.byExt[ext] = name
		}
	}
	return nil
}
