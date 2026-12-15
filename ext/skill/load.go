package skill

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// SkillFileName is the file a skill's directory holds.
const SkillFileName = "SKILL.md"

// frontMatter is the part of a skill's front matter the catalog reads.
type frontMatter struct {
	// Description is what the skill does, in the author's words.
	Description string `yaml:"description"`
	// DisableModelInvocation keeps the skill out of the model's
	// catalog: the person can still invoke it by name, and the model is
	// never told it exists.
	DisableModelInvocation bool `yaml:"disable-model-invocation"`
}

// Load reads the skills in the directories it is given, in order.
//
// Each directory is scanned for the skills it holds: one level of
// subdirectories, each with a SKILL.md. A path that is not a directory
// holds no skills and is not an error — the caller decides what a path
// that is not there means.
//
// A SKILL.md whose front matter names no description is not offered: a
// catalog line is the description, and a skill with none has nothing to
// say. A file that cannot be read, or whose front matter does not
// parse, is an error: the directory was offered on purpose.
func Load(dirs ...string) (*Set, error) {
	var found []Skill
	loaded := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("reading %s: %w", dir, err)
		}
		loaded = append(loaded, dir)
		for _, entry := range entries {
			// The entry is stat'd rather than asked whether it is a
			// directory: a skills directory shared across harnesses
			// holds links to the skills, not copies.
			path := filepath.Join(dir, entry.Name())
			info, err := os.Stat(path)
			if err != nil || !info.IsDir() {
				continue
			}
			skill, ok, err := read(path)
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, skill)
			}
		}
	}
	return newSet(found, loaded), nil
}

// read returns the skill a directory holds, and whether it holds one.
//
// A directory with no SKILL.md is not a skill: a skills directory is a
// place people also keep notes.
func read(dir string) (Skill, bool, error) {
	path := filepath.Join(dir, SkillFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Skill{}, false, nil
		}
		return Skill{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	front, ok, err := parseFrontMatter(data)
	if err != nil {
		return Skill{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	if !ok || strings.TrimSpace(front.Description) == "" {
		return Skill{}, false, nil
	}
	return Skill{
		Name:        dirName(dir),
		Description: oneLine(front.Description),
		Path:        path,
		Hidden:      front.DisableModelInvocation,
	}, true, nil
}

// parseFrontMatter reads the YAML between the leading --- markers.
//
// The second return value says the file carries front matter at all. A
// file with none is not a skill, and a file whose front matter does not
// parse is a skill that cannot be read.
//
// An opening marker with no closing one is no front matter rather than a
// broken skill: markdown opens with a horizontal rule often enough, and
// one stray file in a collection shared across harnesses is not worth
// failing a session over.
func parseFrontMatter(data []byte) (frontMatter, bool, error) {
	text, _, ok := splitFrontMatter(data)
	if !ok {
		return frontMatter{}, false, nil
	}
	var front frontMatter
	if err := yaml.Unmarshal([]byte(text), &front); err != nil {
		return frontMatter{}, false, fmt.Errorf("the front matter does not parse: %w", err)
	}
	return front, true, nil
}

// splitFrontMatter cuts a SKILL.md at its front matter's markers: the YAML
// between them, the guidance after the closing one, and whether the file
// carries front matter at all.
func splitFrontMatter(data []byte) (front, guidance string, ok bool) {
	text := string(data)
	if !strings.HasPrefix(text, "---") {
		return "", "", false
	}
	rest := strings.TrimPrefix(text, "---")
	rest = strings.TrimPrefix(rest, "\r")
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", "", false
	}
	// The closing marker's line ends where the guidance begins.
	_, after, _ := strings.Cut(rest[end+1:], "\n")
	return rest[:end], strings.TrimSpace(after), true
}

// oneLine collapses a description and prioritizes guidance within the catalog budget.
func oneLine(description string) string {
	const limit = 1024
	line := strings.Join(strings.Fields(description), " ")
	if len([]rune(line)) <= limit {
		return line
	}

	var sentences []string
	start := 0
	for i := 0; i < len(line); i++ {
		if line[i] != '.' && line[i] != '!' && line[i] != '?' {
			continue
		}
		if i+1 < len(line) && line[i+1] != ' ' {
			continue
		}
		// A lowercase letter after the stop continues the sentence, as
		// after "e.g.", unless it opens guidance.
		if i+2 < len(line) {
			rest := line[i+2:]
			if next, _ := utf8.DecodeRuneInString(rest); unicode.IsLower(next) && !strings.HasPrefix(rest, "use ") && !strings.HasPrefix(rest, "do not use") {
				continue
			}
		}
		sentences = append(sentences, strings.TrimSpace(line[start:i+1]))
		start = i + 1
	}
	if tail := strings.TrimSpace(line[start:]); tail != "" {
		sentences = append(sentences, tail)
	}

	selected := sentences[0]
	for _, sentence := range sentences[1:] {
		lower := strings.ToLower(sentence)
		if strings.HasPrefix(lower, "use when ") || strings.HasPrefix(lower, "use only when ") || strings.HasPrefix(lower, "use this when ") {
			selected += " " + sentence
		}
	}
	for _, sentence := range sentences[1:] {
		if strings.HasPrefix(strings.ToLower(sentence), "do not use") && len([]rune(selected))+1+len([]rune(sentence)) <= limit {
			selected += " " + sentence
		}
	}
	runes := []rune(selected)
	if len(runes) <= limit {
		return selected
	}
	cut := string(runes[:limit-1])
	if runes[limit-1] != ' ' {
		if i := strings.LastIndex(cut, " "); i > 0 {
			cut = cut[:i]
		}
	}
	cut = strings.TrimSpace(cut)
	return cut + "…"
}
