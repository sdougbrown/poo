package viewhost

import (
	"strings"
	"testing"
	"unicode"

	san "github.com/sdougbrown/poo/internal/sanitize"
)

// TestTheChromeFilterMatchesTheDoors ties the two untrusted-text filters
// together: every sequence or control the doors' filter refuses, the
// chrome's refuses too, so a hardening fix to one names the other. The
// differences stay deliberate — the doors' filter expands tabs, and the
// chrome's drops them, since no state text the footer draws carries one.
func TestTheChromeFilterMatchesTheDoors(t *testing.T) {
	for _, in := range []string{
		"\x1b[31mred\x1b[0m",
		"\x1b]52;c;QUJD\x07clipboard",
		"\x1b]0;t\x1b\\done",
		"\xc2\x9b2Jcleared",
		"\xc2\x9d0;t\xc2\x9ctitled",
		"a\x07bell",
		"a\xc2\x9bb",
	} {
		host, doors := sanitize(in), san.Line(in)
		if strings.ContainsFunc(host, unicode.IsControl) || strings.ContainsFunc(doors, unicode.IsControl) {
			t.Errorf("a control survived on %q: chrome %q, doors %q", in, host, doors)
		}
		if !strings.Contains(in, "\t") && host != doors {
			t.Errorf("the filters disagree on %q: chrome %q, doors %q", in, host, doors)
		}
	}
}
