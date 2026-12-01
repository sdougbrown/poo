package outline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/poo"
)

// dialectChoice is the grammar a header's outline runs under, and why.
type dialectChoice struct {
	grammar string
	reason  string
}

const (
	// maxDialectSiblings bounds the directory listing used for source evidence.
	maxDialectSiblings = 2000
)

// cppSyntax and cOnlySyntax are the tokens that settle a header no build description covers.
var (
	cppSyntax   = []string{"class ", "class\t", "template<", "template <", "namespace ", "public:", "private:", "protected:", "virtual ", "constexpr ", "noexcept", "using namespace ", "::", "std::", "nullptr", "operator "}
	cOnlySyntax = []string{"_Generic", "_Static_assert", "_Noreturn", "_Thread_local", "restrict"}
)

// resolveDialect picks C or C++ for a .h file and names the evidence it used.
//
// The order runs from the strongest evidence to the weakest: the caller's own choice, the project's build description, the header's own syntax, and the sources beside it. A header that both languages can parse gets the project's answer; only a header no evidence covers falls back to C++.
func resolveDialect(env poo.ToolEnv, q prepared, header []byte) (dialectChoice, error) {
	if q.dialect != "auto" {
		return dialectChoice{grammar: "." + q.dialect, reason: q.dialect + " as asked"}, nil
	}
	if choice, ok := buildDescriptionDialect(env, q.abs); ok {
		return choice, nil
	}
	text := string(header)
	cpp, c := containsAny(text, cppSyntax), containsAny(text, cOnlySyntax)
	switch {
	case cpp && !c:
		return dialectChoice{grammar: ".cpp", reason: "c++ syntax in the header"}, nil
	case c && !cpp:
		return dialectChoice{grammar: ".c", reason: "c syntax in the header"}, nil
	}
	if choice, ok := siblingDialect(q.abs); ok {
		return choice, nil
	}
	if cpp || c {
		return dialectChoice{grammar: ".cpp", reason: "c++ (ambiguous: both dialects appear)"}, nil
	}
	return dialectChoice{grammar: ".cpp", reason: "c++ (no evidence: assumed)"}, nil
}

// buildDescriptionDialect reads compile_commands.json, whose source list names the language the project builds.
func buildDescriptionDialect(env poo.ToolEnv, abs string) (dialectChoice, bool) {
	dir := filepath.Dir(abs)
	for {
		for _, name := range []string{"compile_commands.json", filepath.Join("build", "compile_commands.json")} {
			data, err := readSource(env, filepath.Join(dir, name))
			if err != nil {
				continue
			}
			var entries []struct {
				File string `json:"file"`
			}
			if json.Unmarshal(data, &entries) != nil || len(entries) == 0 {
				continue
			}
			var c, cpp int
			for _, entry := range entries {
				switch strings.ToLower(filepath.Ext(entry.File)) {
				case ".c":
					c++
				case ".cc", ".cpp", ".cxx", ".c++":
					cpp++
				}
			}
			switch {
			case cpp > 0 && cpp >= c:
				return dialectChoice{grammar: ".cpp", reason: "c++ from compile_commands.json"}, true
			case c > 0:
				return dialectChoice{grammar: ".c", reason: "c from compile_commands.json"}, true
			}
		}
		// A directory with no parent ends the walk: the separator check alone does not end it on a volume root, whose parent is itself under a different spelling than the separator.
		parent := filepath.Dir(dir)
		if parent == dir {
			return dialectChoice{}, false
		}
		dir = parent
	}
}

// siblingDialect reads the sources beside the header, which a project keeps in one language.
func siblingDialect(abs string) (dialectChoice, bool) {
	entries, err := os.ReadDir(filepath.Dir(abs))
	if err != nil {
		return dialectChoice{}, false
	}
	var c, cpp int
	for i, entry := range entries {
		if i >= maxDialectSiblings {
			break
		}
		if entry.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".c":
			c++
		case ".cc", ".cpp", ".cxx", ".c++", ".hpp", ".hxx", ".hh":
			cpp++
		}
	}
	switch {
	case cpp > 0 && cpp >= c:
		return dialectChoice{grammar: ".cpp", reason: "c++ from the sources beside it"}, true
	case c > 0:
		return dialectChoice{grammar: ".c", reason: "c from the sources beside it"}, true
	}
	return dialectChoice{}, false
}

func containsAny(text string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}
