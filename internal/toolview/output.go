package toolview

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/sdougbrown/poo/internal/sanitize"
)

var jsonString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// Pretty renders JSON fields on separate lines and shows the strings inside
// them as text rather than JSON escapes. Other output is only sanitized.
func Pretty(text string) string {
	header, body := SplitHandle(text)
	var indent bytes.Buffer
	if json.Indent(&indent, []byte(body), "", "  ") != nil {
		return sanitize.Text(text)
	}
	pretty := jsonString.ReplaceAllStringFunc(indent.String(), func(quoted string) string {
		var value string
		if json.Unmarshal([]byte(quoted), &value) != nil {
			return quoted
		}
		return `"` + value + `"`
	})
	if header != "" {
		pretty = header + "\n" + pretty
	}
	return sanitize.Text(pretty)
}

// SplitHandle separates the model-facing handle line, when present, from
// the observation below it.
func SplitHandle(text string) (handle, rest string) {
	line, body, found := strings.Cut(text, "\n")
	if !found || !strings.HasPrefix(line, "[") || !strings.HasSuffix(line, "]") || !strings.Contains(line, " · ") {
		return "", text
	}
	return line, body
}
