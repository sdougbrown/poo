---
title: Profiles & Prompts
description: Configure built-in and named profiles, profile layering, system prompt sections, user and project instructions, and prompt inspection.
---

# Profiles & Prompts

A profile defines the tool set, default permission stance, prompt guidance, and manifest defaults a session starts with. The system prompt is assembled from named markdown sections that can be overridden per profile, in settings, or via CLI flags.

## Built-in profiles

Select a profile with `--profile`, the top-level `profile` setting, or `session/create.profile` over the wire protocol. The default is `code`.

| Profile | Tools | Unmatched side-effecting calls | Notes |
| --- | --- | --- | --- |
| `base` | none | policy default | Minimal contract; useful for pure chat or as a base for custom profiles. |
| `search` | `read`, `grep`, `history`, `codegraph` | `allow` | Read-only exploration profile. |
| `sync` | `bash`, `read`, `grep`, `history`, `edit`, `write` | `allow` | Stripped-back synchronous baseline. Defaults `jobs.enabled`, `feeds.timer`, and `scripts.enabled` to `false`, and `permission.doom_loop.action` to `allow`. |
| `lite` | `bash`, `read`, `grep`, `history`, `edit`, `write` | `allow` | Leaner coding profile between `sync` and `code`. Omits `patch`, `fetch`, `codemode`, and `codegraph`. Ships its own concise `profile` section. |
| `code` | `bash`, `read`, `grep`, `history`, `edit`, `write`, `patch`, `fetch`, `codemode`, `codegraph` | `allow` | Default profile. Ships coding-agent guidance in its `profile` section. |

Additional tools are attached automatically when enabled:

- The core adds `jobs` when background jobs or feeds are active, and `feeds` when feeds or the built-in timer feed are enabled.
- The core adds `scripts` when `bash` or `codemode` is offered and `scripts.enabled` is not `false`.
- `finish` is added when `finish.schema_file` is configured.

## Visibility by profile

