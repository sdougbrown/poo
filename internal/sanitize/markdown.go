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
// Glamour renders references as literal text — its parser decodes none — so
// the pre-pass is defensive rather than the control: the controls are Text
// before the render and Rendered after it, which between them leave the
// render's own styling the only styling there is. The pass keeps a hostile
// reference from drawing as its raw digits, and holds if a renderer that
// does decode ever takes this source.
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
