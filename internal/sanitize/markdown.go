package sanitize

import (
	"regexp"
	"strconv"
	"unicode"
)

// characterReference matches a numeric character reference, decimal or
// hexadecimal, in the lengths CommonMark decodes.
var characterReference = regexp.MustCompile(`&#(?:[xX]([0-9a-fA-F]{1,6})|([0-9]{1,7}));`)

// Markdown makes an untrusted markdown source safe to hand a renderer: every
// line goes through Line, and a numeric character reference that names a
// control becomes U+FFFD.
//
// A renderer decodes the references in its text nodes, so a source written
// &#27;[31m holds no escape for Line to strip and becomes one only in the
// render, where it reads as styling Rendered keeps. Replacing the reference
// before the render leaves the render's own styling the only styling there is.
func Markdown(source string) string {
	return characterReference.ReplaceAllStringFunc(Text(source), func(ref string) string {
		match := characterReference.FindStringSubmatch(ref)
		code, err := strconv.ParseInt(match[1], 16, 32)
		if match[1] == "" {
			code, err = strconv.ParseInt(match[2], 10, 32)
		}
		if err == nil && !unicode.IsControl(rune(code)) {
			return ref
		}
		return "\uFFFD"
	})
}
