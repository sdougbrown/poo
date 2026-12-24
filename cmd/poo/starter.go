package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/poo/config"
)

// The starter configuration is what `poo init` writes: three small files
// in the user config directory. Every opinion it holds lives here; the
// config package's defaults stay unopinionated.

const (
	postureBalanced = "balanced"
	postureCareful  = "careful"
	postureYolo     = "yolo"

	starterSettingsName = "settings.yaml"
	starterRolesName    = "roles.yaml"
	starterProfilesName = "profiles.yaml"
)

// starterLocal is a local OpenAI-compatible endpoint the operator named.
type starterLocal struct {
	baseURL      string
	apiKeyEnv    string
	modelID      string
	contextLimit int
}

// starter holds the answers the files are written from.
type starter struct {
	model   string
	decider string
	ui      string
	posture string
	bwrap   bool
	local   *starterLocal
	// claude is the claude-agent model id, empty for another source.
	claude string
}

type starterFile struct {
	name string
	body string
}

// quoted renders a string as a double-quoted YAML scalar.
func quoted(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// files renders the configuration. Settings come last, so a discovered
// settings file never names a companion that is not written yet.
func (s starter) files() []starterFile {
	return []starterFile{
		{starterRolesName, s.rolesYAML()},
		{starterProfilesName, starterProfiles},
		{starterSettingsName, s.settingsYAML()},
	}
}

const starterProfiles = `# Custom profiles layered on poo's built-ins (base, search, lite, code).
# Run one with ` + "`poo --profile coder`" + ` or set ` + "`profile: coder`" + ` in settings.yaml.
profiles:
  coder:
    base: code
    model_family: true
`

func (s starter) rolesYAML() string {
	var b strings.Builder
	b.WriteString("# Which model does which job. `poo roles` shows how these resolve.\n")
	b.WriteString("roles:\n")
	fmt.Fprintf(&b, "  chat: %s\n", quoted(s.model))
	if s.decider != "" {
		fmt.Fprintf(&b, "  decider: %s\n", quoted(s.decider))
	} else {
		b.WriteString("  # decider: <model>      # answers permission asks; needs a decision-capable model\n")
	}
	b.WriteString("  # compaction: <model>   # summarizes long sessions; defaults to chat\n")
	b.WriteString("  # embed: <model>        # ranks codegraph semantic search\n")
	b.WriteString("\n# Pin a model or reasoning level for one profile:\n")
	b.WriteString("# profiles:\n")
	b.WriteString("#   coder: { roles: { chat: <model> }, reasoning: { chat: high } }\n")
	return b.String()
}

func (s starter) settingsYAML() string {
	var b strings.Builder
	b.WriteString("# poo settings, written by `poo init`. Every key: docs/reference/settings.md.\n")
	b.WriteString("version: 1\n\n")
	b.WriteString("# The interface a bare `poo` opens: tui (fullscreen) or repl (lines).\n")
	fmt.Fprintf(&b, "ui: %s\n", s.ui)
	b.WriteString("# The toolset and prompt a session starts with.\n")
	b.WriteString("profile: code\n")
	b.WriteString("# Models for each role, and your own profiles.\n")
	b.WriteString("roles_file: roles.yaml\n")
	b.WriteString("profiles_files: [profiles.yaml]\n")

	switch {
	case s.local != nil:
		b.WriteString("\n# Your local OpenAI-compatible server.\n")
		b.WriteString("endpoints:\n  local:\n")
		fmt.Fprintf(&b, "    endpoint: %s\n", quoted(s.local.baseURL))
		if s.local.apiKeyEnv != "" {
			b.WriteString("    # The environment variable that holds the key, not the key itself.\n")
			fmt.Fprintf(&b, "    api_key_env: %s\n", quoted(s.local.apiKeyEnv))
		}
		b.WriteString("models:\n")
		fmt.Fprintf(&b, "  %s:\n", quoted("local/"+s.local.modelID))
		b.WriteString("    endpoint: local\n")
		fmt.Fprintf(&b, "    model_id: %s\n", quoted(s.local.modelID))
		b.WriteString("    # The context window the server is configured for, in tokens.\n")
		fmt.Fprintf(&b, "    context_limit: %d\n", s.local.contextLimit)
	case s.claude != "":
		b.WriteString("\n# Model calls go through the Claude Code CLI and its own login.\n")
		b.WriteString("endpoints:\n  claude-agent:\n    command: claude\n")
		b.WriteString("models:\n")
		fmt.Fprintf(&b, "  %s:\n", quoted("claude-agent/"+s.claude))
		b.WriteString("    endpoint: claude-agent\n")
		fmt.Fprintf(&b, "    model_id: %s\n", quoted(s.claude))
		b.WriteString("    api: cli_agent\n")
		b.WriteString("    context_limit: 1000000\n")
		b.WriteString("    inputs: [text, image]\n")
		b.WriteString("    reasoning: { mode: effort }\n")
		b.WriteString("    reasoning_levels: [low, medium, high, xhigh, max]\n")
	}

	s.writePosture(&b)

	b.WriteString("\n# Long sessions replace old tool output with pointers to it.\n")
	b.WriteString("context: { strategy: pointer }\n")
	b.WriteString("# Offer the skills in ~/.agents/skills.\n")
	b.WriteString("skills: { default: true }\n\n")
	b.WriteString("session:\n")
	b.WriteString("  # Read the project's AGENTS.md (or CLAUDE.md) and your own instructions.\n")
	b.WriteString("  project_prompt: true\n")
	b.WriteString("  user_prompt: true\n")
	b.WriteString("  # What `poo sessions prune` keeps.\n")
	b.WriteString("  retention: { max_age_days: 30, max_sessions: 500 }\n")
	return b.String()
}

// writePosture writes the permission block, and the sandbox and path
// guards the careful posture adds.
//
// The asker chain is named only when there is a decider. Naming decide
// without a decider model stops a session from building. The binary's own
// chain covers the other case.
func (s starter) writePosture(b *strings.Builder) {
	switch s.posture {
	case postureCareful:
		b.WriteString("\n# Posture: careful. Ask before any side-effecting call no rule covers.\n")
	case postureYolo:
		b.WriteString("\n# Posture: yolo. Allow everything. For containers, VMs and full-trust work.\n")
	default:
		b.WriteString("\n# Posture: balanced. Normal edits and commands run; risky ones ask.\n")
	}
	b.WriteString("permission:\n")
	if s.decider != "" {
		b.WriteString("  # Who answers an ask: the decider model first, then you.\n")
		b.WriteString("  askers: [decide, wire]\n")
	}
	if s.posture == postureCareful {
		b.WriteString("  unmatched: ask\n")
		b.WriteString("  # The answer when nobody answers.\n")
		b.WriteString("  fallback: deny\n")
	} else {
		b.WriteString("  unmatched: allow\n")
	}
	b.WriteString("  # A model repeating the same call gets stopped and asked about.\n")
	b.WriteString("  doom_loop: { threshold: 3, near_threshold: 5, action: ask }\n")
	b.WriteString("  # First match wins.\n")
	b.WriteString("  rules:\n")
	b.WriteString("    - { class: read_only, action: allow }\n")
	if s.posture == postureBalanced {
		b.WriteString("    # A tripwire for common mistakes, not a security boundary.\n")
		b.WriteString("    - { tool: bash, command_contains: [\"rm -rf\", \"git push --force\"], action: ask }\n")
	}
	if s.posture != postureCareful {
		return
	}
	b.WriteString("\ntools:\n")
	b.WriteString("  # Paths the tools must not read or change.\n")
	// The sandbox searches every directory it mounts for each glob before
	// a command runs, so a glob rooted at / would search the system too.
	root := ""
	if s.bwrap {
		root = "~"
		b.WriteString("  # .env files are guarded under your home directory: the sandbox searches\n")
		b.WriteString("  # for them before each command, so a wider glob is slow.\n")
	}
	fmt.Fprintf(b, "  protected_paths: [\"~/.ssh\", \"~/.aws\", \"%[1]s/**/.env\", \"%[1]s/**/.env.*\"]\n", root)
	if s.bwrap {
		b.WriteString("  # Run bash inside a bubblewrap sandbox.\n")
		b.WriteString("  bash: { executor: bwrap }\n")
		b.WriteString("  bwrap:\n")
		b.WriteString("    network: true\n")
		b.WriteString("    ro_binds: [\"/usr\", \"/bin\", \"/lib\", \"/lib64\", \"/etc\"]\n")
	}
}

// starterCollisions returns the files in dir that init would overwrite or
// that discovery would read in place of the new settings.
func starterCollisions(dir string) ([]string, error) {
	names := append(config.SettingsFileNames(), starterRolesName, starterProfilesName)
	var found []string
	for _, name := range names {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); err == nil {
			found = append(found, path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return found, nil
}

func collisionError(found []string) error {
	return fmt.Errorf("%s already there: nothing was written. Remove or rename it, or run `poo init --force`", strings.Join(found, ", "))
}

// writeStarter writes the files into dir and returns their paths, plus the
// backup of a settings.json that would have shadowed the new settings.yaml.
// Without force no existing file is touched, and a failed write leaves
// none of the new ones behind. With force, settings.json is moved aside only
// after every starter file writes cleanly, so a partial write never strands
// the old settings in settings.json.bak.
func writeStarter(dir string, files []starterFile, force bool) (written []string, backup string, err error) {
	if !force {
		found, err := starterCollisions(dir)
		if err != nil {
			return nil, "", err
		}
		if len(found) > 0 {
			return nil, "", collisionError(found)
		}
	}
	// The credential store makes this directory its own when it writes,
	// and the settings sit beside the credential.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	for _, file := range files {
		path := filepath.Join(dir, file.name)
		if err := writeFile(path, file.body, flags); err != nil {
			if !force {
				for _, done := range written {
					_ = os.Remove(done)
				}
			}
			return nil, "", err
		}
		written = append(written, path)
	}
	if force {
		old := filepath.Join(dir, config.SettingsFileName)
		if _, err := os.Lstat(old); err == nil {
			backup = old + ".bak"
			if err := os.Rename(old, backup); err != nil {
				return nil, "", err
			}
		}
	}
	return written, backup, nil
}

var writeFileString = func(file *os.File, body string) (int, error) {
	return file.WriteString(body)
}

func writeFile(path, body string, flags int) error {
	file, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := writeFileString(file, body)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		if flags&os.O_EXCL != 0 {
			_ = os.Remove(path)
		}
		return err
	}
	return nil
}
