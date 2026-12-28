---
title: Settings Discovery
description: How poo locates settings files, selects parsers, validates keys, and resolves relative paths.
---

# Settings Discovery

Poo loads the settings file you name, or merges your user settings with the project's. If discovery finds no file, poo runs on defaults that CLI flags can override.

For the full list of supported keys, see the [Settings Reference](/reference/settings).

## Discovery Order

An explicit path names the only file poo loads:

1. **CLI flag (`--settings <path>`)**: Uses the exact path given. If the file does not exist, poo fails immediately.
2. **Environment variable (`POO_SETTINGS`)**: Uses the exact path in `POO_SETTINGS`. If the file does not exist, poo fails immediately.

Neither one merges with any other file, so CI, evals, and tests read exactly what they name. To run a project file without your user settings, pass `--settings .poo/settings.yaml`.

Without either, poo looks in both of these places and [merges](#merging-user-and-project-settings) what it finds:

- **User config directories**:
  - **Linux**: `$XDG_CONFIG_HOME/poo` when set, otherwise `~/.config/poo`.
  - **macOS**: `~/Library/Application Support/poo` first, then `~/.config/poo`.
  - **Windows**: `%AppData%\poo`.
- **Project directory (`.poo/`)**: The nearest one holding a settings file. The walk starts in the working directory (or current directory when empty) and goes up to the filesystem root.

::: tip Explicit paths are promises
Missing files in `.poo/` or user config directories are skipped silently. A missing path passed via `--settings` or `POO_SETTINGS` always fails the command.
:::

## Merging User and Project Settings

The user file is the base and the project file goes over it. No trust prompt and no opt-out key exist.

Each file is read on its own first: legacy key aliases, unknown keys, and typos are reported against the file that wrote them. Each file's file-relative paths resolve against its own directory. Poo then merges the two and runs the schema and runtime checks on the result. So a project profile can use a user profile as its `base`, and a project role can name a user model.

| Setting | Merge rule |
|---|---|
| Single values and nested keys | The project's value wins for each key it writes, including `0`, `false`, and `""`. A key it omits, or sets to `null`, keeps the user's value. |
| Lists not named below (such as `permission.askers`) | The project's list replaces the user's. `permission.askers: []` means no askers. |
| `permission.rules` | Project rules go **before** user rules. The first match wins, so a project rule can override a user rule, and unmatched calls still reach the user's rules. |
| `tools.disabled`, `tools.protected_paths`, `tools.env.scrub`, `cli_registry.paths`, `feeds.paths`, `mcp.paths`, `lsp.paths`, `skills.paths`, `system_prompt.remove` | Project items are appended to user items, and exact duplicates are dropped. |
| `endpoints`, `models`, `roles`, `profiles`, `hooks`, `sampling`, `tools.env.set`, `system_prompt.sections` | Merged by name. A project entry replaces the whole user entry of the same name. |

Three pairs are mutually exclusive: `auth_file` and `pi_auth_file`, `skills.default` and `skills.user_path`, and `system_prompt.base_file` and `system_prompt.replace`. When the project sets one side, the user's other side is dropped.

Companion files layer too:

- **Profiles and hooks**: For one name, project inline beats project `*_files`, which beats user inline, which beats user `*_files`.
- **Models files**: Built-in providers come first, then the user's `models_file` (or sibling `models.yaml`/`models.json`), then the project's. Inline `endpoints` and `models` go on top. A literal key from a pi models file is dropped when a later file declares that endpoint differently.
- **Credential file**: A named `auth_file` or `pi_auth_file` wins. Otherwise, a credential file beside the project's models file wins. Otherwise, the user's setup still answers, so declaring a model in a project does not sign you out.
- **Roles**: User inline, then the user's `roles_file`, then project inline, then the project's `roles_file`. `--roles-file` replaces the settings' `roles_file` layers, and `--model` and `--reasoning-effort` apply last.

`version` must be `1` in any file that writes it.

## File Extension Priority & Formats

Inside each searched directory, poo looks for these filenames in order:

1. `settings.json`
2. `settings.yaml`
3. `settings.yml`
4. `settings.toml`

The first regular file found wins. A `settings.json` in the same directory shadows `settings.yaml`, `settings.yml`, and `settings.toml`.

The file extension selects the parser:

| Extension | Parser |
|---|---|
| `.yaml`, `.yml` | YAML |
| `.toml` | TOML |
| `.json` (or any other / no extension) | JSON |

All three formats normalize to the same canonical JSON representation before decoding, so keys, types, and validation rules behave identically across JSON, YAML, and TOML.

YAML scalar keys are read as their text. An unquoted `true:` or `false:` and an unquoted integer key such as `0:` become the strings `"true"`, `"false"`, and `"0"`. A key written either way names the same setting. Two keys in one mapping that spell the same text, such as `True:` and `"true":`, are refused. The normalization applies to every settings YAML file, hooks included.

## Unknown-Key Handling

A key poo does not know is not a failure, so a settings file a newer release wrote still loads on an older binary. The decode walks the document against the settings schema:

- **Known keys** are checked strictly. A key with the wrong value type fails the load, and the schema and runtime checks below still apply to every known key.
- **A likely typo** fails the load and names the nearest known key. A key of four or more characters is a typo when two edits or fewer separate it from a known key on the same struct. Three characters need one edit. For example, `decider.timeot_s` fails next to `timeout_ms`.
- **Any other unknown key** is ignored. Poo records a warning on stderr: `settings: unknown key "tools.bash.detach" (ignored; upgrade poo or check spelling)`. Map keys of the operator's own—endpoint, model, role, profile, and hook names, or the literal variables under `tools.env.set`—are never checked.

`--strict-settings` turns the warning back into a failure. Every key the settings do not know fails the load with the `unknown_field` error, whichever it reads as. Use it in CI or on a node where a drift between settings and binary should stop the run.

Validation runs in two stages after decoding:

1. **Schema rules** (`config/schema/settings.umpire.json`): Enforces required fields (`version: 1`), value ranges and enums, mutual exclusions (such as `skills.default` vs `skills.user_path`, and `system_prompt.base_file` vs `system_prompt.replace`), and cross-field dependencies (such as `permission.decide.*` requiring `roles.decider`).
2. **Runtime checks**: Validates role names, permission rule structure, asker names, protected path globs, engine-specific limits, and the existence of referenced files (`system_prompt.base_file`, `finish.schema_file`, `session.user_prompt_file`, `pi_auth_file`).

### Legacy Key Aliases

Three pre-v1 keys are still accepted and rewritten automatically when the current key name is absent:

| Legacy key | Current key | Scope |
|---|---|---|
| `cliregistry` | `cli_registry` | Any depth |
| `pi_models_file` | `models_file` | Any depth |
| `base_url` | `endpoint` | Entries inside `endpoints` only |

## Relative Path Resolution Rules

Absolute paths are always kept as-is. Leading `~` or `~/` expands to the current user's home directory (`$HOME`) across all path keys (`~user` is not expanded and is treated as a relative path).

Relative paths resolve against different base directories depending on the key:

### Resolved against the settings file's directory

These keys point to companion configuration files that travel with the settings file:

- `models_file`
- `roles_file`
- `auth_file`
- `pi_auth_file`
- `profiles_files`
- `system_prompt.base_file`
- `finish.schema_file`
- `profiles.<name>.prompt_file` (when declared inline in the settings file)
- `profiles.<name>.prompt_append_file` (when declared inline in the settings file)

When `config.Parse` parses a settings document in memory with no file path, relative paths in these keys stay relative to the working directory.

### Resolved against the declaring profiles file's directory

When a profile loads from an external file in `profiles_files`, these keys resolve against **that profiles file's directory** rather than the main settings directory:

- `profiles.<name>.prompt_file`
- `profiles.<name>.prompt_append_file`

### Resolved against the working directory

These keys point to project-scoped manifests and guidance directories:

- `cli_registry.paths`
- `feeds.paths`
- `mcp.paths`
- `skills.paths`

Leading `~` or `~/` in any of these lists resolves under the user's home directory instead of the working directory.

### Home expansion only (relative to process working directory)

These keys expand a leading `~` or `~/` and otherwise pass through relative to the process working directory:

- `session.dir` (defaults to `~/.local/state/poo/sessions`)
- `session.user_prompt_file`
- `skills.user_path`

### Default Companion File Discovery

When optional companion keys are omitted, poo checks beside the settings file or in the platform user config directory:

| Resource | Default behavior when omitted |
|---|---|
| `models_file` | Loads `models.yaml` or `models.json` beside the settings file (having both in the same directory is an error). |
| `auth_file` / `pi_auth_file` | Uses `auth.yaml` or `auth.json` beside the loaded `models_file`, or `auth.yaml` (falling back to legacy `auth.json`) in the user config directory. On macOS, an existing `~/.config/poo/auth.yaml` (or `auth.json`) stands in when the native `~/Library/Application Support/poo/` file is absent. |
| `cli_registry.defaults`, `feeds.defaults`, `mcp.defaults` | Enabled (`true`) by default; loads `cli-registry/`, `feeds/`, and `mcp/` from the user config directory (with `~/.config/poo/` fallback on macOS). |
| `session.user_prompt` | Reads `AGENTS.md` from the native user config directory (`~/Library/Application Support/poo` on macOS). |

### UI Plugin Discovery

The view host reads `*.star` UI plugins from `ui/` in the user config directory, at host start. On Linux that is `$XDG_CONFIG_HOME/poo/ui/`, with `~/.config/poo/ui/` as the fallback; on macOS the native directory, with `~/.config/poo/ui/` standing in when poo lives there. The directory, its builtins, and the faults a plugin can take are covered in [UI Plugins](/capabilities/ui-plugins).

### TUI Theme Discovery

Against a server with no view host, [the TUI](/getting-started/tui) reads an optional `theme.json` from the user config directory at startup. On Linux that is `$XDG_CONFIG_HOME/poo/theme.json`, with `~/.config/poo/` as the fallback. On macOS it is the native directory, with `~/.config/poo/theme.json` standing in when the native file is absent. A server with a view host draws the host's theme, and the TUI ignores the file.

The file is a JSON object. Except for `tool_marker` and `feed_marker`, each value names a color. A color is a 0–255 palette index or a `#rrggbb` string. Override a palette color to change all roles that inherit it. Override a role to change just that role and its descendants:

```json
{"green": 39, "tool_added": "#7a7a7a", "footer_cwd": 214}
```

Here `ok` inherits `green`, and `tool_success` inherits `ok`. The explicit `tool_added` color wins over `green`, regardless of key order. The directory changes independently of the branch.

See the [base theme](https://github.com/sdougbrown/poo/blob/main/client/base/theme.json) for roles with default colors. Entries with `index` and `rgb` define the palette. A role's `ref` names its default source. The `editor_*`, `transcript_*`, `markdown_*`, `tool_*` and `footer_*` roles control individual parts of the TUI.

You can also set the [tool marker and optional backgrounds](/capabilities/ui-plugins#tool-displays):

```json
{"tool_marker": "› ", "tool_input_bg": 235, "tool_output_bg": 234}
```

`feed_marker` sets the prefix for feed wakes. It defaults to `⇢ `, including the space. Set it to `""` to hide the prefix.

Only the base table defines references. Use concrete colors in your file or a [UI plugin](/capabilities/ui-plugins). An unknown token, a malformed color, or invalid JSON stops the TUI with an error that names the file.
