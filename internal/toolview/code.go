package toolview

import "strings"

// CodeBlock keeps source literal even when it contains Markdown fences.
func CodeBlock(source, language string) string {
	longest, run := 2, 0
	for _, r := range source {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	return fence + language + "\n" + source + "\n" + fence
}
