package skill_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sdougbrown/poo/ext/skill"
)

// writeSkill puts a SKILL.md in dir/name.
func writeSkill(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("making %s: %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(path, skill.SkillFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the skill: %v", err)
	}
}

// front returns a skill file with the given front matter.
func front(fields string) string {
	return "---\n" + fields + "---\n\nThe guidance.\n"
}

// TestLoadReadsTheSkillsInNameOrder covers the scan: each subdirectory
// with a SKILL.md is a skill, named by its directory, and the set is in
// name order whatever order the directories read in.
func TestLoadReadsTheSkillsInNameOrder(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "zeta", front("description: the last one\n"))
	writeSkill(t, dir, "alpha", front("description: the first one\n"))
	// A directory with no SKILL.md is not a skill.
	if err := os.MkdirAll(filepath.Join(dir, "notes"), 0o755); err != nil {
		t.Fatalf("making the notes directory: %v", err)
	}

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Skills()
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("the skills are %v, want alpha then zeta", got)
	}
	if got[0].Description != "the first one" {
		t.Errorf("alpha's description is %q", got[0].Description)
	}
	if !strings.HasSuffix(got[0].Path, filepath.Join("alpha", skill.SkillFileName)) {
		t.Errorf("alpha's path is %q", got[0].Path)
	}
}

// TestLoadHidesASkillTheModelMayNotInvoke covers `disable-model-invocation`:
// the skill stays the person's, and the model is never told it exists.
func TestLoadHidesASkillTheModelMayNotInvoke(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "hidden", front("description: a secret\ndisable-model-invocation: true\n"))
	writeSkill(t, dir, "shown", front("description: a public one\n"))

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	if got := set.Catalog(); len(got) != 1 || got[0].Name != "shown" {
		t.Errorf("the catalog is %v, want only shown", got)
	}
	if got := set.Skills(); len(got) != 2 || !got[0].Hidden || got[0].Name != "hidden" || got[1].Hidden {
		t.Errorf("the skills are %v, want hidden marked beside shown", got)
	}
	if section := set.Section(); strings.Contains(section, "a secret") {
		t.Errorf("the catalog names a skill the model may not invoke:\n%s", section)
	}
}

// TestLoadFollowsALinkToASkill covers a skills directory that holds
// links rather than copies, which is how one shared set serves several
// harnesses: the link is the skill.
func TestLoadFollowsALinkToASkill(t *testing.T) {
	shared := t.TempDir()
	writeSkill(t, shared, "review", front("description: Reviews a diff\n"))
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(shared, "review"), filepath.Join(dir, "review")); err != nil {
		t.Skipf("linking the skill: %v", err)
	}

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Skills()
	if len(got) != 1 || got[0].Name != "review" {
		t.Fatalf("the skills are %v, want the linked review", got)
	}
}

// TestLoadSkipsASkillWithNoDescription covers a SKILL.md that says
// nothing the catalog can print: it is not offered, and it is not an
// error either.
func TestLoadSkipsASkillWithNoDescription(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "empty", front("name: empty\n"))
	writeSkill(t, dir, "plain", "No front matter at all.\n")

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	if got := set.Len(); got != 0 {
		t.Errorf("the set holds %d skills, want none: %v", got, set.Skills())
	}
}

// TestLoadFailsOnFrontMatterThatDoesNotParse covers a directory offered
// on purpose whose file cannot be read for what it is.
func TestLoadFailsOnFrontMatterThatDoesNotParse(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "broken", "---\ndescription: [unclosed\n---\n")
	if _, err := skill.Load(dir); err == nil {
		t.Fatal("the load accepted front matter that does not parse")
	}

	unclosed := t.TempDir()
	writeSkill(t, unclosed, "open", "---\nA horizontal rule, and then prose.\n")
	set, err := skill.Load(unclosed)
	if err != nil {
		t.Fatalf("a file that opens with a rule failed the load: %v", err)
	}
	if got := set.Len(); got != 0 {
		t.Errorf("the set holds %d skills, want none: a file with no front matter is not a skill", got)
	}
}

// TestLoadShadowsANameTheEarlierDirectoryDefines covers the order the
// directories are read in: the first one offering a name wins, so a
// directory read first shadows the one behind it.
func TestLoadShadowsANameTheEarlierDirectoryDefines(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	writeSkill(t, first, "shared", front("description: the first copy\n"))
	writeSkill(t, second, "shared", front("description: the second copy\n"))

	set, err := skill.Load(first, second)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Skills()
	if len(got) != 1 || got[0].Description != "the first copy" {
		t.Errorf("the skills are %v, want the first copy alone", got)
	}
}

func TestLoadKeepsADescriptionToOneLine(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "long", front("description: >-\n  Does the first thing. Then it does the second thing, which\n  would be a second line and a second paragraph.\n"))

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Skills()
	if len(got) != 1 {
		t.Fatalf("the set holds %d skills, want one", len(got))
	}
	if got[0].Description != "Does the first thing. Then it does the second thing, which would be a second line and a second paragraph." {
		t.Errorf("the description is %q, want the whole collapsed description", got[0].Description)
	}
}

