// Package mention finds the skills a person's text names.
//
// A mention is a skill's name standing as a word of its own. A hyphen or an
// underscore is part of a word, so "code-review" names code-review and not
// review. A "/" that starts a word belongs to the mention, so "/review"
// mid-sentence names review as well. A name written as part of a path or a
// file ("docs/review", "review.md"), one a person quoted ("review", 'review')
// and one inside backticks — a code span or a fenced block — is literal text,
// not a mention.
//
// The session that points the model at a mentioned skill and the interface
// that marks one in the draft read the same rule from here, so the package is
// the standard library alone.
package mention

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Span is one mention: the skill's name, and the bytes of the text it covers,
// a leading "/" included.
type Span struct {
	Name       string
	Start, End int
}

// Find returns the mentions of the names in text, in the order they appear.
// A bare name mentions only when it carries a separator — a hyphen or an
// underscore: single plain words ride in ordinary prose, and the "/" names
// them deliberately. A name holding a character no word holds — a space, a
// dot — is never mentioned.
func Find(text string, names []string) []Span {
	if len(names) == 0 || text == "" {
		return nil
	}
	known := make(map[string]bool, len(names))
	for _, name := range names {
		known[name] = true
	}
	code := codeSpans(text)
	var out []Span
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !IsWord(r) {
			i += size
			continue
		}
		start, end := i, i
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			if !IsWord(r) {
				break
			}
			end += size
		}
		i = end
		name := text[start:end]
		if !known[name] {
			continue
		}
		start, ok := WordStart(text, start)
		if !ok || !wordEnd(text, end) || quoted(text, start, end) || inside(code, start) {
			continue
		}
		// A name without a "/" before it mentions only when the name
		// carries a separator: single plain words — a skill named "how" —
		// ride in ordinary prose, and the "/" is how a person names one
		// deliberately.
		if text[start] != '/' && !separated(name) {
			continue
		}
		out = append(out, Span{Name: name, Start: start, End: end})
	}
	return out
}

// separated says whether a skill's name carries a separator — a hyphen or
// an underscore joining its parts. A name without one is a single plain
// word, and a bare mention of it reads as the word itself, so prose
// mentions leave such a name to the "/" that names it deliberately.
func separated(name string) bool {
	return strings.ContainsAny(name, "-_")
}

// IsWord reports whether a rune continues a word: a skill's name is a
// directory's, and its hyphens and underscores join its parts.
func IsWord(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_'
}

// isPath reports whether a rune joins a word to a path or a file name.
func isPath(r rune) bool {
	return r == '/' || r == '.' || r == '\\' || r == '~'
}

// WordStart reports whether a name at start stands as a word, and where the
// mention starts: at a "/" before the name when that "/" starts a word itself,
// and at the name when nothing joins it to what comes before.
func WordStart(text string, start int) (int, bool) {
	before, size := utf8.DecodeLastRuneInString(text[:start])
	switch {
	case start == 0:
		return start, true
	case before == '/':
		slash := start - size
		if slash == 0 {
			return slash, true
		}
		if r, _ := utf8.DecodeLastRuneInString(text[:slash]); !IsWord(r) && !isPath(r) {
			return slash, true
		}
		return start, false
	}
	return start, !isPath(before)
}

// wordEnd reports whether nothing joins a name ending at end to what follows:
// a path's separator, or a dot before a file's extension. A dot that ends a
// sentence ends the word.
func wordEnd(text string, end int) bool {
	after, size := utf8.DecodeRuneInString(text[end:])
	switch {
	case end == len(text):
		return true
	case after == '/' || after == '\\':
		return false
	case after == '.':
		next, _ := utf8.DecodeRuneInString(text[end+size:])
		return !IsWord(next)
	}
	return true
}

// quotes are the quote marks that keep a name between them literal, each
// opening mark with its closing one.
var quotes = map[rune]rune{'"': '"', '\'': '\'', '“': '”', '‘': '’'}

// quoted reports whether a mention stands between a pair of quote marks.
func quoted(text string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(text[:start])
	after, _ := utf8.DecodeRuneInString(text[end:])
	closing, ok := quotes[before]
	return ok && start > 0 && end < len(text) && after == closing
}

// inside reports whether a byte offset falls in one of the spans.
func inside(spans [][2]int, at int) bool {
	for _, span := range spans {
		if span[0] <= at && at < span[1] {
			return true
		}
	}
	return false
}

// codeSpans returns the byte ranges of text that markdown reads as code: a
// fenced block, from its opening fence to its closing one or the text's end,
// and an inline code span, from a run of backticks to the next run of the same
// length. A run of backticks nothing closes is literal.
func codeSpans(text string) [][2]int {
	var spans [][2]int
	for i := 0; i < len(text); {
		c := text[i]
		if c != '`' && c != '~' {
			i++
			continue
		}
		n := run(text, i, c)
		if n >= 3 && lineStart(text, i) {
			end := fenceEnd(text, i+n, c, n)
			spans = append(spans, [2]int{i, end})
			i = end
			continue
		}
		if c == '`' {
			if closing := closingRun(text, i+n, n); closing >= 0 {
				spans = append(spans, [2]int{i, closing + n})
				i = closing + n
				continue
			}
		}
		i += n
	}
	return spans
}

// run is the length of the run of c starting at i.
func run(text string, i int, c byte) int {
	n := 0
	for i+n < len(text) && text[i+n] == c {
		n++
	}
	return n
}

// lineStart reports whether only up to three spaces stand between the line's
// start and i: where markdown opens a fence.
func lineStart(text string, i int) bool {
	start := strings.LastIndexByte(text[:i], '\n') + 1
	return i-start <= 3 && strings.Trim(text[start:i], " ") == ""
}

// fenceEnd returns where a fence opened by n of c ends: past the line that
// closes it with at least as many, or at the text's end.
func fenceEnd(text string, from int, c byte, n int) int {
	next := strings.IndexByte(text[from:], '\n')
	if next < 0 {
		return len(text)
	}
	for at := from + next + 1; at < len(text); {
		end := strings.IndexByte(text[at:], '\n')
		line := text[at:]
		if end >= 0 {
			line = text[at : at+end]
		}
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) <= 3 {
			if m := run(trimmed, 0, c); m >= n && strings.TrimSpace(trimmed[m:]) == "" {
				if end < 0 {
					return len(text)
				}
				return at + end + 1
			}
		}
		if end < 0 {
			break
		}
		at += end + 1
	}
	return len(text)
}

// closingRun returns where the next run of exactly n backticks after from
// starts, or -1 when none does.
func closingRun(text string, from, n int) int {
	for j := from; j < len(text); {
		if text[j] != '`' {
			j++
			continue
		}
		m := run(text, j, '`')
		if m == n {
			return j
		}
		j += m
	}
	return -1
}
