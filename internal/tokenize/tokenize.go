// Package tokenize splits identifiers and queries into lowercase words and
// identifies common English stop words shared across search surfaces.
package tokenize

import (
	"strings"
	"unicode"
)

var stopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "by": true,
	"do": true, "does": true, "for": true, "from": true, "how": true,
	"i": true, "in": true, "is": true, "it": true, "me": true,
	"my": true, "of": true, "on": true, "or": true, "our": true,
	"that": true, "the": true, "this": true, "to": true, "what": true,
	"where": true, "with": true,
}

// IsStopWord reports whether word is a common English stop word.
// Callers should pass lowercase tokens as returned by Words.
func IsStopWord(word string) bool {
	return stopWords[word]
}

// Words splits s into lowercase alphanumeric tokens, breaking on punctuation,
// whitespace, camelCase transitions, and acronym boundaries (for example,
// "HTTPServer" yields ["http", "server"]).
func Words(s string) []string {
	var out []string
	runes := []rune(s)
	start := -1
	flush := func(end int) {
		if start >= 0 {
			out = append(out, strings.ToLower(string(runes[start:end])))
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			start = -1
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		if unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsUpper(runes[i-1]) && unicode.IsLower(runes[i+1]))) {
			flush(i)
			start = i
		}
	}
	flush(len(runes))
	return out
}

// WordSet returns the distinct lowercase tokens produced by Words.
func WordSet(s string) map[string]bool {
	words := Words(s)
	out := make(map[string]bool, len(words))
	for _, w := range words {
		out[w] = true
	}
	return out
}
