package mention_test

import (
	"slices"
	"testing"

	"github.com/sdougbrown/poo/ext/skill/mention"
)

// TestFindReadsAWordAsAMention covers what counts as naming a skill: a whole
// word with hyphens or underscores joined to it mentions bare, a single plain
// word mentions only with a "/" that starts it; not a path's or a file's part,
// a quoted name, or a name in a code span or block.
func TestFindReadsAWordAsAMention(t *testing.T) {
	names := []string{"review", "code-review", "saddle-up", "how"}
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"please code-review this", []string{"code-review"}},
		{"code-review.", []string{"code-review"}},
		{"(code-review), code-review: and code-review's notes", []string{"code-review", "code-review", "code-review"}},
		{"how do I start", nil},
		{"/how do I start", []string{"how"}},
		{"a plain review of the prose", nil},
		{"/review the diff", []string{"review"}},
		{"run code-review", []string{"code-review"}},
		{"a pre-review step and review_notes", nil},
		{"Review the diff", nil},
		{"then /saddle-up", []string{"saddle-up"}},
		{"see docs/code-review and ./code-review and ~/code-review", nil},
		{"open code-review/SKILL.md or code-review.md", nil},
		{"say \"code-review\", 'code-review', “code-review” or ‘code-review’", nil},
		{"say \"code-review it\"", []string{"code-review"}},
		{"`code-review` and ``a `code-review` b`` and code-review", []string{"code-review"}},
		{"an unclosed ` code-review", []string{"code-review"}},
		{"```go\ncode-review\n```\ncode-review", []string{"code-review"}},
		{"~~~\ncode-review\n~~~", nil},
		{"```\nan unclosed fence\ncode-review", nil},
	} {
		var got []string
		for _, span := range mention.Find(tc.text, names) {
			got = append(got, span.Name)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q mentions %q, want %q", tc.text, got, tc.want)
		}
	}
}

// TestFindSpansTheMentionsBytes covers the offsets the draft marks: a span
// covers the "/" that starts a single plain word's mention, and the whole
// separated name when it mentions bare.
func TestFindSpansTheMentionsBytes(t *testing.T) {
	text := "/review — then code-review"
	got := mention.Find(text, []string{"review", "code-review"})
	want := []mention.Span{{Name: "review", Start: 0, End: 7}, {Name: "code-review", Start: 17, End: 28}}
	if !slices.Equal(got, want) {
		t.Fatalf("the spans are %+v, want %+v", got, want)
	}
	for _, span := range got {
		if s := text[span.Start:span.End]; s != "/review" && s != "code-review" {
			t.Errorf("a span covers %q", s)
		}
	}
}