func TestLoadPreservesLongDescriptionGuidance(t *testing.T) {
	dir := t.TempDir()
	description := "Summarizes work. " + strings.Repeat("Other context ", 90) + ". use only when reviewing. USE THIS WHEN auditing. Do NOT use for writing."
	writeSkill(t, dir, "guidance", front("description: "+description+"\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := set.Skills()[0].Description
	want := "Summarizes work. use only when reviewing. USE THIS WHEN auditing. Do NOT use for writing."
	if got != want {
		t.Errorf("description = %q, want %q", got, want)
	}
}

func TestLoadPreservesDescriptionsAtRuneLimit(t *testing.T) {
	dir := t.TempDir()
	description := "Use when needed. " + strings.Repeat("界", 1007)
	writeSkill(t, dir, "boundary", front("description: "+description+"\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := set.Skills()[0].Description; got != description {
		t.Errorf("description at rune limit was shortened: %q", got)
	}
}

func TestLoadPrioritizesTriggersOverExclusions(t *testing.T) {
	dir := t.TempDir()
	trigger := "Use when " + strings.Repeat("review ", 140) + "needed."
	description := "Summarizes work. Do not use for writing. " + trigger + " " + strings.Repeat("Extra ", 100)
	writeSkill(t, dir, "priority", front("description: "+description+"\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := set.Skills()[0].Description
	if !strings.Contains(got, trigger) || strings.Contains(got, "Do not use") || strings.Contains(got, "Extra") {
		t.Errorf("description did not prioritize the trigger: %q", got)
	}
}

// TestLoadKeepsASentenceWholeAcrossAnAbbreviation covers the overflow
// split: a period inside a sentence, as in "e.g.", does not end it, so
// the exclusion keeps what it excludes.
func TestLoadKeepsASentenceWholeAcrossAnAbbreviation(t *testing.T) {
	dir := t.TempDir()
	exclusion := "Do not use for e.g. production deployments."
	description := "Summarizes work. " + strings.Repeat("Extra words here. ", 80) + "Use when reviewing. " + exclusion
	writeSkill(t, dir, "abbreviation", front("description: "+description+"\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := set.Skills()[0].Description; !strings.HasSuffix(got, exclusion) {
		t.Errorf("the exclusion was cut at the abbreviation: %q", got)
	}
}

// TestLoadSplitsSentencesAtEveryStop covers the overflow split's other
// stops: "!" and "?" end a sentence as "." does, and a lowercase word
// after one continues it.
func TestLoadSplitsSentencesAtEveryStop(t *testing.T) {
	dir := t.TempDir()
	description := "Summarizes work! " + strings.Repeat("Is this extra? ", 80) + "Use when asked what? or why. Do not use for writing! or editing."
	writeSkill(t, dir, "stops", front("description: "+description+"\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := "Summarizes work! Use when asked what? or why. Do not use for writing! or editing."
	if got := set.Skills()[0].Description; got != want {
		t.Errorf("description = %q, want %q", got, want)
	}
}

// TestLoadIgnoresADirectoryThatIsNotThere covers a path with nothing at
// it: the loader holds no skills for it and does not fail, because the
// caller decides what a missing directory means.
func TestLoadIgnoresADirectoryThatIsNotThere(t *testing.T) {
	set, err := skill.Load(filepath.Join(t.TempDir(), "absent"))
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	if got := set.Len(); got != 0 {
		t.Errorf("the set holds %d skills, want none", got)
	}
}

// TestLoadCutsALongSingleSentence covers the catalog's width: a
// description that is one long sentence is cut at a word, and the cut is
// marked.
func TestLoadCutsALongSingleSentence(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("word ", 250) + "final"
	writeSkill(t, dir, "wide", front("description: "+long+"\n"))

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Skills()
	if len(got) != 1 {
		t.Fatalf("the set holds %d skills, want one", len(got))
	}
	description := got[0].Description
	if !strings.HasSuffix(description, "\u2026") {
		t.Errorf("the cut description does not end with an ellipsis: %q", description)
	}
	// The last whole word within the budget ends at rune 1019.
	if runes := len([]rune(description)); runes != 1020 {
		t.Errorf("the description is %d runes, want 1020", runes)
	}
	// The cut lands on a word: no half word before the ellipsis.
	trimmed := strings.TrimSuffix(description, "\u2026")
	if strings.HasSuffix(trimmed, "wor") || !strings.HasSuffix(trimmed, "word") {
		t.Errorf("the cut landed inside a word: %q", description)
	}
}

// TestLoadCutsNonLatinTextWhereItCanBeRead covers a description whose
// characters take more than one byte: the cut lands on a character
// boundary, so the catalog never carries half a rune.
func TestLoadCutsNonLatinTextWhereItCanBeRead(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "wide", front("description: "+strings.Repeat("\u4e16", 1050)+"\n"))

	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Skills()
	if len(got) != 1 {
		t.Fatalf("the set holds %d skills, want one", len(got))
	}
	if !utf8.ValidString(got[0].Description) {
		t.Errorf("the description is not valid UTF-8: %q", got[0].Description)
	}
	// With no word to cut at, the cut fills the budget.
	if runes := len([]rune(got[0].Description)); runes != 1024 {
		t.Errorf("the description is %d runes, want 1024", runes)
	}
}

func TestSetSummaryRendersCompactListWithoutXML(t *testing.T) {
	var empty *skill.Set
	if got := empty.Summary(); got != "" {
		t.Errorf("nil Set.Summary() = %q, want empty", got)
	}

	dir := t.TempDir()
	writeSkill(t, dir, "alpha", front("description: Uses </skill> literally\n"))
	writeSkill(t, dir, "beta", front("description: Second skill\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got := set.Summary()
	if strings.Contains(got, "<available_skills>") || strings.Contains(got, "<location>") {
		t.Fatalf("Summary() kept XML tags:\n%s", got)
	}
	for _, want := range []string{
		"use that absolute path in tool calls.",
		"Available skills (2):",
		"- alpha: Uses </skill> literally",
		"- beta: Second skill",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Summary() missing %q:\n%s", want, got)
		}
	}
}

// TestExpandCarriesTheInvokedSkillsGuidance covers an invocation by name: the
// input keeps its words and gains the guidance past the front matter with the
// skill's directory, a name that only starts like a skill's is not one, and a
// skill whose file is gone refuses the input rather than reaching the model
// as a bare line.
func TestExpandCarriesTheInvokedSkillsGuidance(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "review", front("description: Reviews a diff\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	got, err := set.Expand("/review\nthe last commit")
	if err != nil {
		t.Fatalf("expanding: %v", err)
	}
	for _, want := range []string{"/review\nthe last commit\n\n<skill name=\"review\"", "against " + filepath.Join(dir, "review"), "The guidance.\n</skill>"} {
		if !strings.Contains(got, want) {
			t.Errorf("the expansion %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "description:") {
		t.Errorf("the expansion carries the front matter: %q", got)
	}
	for _, text := range []string{"/reviewer", "reviewer", "/"} {
		if got, err := set.Expand(text); err != nil || got != text {
			t.Errorf("%q expanded to %q, %v; want it as sent", text, got, err)
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, "review")); err != nil {
		t.Fatal(err)
	}
	if _, err := set.Expand("/review"); err == nil || !strings.Contains(err.Error(), "review") {
		t.Errorf("a skill whose file is gone expanded with %v, want a refusal naming it", err)
	}
}

// TestExpandPointsAtTheSkillsTheInputMentions covers a mention: a skill named
// anywhere in the input, hidden ones included, reaches the model as a link to
// its SKILL.md after the person's words, which stay as typed, and without its
// guidance; a quoted name and one in backticks stay literal; and a mention
// beside an invocation links the mentioned skill while the invoked one keeps
// its guidance and no link.
func TestExpandPointsAtTheSkillsTheInputMentions(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "review", front("description: Reviews a diff\n"))
	writeSkill(t, dir, "diff-review", front("description: Reviews a diff\n"))
	writeSkill(t, dir, "force-tags", front("description: Rewrites tags\ndisable-model-invocation: true\n"))
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading the skills: %v", err)
	}
	link := func(name string) string {
		return "- [" + name + "](" + filepath.Join(dir, name, skill.SkillFileName) + ")"
	}

	text := "run force-tags, then diff-review the diff"
	got, err := set.Expand(text)
	if err != nil {
		t.Fatalf("expanding: %v", err)
	}
	if !strings.HasPrefix(got, text+"\n\n<mentioned_skills>") {
		t.Errorf("the mention does not follow the words as typed: %q", got)
	}
	if first, second := strings.Index(got, link("force-tags")), strings.Index(got, link("diff-review")); first < 0 || second < first {
		t.Errorf("the note does not link both skills in the order named: %q", got)
	}
	if strings.Contains(got, "The guidance.") {
		t.Errorf("a mention carried the guidance: %q", got)
	}

	// A single plain word never mentions bare — a skill named "review"
	// rides in ordinary prose — and a quoted or fenced one stays literal.
	for _, text := range []string{
		"what does \"review\" do?",
		"what does 'review' do?",
		"what does `review` do?",
		"```\nreview\n```",
		"a plain review of the prose",
	} {
		if got, err := set.Expand(text); err != nil || got != text {
			t.Errorf("%q expanded to %q, %v; want it as sent", text, got, err)
		}
	}

	got, err = set.Expand("/review and force-tags")
	if err != nil {
		t.Fatalf("expanding: %v", err)
	}
	if !strings.Contains(got, "The guidance.\n</skill>") || !strings.Contains(got, link("force-tags")) || strings.Contains(got, link("diff-review")) {
		t.Errorf("an invocation beside a mention expanded to %q", got)
	}
	// A single plain word named with the slash mentions mid-sentence,
	// with its link.
	got, err = set.Expand("then /review the diff")
	if err != nil {
		t.Fatalf("expanding: %v", err)
	}
	if !strings.Contains(got, link("review")) {
		t.Errorf("a slash-named plain word did not link: %q", got)
	}
}
