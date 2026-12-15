---
title: Skills
description: Offer progressive-disclosure SKILL.md guidance directories without bloating the system prompt.
---

# Skills

Skills are reusable task instructions stored as `SKILL.md` files on disk. Instead of injecting every skill's full body into the system prompt, poo uses progressive disclosure. The prompt lists a compact catalog of skill names, one-line descriptions, and file paths. The model reads a skill's `SKILL.md` with `read` only when its description matches the task.

Offering thirty skills costs thirty catalog entries in the system prompt rather than thirty full documents.

## Directory layout and `SKILL.md` format

Each configured skills directory is scanned one level deep for subdirectories containing a `SKILL.md` file. Symlinks to directories are followed, so shared skill collections work without copying files.

```text
~/.agents/skills/
  release-checklist/
    SKILL.md
    scripts/check.sh
  sql-review/
    SKILL.md
```

A `SKILL.md` begins with YAML front matter delimited by `---`:

```markdown
---
description: Run the pre-release verification checklist before tagging a version.
---

# Release Checklist

1. Run `go test ./...` and confirm a clean working tree.
2. Check `./scripts/check.sh` against the target tag.
```

- **Skill name:** Derived from the subdirectory name (for example, `release-checklist`).
- **`description`:** Required for a skill to appear in the catalog. Whitespace is collapsed to one line, and descriptions of up to 1024 runes appear in full. Longer descriptions prioritize the first sentence, then `Use when`, `Use only when`, and `Use this when` sentences, then `Do NOT use` exclusions that fit. Matching is case-insensitive. If the first sentence and triggers exceed the limit, the catalog cuts them at a word and adds an ellipsis.
- **Relative references:** Skills can reference companion files such as `scripts/check.sh`. The prompt instructs the model to resolve relative paths against the skill's directory (the parent of `SKILL.md`).
- **Filtering and errors:**
  - A subdirectory without `SKILL.md`, without YAML front matter, or with an empty `description` is silently skipped.
  - A `SKILL.md` whose YAML front matter fails to parse causes the build to fail.
- **Name collisions:** Directories are scanned in order (`user_path` or `default` first, then `skills.paths`, then `POO_SKILLS_PATH`). When two directories define the same skill name, the first directory wins. The rendered catalog is sorted alphabetically by skill name.

## Configuration

Configure skill discovery under `skills` in your settings file:

```yaml
skills:
  default: true
  paths:
    - .agents/skills
    - ~/team-skills
```

| Field | Type | Behavior |
| --- | --- | --- |
| `skills.default` | bool | When `true`, loads skills from `~/.agents/skills`. If that directory does not exist, it is silently ignored. Mutually exclusive with `skills.user_path`. |
| `skills.user_path` | string | Path to your personal skills directory (supports `~/`). If the path is missing or not a directory, poo emits a warning and skips it. Mutually exclusive with `skills.default`. |
| `skills.paths` | list of strings | Additional skill directories, resolved relative to the working directory (or `~/`). Missing or non-directory paths are dropped with a warning rather than failing the build. |

You can also append skill directories via the `POO_SKILLS_PATH` environment variable (OS path-list separated).

Inspect the resulting `skills` prompt section with [`poo prompt --pretty`](/configuration/profiles-and-prompts#inspecting-the-rendered-prompt).

## Hiding a skill from model invocation

Set `disable-model-invocation: true` in a skill's front matter to keep it out of the model's `<available_skills>` catalog:

```markdown
---
description: Force-push and rewrite release tags after a botched publish.
disable-model-invocation: true
---
```

The model is never told the skill exists and will not proactively invoke it. You can still [invoke it by name](#invoking-a-skill-by-name).

A hidden skill still takes its name: when a hidden skill and a catalog skill share a name, the first directory still wins.

## Invoking a skill by name

Start a prompt with `/` and a skill's name to hand the model that skill's guidance:

```text
/release-checklist fix the tags
```

The session expands the invocation before the model reads it. The model receives your line, then the `SKILL.md` text after its front matter. A note tells the model to resolve relative paths against the skill's directory. The file is read at each invocation, so an edit reaches the next one. A skill whose file can no longer be read refuses the prompt.

Invocation works for every loaded skill, including hidden ones. A hidden skill reaches the model only through your invocation. A steer sent while a run works expands the same way. A `/` line that names no skill reaches the model as you typed it.

The expansion happens in the session, so the [TUI](/getting-started/tui#slash-commands), the [REPL](/getting-started/repl) and `poo run` all accept it. The session's `session/create` and `session/load` answers list each skill's name and description in `skills`, hidden ones included. The TUI completes `/` lines against that list.

The recorded message is what the model read: the line followed by the skill's text. A resumed transcript shows both.

## Mentioning a skill

A prompt that names a skill without invoking it gives the model a pointer, not the guidance. The session adds a note after your words that links each mentioned skill's `SKILL.md`, hidden skills included. The model reads a linked file when the skill bears on the request. Your words reach the model as you typed them.

A bare name mentions only when it carries a separator — `code-review`, `release_checklist`. A single plain word reads as the word itself, so a skill named `how` rides in ordinary prose. Name such a skill with the slash instead: `/how`, mid-sentence or at the start. A quoted or backticked name stays literal either way.

A mention is the skill's exact name as a whole word, and a hyphen belongs to the word, so `code-review` does not mention `review`. These stay literal and get no pointer:

- A name inside a path or a file name, such as `docs/review` or `review.md`.
- A quoted name, such as `"review"` or `'review'`.
- A name in backticks or in a fenced code block.

A `/name` later in the line is a mention too. A prompt can invoke one skill and mention another: the model gets the invoked skill's guidance and a link to the other. A steer is read the same way.

The [TUI](/getting-started/tui#slash-commands) underlines each mention in the draft, by the same rule.

## Interaction with restricted `read`

When `tools.read.restrict_to_working_dir: true` confines the `read` tool to the session's working directory (see [Permissions & Safety](/operations/permissions-and-safety)), skill files typically live outside that directory (such as `~/.agents/skills`).

poo automatically registers every loaded skill directory as an additional read root for the session's `read` tool:

- The model can read any `SKILL.md` and companion files inside loaded skill directories even when `read` is restricted to the working directory.
- This applies to every loaded directory, even when none of its skills appear in the catalog. Even if every skill sets `disable-model-invocation: true`, the directory stays readable so a user can direct the model to follow it.
- `tools.protected_paths` is still enforced and continues to block protected files.
