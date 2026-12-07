package mention_test

import (
	"slices"
	"testing"

	"github.com/sdougbrown/poo/skill/mention"
)

// TestFindReadsAWordAsAMention covers what counts as naming a skill: a whole
// word, hyphens and underscores joined to it, with a "/" that starts it; not a
// path's or a file's part, a quoted name, or a name in a code span or block.
func TestFindReadsAWordAsAMention(t *testing.T) {
	names := []string{"review", "code-review", "saddle-up"}
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"please review this", []string{"review"}},
		{"review.", []string{"review"}},
		{"(review), review: and review's notes", []string{"review", "review", "review"}},
		{"run code-review", []string{"code-review"}},
		{"a pre-review step and review_notes", nil},
		{"Review the diff", nil},
		{"then /saddle-up", []string{"saddle-up"}},
		{"see docs/review and ./review and ~/review", nil},
		{"open review/SKILL.md or review.md", nil},
		{"say \"review\", 'review', “review” or ‘review’", nil},
		{"say \"review it\"", []string{"review"}},
		{"`review` and ``a `review` b`` and review", []string{"review"}},
		{"an unclosed ` review", []string{"review"}},
		{"```go\nreview\n```\nreview", []string{"review"}},
		{"~~~\nreview\n~~~", nil},
		{"```\nan unclosed fence\nreview", nil},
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
// covers the name, and the "/" that starts it.
func TestFindSpansTheMentionsBytes(t *testing.T) {
	text := "/review — then review"
	got := mention.Find(text, []string{"review"})
	want := []mention.Span{{Name: "review", Start: 0, End: 7}, {Name: "review", Start: 17, End: 23}}
	if !slices.Equal(got, want) {
		t.Fatalf("the spans are %+v, want %+v", got, want)
	}
	for _, span := range got {
		if s := text[span.Start:span.End]; s != "/review" && s != "review" {
			t.Errorf("a span covers %q", s)
		}
	}
}
