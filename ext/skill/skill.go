// Package skill discovers a person's skills and names them for the
// prompt.
//
// A skill is a directory holding a SKILL.md: a description of something
// the model can do, and the guidance for doing it. The person keeps
// them somewhere the session is told about, and the prompt names what
// exists so the model can read the one that fits.
//
// The prompt carries the catalog, not the guidance. A skill's body is a
// file the model reads with the read tool when the description matches
// the task, so a session offering thirty skills pays for thirty lines
// and no more.
//
// The package reads files and parses front matter: the standard library
// and the YAML decoder, and nothing else.
package skill

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/skill/mention"
)

// SectionName is the name of the prompt section that lists the skills.
const SectionName = "skills"

// DefaultDir is the directory a session reads a person's skills from
// when the settings ask for the default: the one the rest of the family
// keeps its skills in.
const DefaultDir = "~/.agents/skills"

// Skill is one skill the catalog names.
type Skill struct {
	// Name is the skill's name: the directory it lives in.
	Name string
	// Description is what the skill does, as its front matter says.
	Description string
	// Path is the SKILL.md the model reads for the guidance.
	Path string
	// Hidden keeps the skill out of the catalog — its front matter's
	// disable-model-invocation — so only the person's invocation by name
	// reaches it.
	Hidden bool
}

// Set is the skills one session offers, in name order.
type Set struct {
	skills []Skill
	dirs   []string
}

// Dirs returns the directories the set was read from, in the order it
// read them: the places a session tells its read tool it may look.
func (s *Set) Dirs() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.dirs...)
}

// Catalog returns the skills the prompt names, in name order: every skill
// but the hidden ones.
func (s *Set) Catalog() []Skill {
	var out []Skill
	for _, skill := range s.Skills() {
		if !skill.Hidden {
			out = append(out, skill)
		}
	}
	return out
}

// Len is how many skills the set holds.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.skills)
}

// Skills returns the skills, hidden ones included, in name order.
func (s *Set) Skills() []Skill {
	if s == nil {
		return nil
	}
	return append([]Skill(nil), s.skills...)
}

// Template returns the catalog's section of the system prompt as a
// template.
//
// The template renders with the set's data, so a prompt directory that
// replaces the section renders with it too.
func (s *Set) Template() *prompt.Template {
	return prompt.MustCompileTrimmed(SectionName, skillsText, func(prompt.Env) any {
		return skillsData{Skills: s.Catalog()}
	})
}

// Section renders the catalog's section of the system prompt.
func (s *Set) Section() string {
	return s.Template().Render(prompt.Env{})
}

// Summary renders the catalog's section for human reading, replacing the
// XML skill entries with a compact list of names and descriptions.
func (s *Set) Summary() string {
	skills := s.Catalog()
	if len(skills) == 0 {
		return ""
	}
	intro, _, _ := strings.Cut(skillsText, "<available_skills>")
	intro = strings.TrimSpace(intro)
	var b strings.Builder
	if intro != "" {
		b.WriteString(intro)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Available skills (%d):", len(skills))
	for _, sk := range skills {
		b.WriteByte('\n')
		if sk.Description != "" {
			fmt.Fprintf(&b, "- %s: %s", sk.Name, sk.Description)
		} else {
			fmt.Fprintf(&b, "- %s", sk.Name)
		}
	}
	return b.String()
}

//go:embed skills.md
var skillsText string

// skillsData is the data the catalog's section template renders with.
type skillsData struct {
	Skills []Skill
}

// Expand reads a person's input for the skills it names.
//
// An invocation — a "/" and a skill's name as the input's first word —
// returns the input with the skill's guidance after it: the SKILL.md's text
// past its front matter, with the directory its relative paths resolve
// against, so the model follows a skill it was never told about. A hidden
// skill expands the same way: the person named it.
//
// A mention of another skill's name anywhere in the input (see the mention
// package for what counts) adds a note after the input that links each
// mentioned skill's SKILL.md, so the model can read one that bears on the
// request rather than answer that it knows no such skill. The note leaves the
// person's words as they were typed: a link written into them would rewrite
// a code block or a path that happens to hold a name. An input that invokes
// and mentions nothing comes back as it was sent.
//
// An invoked skill's file is read at the invocation, so an edit to a skill
// reaches the next one; a file that can no longer be read refuses the input.
func (s *Set) Expand(text string) (string, error) {
	var b strings.Builder
	b.WriteString(text)
	skill, invoked := s.invoked(text)
	if invoked {
		data, err := os.ReadFile(skill.Path)
		if err != nil {
			return "", fmt.Errorf("the skill %s cannot be read: %w", skill.Name, err)
		}
		// A file edited out of its front matter since the load is still the
		// skill the person named: its whole text is the guidance.
		_, guidance, ok := splitFrontMatter(data)
		if !ok {
			guidance = strings.TrimSpace(string(data))
		}
		fmt.Fprintf(&b, "\n\n<skill name=%q location=%q>\n", skill.Name, skill.Path)
		fmt.Fprintf(&b, "The person invoked this skill by name for the request above. Follow its guidance. Resolve a relative path in it against %s, the skill's directory.\n\n", filepath.Dir(skill.Path))
		b.WriteString(guidance)
		b.WriteString("\n</skill>")
	}
	if mentioned := s.mentioned(text, skill.Name); len(mentioned) > 0 {
		b.WriteString("\n\n<mentioned_skills>\n")
		b.WriteString("The person's message above names these skills. A name is not an invocation: each line links the skill's SKILL.md, for you to read when the skill bears on the request.\n")
		for _, m := range mentioned {
			fmt.Fprintf(&b, "- [%s](%s)\n", m.Name, m.Path)
		}
		b.WriteString("</mentioned_skills>")
	}
	return b.String(), nil
}

// mentioned returns the skills an input mentions, in the order it first names
// them, but the one it invokes: that one's guidance is already there.
func (s *Set) mentioned(text, invoked string) []Skill {
	skills := s.Skills()
	byName := make(map[string]Skill, len(skills))
	names := make([]string, 0, len(skills))
	for _, skill := range skills {
		byName[skill.Name] = skill
		names = append(names, skill.Name)
	}
	var out []Skill
	seen := map[string]bool{invoked: true}
	for _, span := range mention.Find(text, names) {
		if !seen[span.Name] {
			seen[span.Name] = true
			out = append(out, byName[span.Name])
		}
	}
	return out
}

// invoked returns the skill an input names: its first word is "/" and the
// skill's name.
func (s *Set) invoked(text string) (Skill, bool) {
	word, ok := strings.CutPrefix(text, "/")
	if !ok {
		return Skill{}, false
	}
	if end := strings.IndexFunc(word, unicode.IsSpace); end >= 0 {
		word = word[:end]
	}
	for _, skill := range s.Skills() {
		if skill.Name == word {
			return skill, true
		}
	}
	return Skill{}, false
}

// newSet returns the set of the skills it is given, in name order.
//
// A name two directories define is the first one's, hidden or not — one
// name invokes one skill: the paths are read in the order the session
// offers them, so a directory read first shadows the one behind it.
func newSet(skills []Skill, dirs []string) *Set {
	seen := make(map[string]bool, len(skills))
	kept := make([]Skill, 0, len(skills))
	for _, s := range skills {
		if s.Name == "" || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		kept = append(kept, s)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Name < kept[j].Name })
	return &Set{skills: kept, dirs: append([]string(nil), dirs...)}
}

// dirName is the name a skill's directory gives it.
func dirName(path string) string {
	return strings.TrimSuffix(filepath.Base(path), string(filepath.Separator))
}
