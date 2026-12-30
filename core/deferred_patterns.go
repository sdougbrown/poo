package core

import (
	"path"
	"strings"
)

// DeferredPatternKind classifies a single raw deferred-tool pattern entry.
type DeferredPatternKind int

const (
	// DeferredPatternEmpty is a blank or whitespace-only entry.
	DeferredPatternEmpty DeferredPatternKind = iota
	// DeferredPatternAll is "*" or case-insensitive "all", deferring every
	// non-find_tool flat tool.
	DeferredPatternAll
	// DeferredPatternFlat is an exact tool name or path.Match glob targeting
	// flat tools (never matching find_tool).
	DeferredPatternFlat
	// DeferredPatternMCP is a "<server>/<tool>" pattern targeting qualified
	// MCP tools.
	DeferredPatternMCP
)

// DeferredPattern is one parsed entry from Options.DeferredTools.
type DeferredPattern struct {
	Kind   DeferredPatternKind
	Raw    string
	Text   string
	Server string
	Tool   string
}

// IsGlobPattern reports whether s contains path.Match glob metacharacters.
func IsGlobPattern(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// ParseDeferredPattern classifies one raw deferred-tool pattern using the
// shared grammar: trim whitespace, treat "*" and case-insensitive "all" as
// match-all for flat tools, treat patterns containing "/" as "<server>/<tool>"
// MCP patterns, and treat all other entries as flat tool names or globs.
func ParseDeferredPattern(raw string) DeferredPattern {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DeferredPattern{Kind: DeferredPatternEmpty, Raw: raw}
	}
	if trimmed == "*" || strings.EqualFold(trimmed, "all") {
		return DeferredPattern{Kind: DeferredPatternAll, Raw: raw, Text: trimmed}
	}
	if strings.Contains(trimmed, "/") {
		server, tool, _ := strings.Cut(trimmed, "/")
		return DeferredPattern{
			Kind:   DeferredPatternMCP,
			Raw:    raw,
			Text:   trimmed,
			Server: server,
			Tool:   tool,
		}
	}
	return DeferredPattern{Kind: DeferredPatternFlat, Raw: raw, Text: trimmed}
}

// ValidateGlob checks that any path.Match glob syntax in p is well-formed.
func (p DeferredPattern) ValidateGlob() error {
	switch p.Kind {
	case DeferredPatternMCP:
		if _, err := path.Match(p.Server, ""); err != nil {
			return err
		}
		if _, err := path.Match(p.Tool, ""); err != nil {
			return err
		}
		_, err := path.Match(p.Text, "")
		return err
	case DeferredPatternFlat:
		if !IsGlobPattern(p.Text) {
			return nil
		}
		_, err := path.Match(p.Text, "")
		return err
	default:
		return nil
	}
}

// DeferredMatcher evaluates deferred-tool patterns against flat tool names,
// qualified "<server>/<tool>" MCP names, and MCP server names.
type DeferredMatcher struct {
	deferAll bool
	flat     []string
	mcp      []DeferredPattern
}

// NewDeferredMatcher compiles raw patterns into a matcher using the shared
// deferred-tool grammar. Blank entries and malformed MCP patterns are ignored,
// and find_tool is never matched.
func NewDeferredMatcher(patterns []string) DeferredMatcher {
	var m DeferredMatcher
	for _, raw := range patterns {
		p := ParseDeferredPattern(raw)
		switch p.Kind {
		case DeferredPatternAll:
			m.deferAll = true
		case DeferredPatternFlat:
			if p.Text != findToolName {
				m.flat = append(m.flat, p.Text)
			}
		case DeferredPatternMCP:
			if p.Server != "" && p.Tool != "" {
				m.mcp = append(m.mcp, p)
			}
		}
	}
	return m
}

// MatchTool reports whether a flat (non-MCP) tool name is deferred.
// find_tool itself is never deferred.
func (m DeferredMatcher) MatchTool(name string) bool {
	if name == "" || name == findToolName {
		return false
	}
	if m.deferAll {
		return true
	}
	for _, pat := range m.flat {
		if matched, err := path.Match(pat, name); err == nil && matched {
			return true
		}
	}
	return false
}

// HasMCP reports whether the matcher contains any qualified MCP pattern.
func (m DeferredMatcher) HasMCP() bool {
	return len(m.mcp) > 0
}

// MatchMCP reports whether a qualified "<server>/<tool>" MCP tool name is
// deferred.
func (m DeferredMatcher) MatchMCP(qualified string) bool {
	if qualified == "" || len(m.mcp) == 0 {
		return false
	}
	for _, pat := range m.mcp {
		if matched, err := path.Match(pat.Text, qualified); err == nil && matched {
			return true
		}
	}
	return false
}

// MatchMCPServer reports whether any qualified MCP pattern can match tools on
// the named MCP server.
func (m DeferredMatcher) MatchMCPServer(server string) bool {
	if server == "" || len(m.mcp) == 0 {
		return false
	}
	for _, pat := range m.mcp {
		if matched, err := path.Match(pat.Server, server); err == nil && matched {
			return true
		}
	}
	return false
}