To share activity with a local dashboard, enable the [observer stream](/extending/wire-protocol#observer-stream) for a named profile in `settings.yaml`:

```yaml
profiles:
  work:
    base: code
    observe: {enabled: true}
  private:
    base: work
    observe: {enabled: false}
```

Here, `work` shares activity. `private` inherits the tools from `work` but stays hidden.

Set `observe.enabled: true` at the top level to share all profiles unless they opt out.
When you reopen a session, poo checks visibility for the profile on record.

## Disabling tools globally

Use `tools.disabled` to strip tools from every profile a settings file runs under:

```yaml
tools:
  disabled: [codemode, fetch]
```

- Naming a tool the active profile does not offer is ignored.
- Naming a tool the binary does not link, or a core-managed tool (`jobs`, `finish`), is an error.
- Disabling every tool a selected profile offers is an error, and such a profile is omitted from the binary's profile list.

## Named profiles

Define custom profiles under `profiles` in your settings file, then select them by name anywhere a profile is accepted:

```yaml
profiles:
  reviewer:
    base: code
    prompt_file: prompts/reviewer.md
    prompt_append: Focus on correctness and regressions.
    model_family: true
    feeds: [apron-room]
    feeds_defaults: false
    cli_registry_defaults: false
    mcp_defaults: false
    mcp_servers: [github]
    hooks: [pre-push-gofmt]
    permission:
      unmatched: ask
      rules:
        - tool: fetch
          command_prefix: "docs.example.com"
          action: allow
    tools:
      disabled: [edit, write, bash, codemode]
```

### Profile fields

| Field | Type | Behavior |
| --- | --- | --- |
| `base` | string | Required. Names a built-in linked profile or another defined profile. |
| `prompt_file` | string | Absolute path, `~/...`, or path relative to the settings file (or profiles file). Read when opening a new session, not when listing profiles. Replaces the `profile` prompt section without replacing `base` or tool sections. |
| `prompt_append` | string | Inline text appended to the `profile` section after the base's prose (or after `prompt_file` if both are set). Mutually exclusive with `prompt_append_file`. |
| `prompt_append_file` | string | File form of `prompt_append`, resolved against the same directory as `prompt_file`. Mutually exclusive with `prompt_append`. |
| `system_prompt.sections` | map of strings | Replaces named prompt sections or adds custom sections. Each entry overrides the same key inherited from the base profile. |
| `model_family` | bool | Off unless set to `true`. Enables the `family` prompt section keyed by the chat model's `prompt_variant` (ships `gpt-5.6`, `gpt-6`, and `gpt-6.2`). An unknown or unset variant leaves the prompt unchanged. |
| `feeds` | list of strings | Feed manifest names this profile declares it needs as model feeds; adds to the base's feeds (deduplicated). This is a presence assertion over model feeds, not a filter: `feeds.paths` still controls which feeds load, and every loaded feed runs. A declared feed with no loaded model feed is skipped with a warning. A loaded state or view feed does not count. |
| `feeds_defaults` | bool | Overrides `feeds.defaults` for sessions under this profile. Omitting it keeps the top-level setting. |
| `feeds_timer` | bool | Overrides `feeds.timer` for sessions under this profile. Omitting it inherits the nearest ancestor, then `feeds.timer`, then the linked profile default. |
| `skills_defaults` | bool | Overrides the settings' own skills catalog (`skills.default` / `skills.user_path`) for sessions under this profile: `false` drops it, `true` restores it when a base profile suppressed it. The settings' global `skills.paths` load whatever the word says. Omitting it keeps the top-level setting. |
| `user_prompt` | bool | Overrides the operator's instructions (`session.user_prompt` / `session.user_prompt_file`) for sessions under this profile: `false` drops the prompt's `user` section, `true` restores it when a base profile suppressed it. An explicit `--user-prompt-file` still wins. Omitting it keeps the top-level setting. |
| `cli_registry_defaults` | bool | Overrides `cli_registry.defaults` for sessions under this profile. Omitting it keeps the top-level setting. |
| `cli_registry_paths` | list of strings | Extra [CLI registry](/capabilities/cli-registry) manifest paths for this profile. Adds to the base chain and `cli_registry.paths` (deduplicated, first-appearance order). Resolved like `cli_registry.paths` (`~/` under home, relative paths against the working directory). |
| `feeds_paths` | list of strings | Extra [feed](/capabilities/feeds-and-daemon) manifest paths for this profile, inherited and resolved like `cli_registry_paths`. Trusted for view-targeted feeds like `feeds.paths`. |
| `cli_registry_commands` | list of argv lists | Commands whose stdout is this profile's registry manifests. Omitting it inherits the base chain's list, then `cli_registry.commands`. An explicit `[]` runs none; a list replaces the inherited one whole. |
| `feeds_commands` | list of argv lists | Commands whose stdout is this profile's feed manifests, inherited and replaced like `cli_registry_commands`. |
| `mcp_defaults` | bool | Overrides `mcp.defaults` for sessions under this profile. Omitting it keeps the top-level setting. |
| `mcp_servers` | list of strings | [MCP servers](/capabilities/mcp-servers) this profile's sessions start, by server name; adds to the base's selection (deduplicated, first-appearance order). `mcp.paths` still controls which manifests load; a selected server that is not loaded is skipped with a warning, and no server starts without a selection. |
| `hooks` | list of strings | [Decision hooks](/capabilities/decision-hooks) this profile runs, by name; adds to the base's chain (deduplicated, first-appearance order). A name the settings do not declare fails the build. |
| `hooks_disabled` | list of strings | Hook names dropped from this profile's chain, including ones the base runs. A name the profile both runs and turns off fails the build. |
| `permission.unmatched` | string | Action for a side-effecting call that no rule matches: `allow`, `ask`, or `deny`. Uses the nearest defining profile, then the top-level setting, then the linked profile's default. |
| `permission.rules` | list of objects | [Permission rules](/operations/permissions-and-safety) for this profile. The list replaces the inherited one whole. An explicit `[]` clears it; rules never concatenate. |
| `permission.doom_loop` | object | Overrides `threshold`, `near_threshold`, and `action` field by field. Omitted fields inherit from the nearest ancestor, top-level settings, then the linked profile default. |
| `jobs` | object | Overrides `enabled`, `auto_background_s`, `background_shorthand`, and `wait_guard` field by field for this profile. |
| `scripts.enabled` | bool | Overrides `scripts.enabled` for this profile. Setting `false` omits the `scripts` tool and saved-script bash guidance. |
| `tools.disabled` | list of strings | Tool exclusions added on top of global `tools.disabled`. Exclusions do not alter [permission rules](/operations/permissions-and-safety) or sandbox the remaining tools. |

The hooks chain grows down the inheritance line: a profile runs its base's hooks, then its own, and `hooks_disabled` removes names at any depth. Any profile with active hooks requires `roles.decider`, because every hook queries the decision model.

### Profile permissions

`permission.unmatched`, `permission.rules`, and `permission.doom_loop` inherit from the nearest defining profile, then from the top-level `permission` settings. If neither sets `unmatched` or `doom_loop.action`, the linked profile supplies its default. A profile's rules replace the entire inherited list. Top-level rules do not apply if a profile lists its own rules, even `[]`.

```yaml
permission:
  rules:
    - class: read_only
      action: allow

profiles:
  reviewer:
    base: code
    permission:
      unmatched: ask
      rules:
        - tool: fetch
          command_prefix: "docs.example.com"
          action: allow
```

In the example, `reviewer` starts with its own two-field policy. It does not inherit the top-level read-only rule. The asker chain, fallback, executor, and protected paths stay global; unmatched action, rules, and doom-loop controls are profile-scoped. `--permission-unmatched` still overrides the profile's action.

### Roles by profile

A [launch-time roles file](/configuration/models-and-catalog#launch-time-roles-file) can assign role models and chat reasoning to one exact profile name. Its `profiles.<name>` entry applies only when `<name>` is the active profile. Profile inheritance adds no roles file entries, and inline `profiles` definitions carry no roles of their own.

## Layering with `profiles_files`

To keep large profile definitions out of your main settings file, move them into separate files listed under `profiles_files`:

```yaml
profiles_files:
  - profiles.yaml
  - team/profiles.yaml
```

Each file uses the same vocabulary under a top-level `profiles` key:

```yaml
profiles:
  slim:
    base: code
    feeds_defaults: false
    cli_registry_defaults: false
    mcp_defaults: false
```

- **Format:** Determined by file extension — YAML (`.yaml` / `.yml`) or JSON (`.json`).
- **Strict validation:** Unknown keys, unreadable files, or a file declaring zero profiles fail the load.
- **Precedence:** The settings file's own `profiles` map wins over `profiles_files`. Within `profiles_files`, the first file that defines a profile name wins over later files.
- **Path resolution:** Relative entries in `profiles_files` resolve against the settings file's directory. Relative `prompt_file` and `prompt_append_file` paths inside a profiles file resolve against that profiles file's own directory, so a profiles file travels with its prompts.

## Interactive profiles (`interactive_profile`, `repl_profile`, `tui_profile`)

Three keys set the profile a new conversation runs under in the [REPL](/getting-started/repl) or the [TUI](/getting-started/tui) when the command line names no `--profile`:

- `interactive_profile` applies to both interfaces.
- `repl_profile` applies to the REPL only.
- `tui_profile` applies to the TUI only.

An interface reads its own key first, then `interactive_profile`, then falls back to `profile`. An empty value counts as unset.

```yaml
profile: code
interactive_profile: reviewer
# The TUI runs with more feeds than the REPL needs.
tui_profile: reviewer-feeds
```

- `poo run` and `poo serve` ignore all three keys. They use `--profile` or the top-level `profile` setting.
- The keys apply only when an interface starts a new conversation. A reopened session runs under the profile recorded in its session log.
- A [launch-time roles file](/configuration/models-and-catalog#launch-time-roles-file) entry for the chosen profile applies to that new conversation, because the interface launches its server with the profile.
- Each key must name a profile known to the binary.

## System prompt sections (`system_prompt`)

The system prompt is composed from named sections rendered in this order:

1. `persona` — single-line identity header
2. `base` — core operating contract
3. `profile` — active profile's instructions
4. `family` — model-family guidance (when `model_family: true`)
5. `tools` — per-tool sections (`tools.<name>`) in tool offer order
6. `catalog` — [CLI registry](/capabilities/cli-registry) catalog (when applicable)
7. `skills` — [skills](/capabilities/skills) catalog
8. `environment` — working directory, OS, and session date (`YYYY-MM-DD`)
9. `user` — operator instructions (`session.user_prompt` / `session.user_prompt_file`; a profile's `user_prompt: false` drops it)
10. `project` — project instructions (`session.project_prompt`)
11. Custom sections added via `system_prompt.sections`

Configure overrides under `system_prompt`:

```yaml
system_prompt:
  base_file: prompts/base.md
  append: Always cite file paths with line numbers.
  sections:
    style: Keep answers under five sentences.
  remove:
    - environment
```

| Field | Behavior |
| --- | --- |
| `base_file` | Replaces the `base` section with the file's contents. Relative paths resolve against the settings file; `~/` resolves under the home directory. Mutually exclusive with `replace`. CLI override: `--system-prompt`. |
| `replace` | Replaces the entire prompt with literal text, dropping the default sections. Mutually exclusive with `base_file`. |
| `append` | Appends text to the `base` section. CLI override: `--append-system-prompt` (prefix with `@` to read from a file). |
| `sections` | Map of `name: text` entries that replace an existing section or append a new custom section. |
| `remove` | List of section names to drop. Removing a section that is not present is a no-op. |

### Sections by profile

Use `system_prompt.sections` on a named profile to change its prompt without changing other profiles. For example, `comma-colon` inherits from `comma` and sets its own `persona` section:

```yaml
profiles:
  comma:
    base: code
  comma-colon:
    base: comma
    system_prompt:
      sections:
        persona: "You are Colon, a Comma persona on Slack."
```

Profiles inherit sections by name. The child wins for any key it sets. Top-level `system_prompt` overrides profile sections, and CLI flags keep their existing precedence.

Setting `sections.profile` on the profile or at the top level skips all inherited and local `prompt_file`, `prompt_append`, and `prompt_append_file` sources. Top-level `system_prompt.remove: [profile]` and `system_prompt.replace` also skip those sources. A resumed session keeps the prompt recorded in its log once it has run.

For embedding-level prompt customization with Go `fs.FS`, see [Custom Tools & Prompts](/extending/custom-tools-and-prompts).

## Project and user instructions

### `session.project_prompt`

Enable per-project instructions with `session.project_prompt: true` (or `--project-prompt`):

```yaml
session:
  project_prompt: true
```

- Reads `AGENTS.md`, or `CLAUDE.md` if `AGENTS.md` is absent, from the session's working directory only — it never walks up to parent directories.
- Populates the `project` section and is read per session from that session's working directory.
- Capped at 64 KiB (`65536` bytes); longer files are truncated at a UTF-8 rune boundary with a truncation notice.
- A directory with neither file adds no section; an unreadable or non-regular file is an error.

### `session.user_prompt` and `session.user_prompt_file`

Add operator-level instructions that apply across projects to the `user` section:

```yaml
session:
  user_prompt: true
  # Or point to an explicit file (enables user instructions on its own):
  # user_prompt_file: ~/.config/poo/my-instructions.md
```

- Read once when building the runtime, not per session.
- `session.user_prompt: true` reads `AGENTS.md` from poo's platform config directory. If that default file does not exist, it is silently skipped.
- `session.user_prompt_file` (or `--user-prompt-file`) names an explicit file (supports `~/`) and enables user instructions without setting `session.user_prompt: true`. Because an explicit path is a promise, a missing file fails the build.
- Precedence: `--user-prompt-file` > `session.user_prompt_file` > `session.user_prompt`.
- A profile's `user_prompt: false` drops the section for sessions under it, unless the invocation named `--user-prompt-file`. A `user` section set through `system_prompt.sections` is not affected, and a settings file that names a missing `user_prompt_file` still fails at load, before any profile's word applies.

## Inspecting the rendered prompt

Run `poo prompt` to print the rendered system prompt for the binary's and profile's tools. By default, the preview omits session tools such as `jobs`, `feeds` and `scripts`. Use `--include-tools` to include their guidance and append the tool definitions as JSON. Use `--tools-only` for just the JSON.

```bash
poo prompt --profile code --project-prompt
```

Pass `--pretty` for human-readable output with `--- <section> ---` headers and a compact skill summary instead of the raw `<available_skills>` XML:

```bash
poo prompt --pretty --profile reviewer
```

`poo prompt` honors `--settings`, `--profile`, `--project-prompt`, `--user-prompt-file`, `--system-prompt`, and `--append-system-prompt`, and works without a configured chat model.
