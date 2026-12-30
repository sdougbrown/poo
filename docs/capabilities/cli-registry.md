---
title: CLI Registry & Script Tools
description: Inject custom CLI commands and non-CLI JSON scripts into poo without building a custom Go binary.
---

# CLI Registry & Script Tools

You do not need to build a custom Go binary to give `poo` new tools. Drop a JSON manifest into `~/.config/poo/cli-registry/`, or point `cli_registry.paths` at a manifest directory. `poo` compiles the argument schema and validates calls before starting a process. It then runs the command through the session's executor, sandbox, permissions, and background jobs.

The manifest format is powered by `github.com/sdougbrown/cli-registry` (`poo/ext/cli` and `poo/tool/cliregistry`).

## Walkthrough: wrapping a CLI without recompiling

Suppose you have `writetighter` on `PATH` and want the model to lint prose with `writetighter lint`. Create a manifest at `~/.config/poo/cli-registry/writetighter.json`:

```json
{
  "version": 1,
  "tools": {
    "tighten-lint": {
      "description": "Run writetighter lint on a file or directory to catch prose issues.",
      "command": ["writetighter", "lint"],
      "inputSchema": {
        "type": "object",
        "properties": {
          "path": {
            "type": "string",
            "description": "File or directory to lint."
          },
          "kind": {
            "type": "string",
            "enum": ["pr", "plan", "doc", "commit"],
            "description": "Document kind for rule selection."
          }
        },
        "required": ["path"],
        "additionalProperties": false
      },
      "bindings": [
        {
          "property": "kind",
          "style": "space",
          "flag": "--kind"
        },
        {
          "property": "path",
          "style": "positional"
        }
      ],
      "output": {
        "mode": "raw"
      }
    }
  }
}
```

Start a session with a side-effecting profile (such as `code`):

- Because the manifest sits in `~/.config/poo/cli-registry/`, `poo` loads it automatically with no settings change.
- Because the catalog has 30 or fewer entries, `tighten-lint` is promoted to a direct tool: the model calls `tighten-lint({"path": "docs/README.md", "kind": "doc"})` directly.
- `poo` validates the arguments against `inputSchema` before spawning a process, builds `["writetighter", "lint", "--kind", "doc", "--", "docs/README.md"]`, and runs it through the session's executor.

::: tip Protecting flag-like values
Separate-value flag bindings (`style: "space"`) reject values that start with `-` at validation time so a model cannot inject extra flags. `equals` bindings (`--flag=value`) stay inside a single argv element, and `positional` bindings are separated with `--`.
:::

## Manifest discovery and `cli_registry.defaults`

`poo` loads manifests from three sources, in order:

1. **Default user directory**: `$XDG_CONFIG_HOME/poo/cli-registry/` (typically `~/.config/poo/cli-registry/`). A missing directory is ignored.
2. **Configured paths**: `cli_registry.paths` in settings, followed by `profiles.<name>.cli_registry_paths` (in base-chain order, deduplicated), plus `POO_CLI_REGISTRY_PATH` (OS path-list separated) or repeatable `--cli-registry-path` flags on `poo run`, `poo serve`, and `poo prompt`.
3. **Commands**: `cli_registry.commands`, one bare argv per entry. Each command prints a registry manifest in JSON when the session is built. A non-zero exit, or a manifest that does not load, fails the build and names the command.

Relative paths in `cli_registry.paths` resolve against the working directory; paths starting with `~/` resolve under the home directory. Duplicate tool names across two manifests fail the load and name both files.

```yaml
cli_registry:
  paths:
    - ./tools/registry
    - ~/shared-manifests/git.json
  commands:
    - [avenor, manifest, cli-registry, --bind-host=poo, --delegation]
  defaults: true   # default; set false to ignore ~/.config/poo/cli-registry/
```

To give one group of profiles extra manifests without exposing them to every profile, set `cli_registry_paths` on a profile. Those paths append to the base chain and `cli_registry.paths` (deduplicated) and resolve like `cli_registry.paths`. By contrast, a profile's own `cli_registry_commands` replaces the command list. An omitted key inherits the base chain's list, then `cli_registry.commands`; `[]` runs none. See [Manifests Reference](/reference/manifests#commands-as-manifest-sources).

To isolate a project, binary, or test from ambient user manifests, set `cli_registry.defaults: false`. A profile can override that setting with `cli_registry_defaults`:

```yaml
cli_registry:
  defaults: false

profiles:
  personal:
    base: code
    cli_registry_defaults: true
```

## Direct tools vs. `call_cli` (the 30-entry threshold)

How registered entries appear to the model depends on the catalog size after availability filtering:

| Catalog size | Tools offered | Prompt catalog section |
|---|---|---|
| `1` to `30` entries | One direct tool per entry (manifest name + `inputSchema`) | None (the tool list already carries every schema) |
| `> 30` entries | `call_cli` + `find_tool` | Search guidance pointing to `find_tool` |
| `> 30` entries with `find_tool` disabled | `call_cli` | Full catalog listing every entry and argument hint |

Both shapes execute through the exact same runner, executor, sandbox, timeout, environment resolution, and observation cap.

When behind `call_cli`, the model invokes an entry by name:

```json
{
  "command": "tighten-lint",
  "args": {
    "path": "docs/README.md",
    "kind": "doc"
  }
}
```

`find_tool` takes `{"intent": "..."}` and returns up to 8 matches with their argument schemas and dispatcher (`call_cli` or `call_mcp`). When a [decision model](/capabilities/decision-model) is configured, it asks one predicate question per entry. Without a decision model, or if the decider fails, it falls back to deterministic name, keyword, and regex matching.

### Collision behavior

Direct-tool promotion is **all or nothing**. The entire catalog stays behind `call_cli` instead of promoting if any of the following is true:

- The catalog has more than 30 entries.
- An entry uses a reserved name or shadows a tool the profile already offers. Reserved names include `jobs`, `feeds`, `finish`, `call_cli` and `find_tool`. The retired names `cancel_job` and `subscribe_feed` stay reserved for session replay.
- The profile explicitly names `call_cli` or `find_tool` itself.

::: info Reserved `background` argument
Direct tools support `background: true` by default. If a manifest's `inputSchema` already defines a property named `background`, that tool keeps its own argument and runs foreground-only rather than failing the session.
:::

### Declaring a background mode

A manifest entry may declare who decides whether a call becomes a [background job](/capabilities/tools-and-jobs): the model, always, or never.

```json
"avenor_await": {
  "command": ["avenor", "await", "--until=done", "--print-output", "--format=json", "--timeout=35m"],
  "background": "always"
}
```

| `background` | A call runs |
|---|---|
| `"allowed"` (default, and an absent field) | in the turn unless the model asks for `background: true` |
| `"always"` | as a job, every time; the call reports that it started, and its result arrives later as an input |
| `"never"` | in the turn, and the tool is offered no `background` argument |

`"always"` suits a command that hands work to something else and returns: a watcher, a long poll, a follow-up read. It takes the choice away from the model, so a tool the model should sometimes wait on declares `"allowed"`. A value the manifest misspells fails the load rather than falling back to the default.

The mode belongs to the entry, and poo applies it where the entry is offered as a tool of its own. An entry reached through `call_cli` keeps that tool's mode. The job decision is made per tool name, so `background: true` on a `call_cli` call runs the job whatever the named entry declares.

## Disabling the registry

To turn off the CLI registry for a session or profile without deleting manifests, disable `call_cli`:

```yaml
tools:
  disabled: [call_cli]
```

Disabling `call_cli` suppresses both direct-tool promotion and `call_cli` itself.

## Availability gating (`profile_side_effecting`)

Without availability rules, `poo` offers the registry only to side-effecting profiles (such as `code`, not `search`). This default protects read-only profiles because arbitrary CLI commands can modify state.

Each manifest can declare its own Umpire `availability` block to gate entries per profile. `poo` supplies one boolean condition:

- `profile_side_effecting` (`boolean`): `true` when the profile offers any side-effecting tool, `false` for read-only profiles.

Multiple manifests may each declare an `availability` block without conflict:

- Conflicting condition types for the same condition name across manifests fail the load.
- Declaring any condition other than `profile_side_effecting`, or declaring it as a type other than `boolean`, fails the build.
- Entries from manifests that declare no `availability` block stay side-effecting-only unless another manifest's rule targets them. Adding `availability` to one manifest never leaks ungated tools into read-only profiles.
- A manifest with only read-only tools can declare a conditions-only block (`"availability": {"conditions": {"profile_side_effecting": {"type": "boolean"}}}`) with no `rules`. Read-only profiles then receive its entries without affecting other manifests.
- Rules naming tools not loaded in the session (such as dynamic or supervisor-injected tools) are validated for syntax and condition declarations, then skipped.
- A rule in one manifest may target a loaded tool from another manifest. That target becomes gated, and multiple matching rules combine by logical AND.
- Profiles with no tools at all still receive no registry entries.

## Execution, environment, and permissions

Every registered command runs where `bash` runs:

- **Executor & sandbox**: Runs through the session's configured executor (local or [bubblewrap](/operations/sandbox)), in the session's working directory unless the manifest fixes a directory.
- **Environment**: Manifest `env` bindings accept literals, `env:NAME`, `env?:NAME`, and `session:id`. `env:NAME` reads from the session's scrubbed environment (failing if absent); `env?:NAME` forwards the variable when present and omits it when absent. A variable the scrub removed is unavailable to both. One that a `tools.env.passthrough` list excludes resolves only through a `tools.env.set` entry naming it. `session:id` resolves at call time to the session's ID and stays stable across resume. For a multi-tool manifest that uses `session:id` and `stdin`/`equals`/`positional` bindings, run `avenor manifest cli-registry --bind-host=poo --delegation`.
- **Permissions**: Registered tools are statically `side_effecting`. Behind `call_cli`, the primary argument is `command`, so [permission rules](/operations/permissions-and-safety) can match by command prefix. When promoted to direct tools, rules match by the tool's own name.
- **Background jobs**: Registered tools accept `background: true` and support `/bg` promotion in the REPL.
- **Operator slash commands**: A [UI plugin's](/capabilities/ui-plugins#slash-commands) slash command runs one registry entry the same way. The registry validates the arguments. The command runs in the session's directory, with its bindings and executor.

## Non-CLI JSON script tools

A registered tool does not have to wrap an existing CLI. Using a `json` stdin binding and `output.mode: "json"`, any script in any language becomes a typed tool:

```json
{
  "version": 1,
  "tools": {
    "sum_pair": {
      "description": "Sum a pair of numbers.",
      "command": ["python3", "fn_notes.py"],
      "inputSchema": {
        "type": "object",
        "properties": {
          "data": {
            "type": "object",
            "properties": {
              "a": { "type": "number" },
              "b": { "type": "number" }
            },
            "required": ["a", "b"],
            "additionalProperties": false
          }
        },
        "required": ["data"],
        "additionalProperties": false
      },
      "bindings": [
        {
          "property": "data",
          "style": "json"
        }
      ],
      "output": {
        "mode": "json"
      }
    }
  }
}
```

The contract is three rules:

1. **Stdin**: `style: "json"` serializes an object- or array-valued property as JSON onto the script's stdin. The bound property must be a concrete `object` or `array` in `inputSchema`, and a tool may have at most one `stdin` or `json` binding. An optional `flag` is emitted only when the property is present.
2. **Stdout**: `output.mode: "json"` parses the script's stdout as JSON and returns it directly as the tool result (bypassing the `bash` exit-code envelope). Any stderr written on a successful exit is appended after a newline.
3. **Errors**: A nonzero exit (outside `output.success_exit_codes`) returns a recoverable error envelope containing stdout, stderr, and the exit code.

::: warning `null` and over-cap JSON results
Two edge cases fall back to the standard exit-code envelope. This happens when stdout decodes to JSON `null`, or when the serialized result exceeds the observation cap. If a script can return an empty result, return an object such as `{"result": null}` instead of bare `null`.
:::

Non-CLI script tools join the exact same catalog, 30-entry promotion threshold, schema validation, permission policy (`side_effecting`), sandbox, and background job machinery as CLI entries. The `cli-registry` repository also ships a small Python helper (`helpers/python/poo_fn.py`) and runnable example (`examples/fn.json` + `examples/fn_notes.py`), though any executable that reads JSON from stdin and writes JSON to stdout works.

## Example: a scratch SQLite database

[`_examples/scratchdb/tools.json`](https://github.com/sdougbrown/poo/blob/main/_examples/scratchdb/tools.json) gives the model a SQLite database for its own working state, such as task status, notes, and claims on work. It needs no Go code: two entries wrap the `sqlite3` CLI.

- `scratch_query` opens the database read-only and prints rows as JSON. `scratch_exec` writes. Split tools let a [permission rule](/operations/permissions-and-safety) allow reads and ask about writes.
- The SQL arrives through a `stdin` binding, and the wrapper passes it to `sqlite3` as one argument. No shell parses it.
- The wrapper refuses SQL that starts with `.`, because `-safe` still allows the file-writing `.trace` and `.testcase` dot-commands.
- `sqlite3 -safe` (3.40.1 or later) refuses `ATTACH` and the file functions, so the tools reach only their own database.
- Each session gets its own file under `$XDG_STATE_HOME/poo/scratch/` (or `~/.local/state/poo/scratch/`), named by `session:id`. Setting `POO_SCRATCH_DB` points sessions at one shared file, so a parent and its children can share tables.

The state survives [compaction](/capabilities/compaction) because it lives outside the transcript. The model recovers its schema from `sqlite_master` instead of from memory.

::: warning Bind the directory under the sandbox
The [bubblewrap sandbox](/operations/sandbox) does not mount `$HOME`. A directory created there lives in the sandbox's own root and disappears when the command exits. The example therefore refuses to run when the scratch directory is missing rather than creating it. Create the directory once, and add it to `tools.bwrap.rw_binds` for a sandboxed session.
:::

See the [example README](https://github.com/sdougbrown/poo/blob/main/_examples/scratchdb/README.md) for setup.

## Related

- [MCP Servers](/capabilities/mcp-servers) — connect persistent stdio MCP servers and resource feeds
- [Built-in Tools & Jobs](/capabilities/tools-and-jobs) — built-in tools, observation caps, and background jobs
- [Manifests Reference](/reference/manifests) — full manifest schemas for CLI registry, feeds, and MCP
- [Build Your Own Binary](/extending/custom-binary) — when you actually want a custom Go binary with custom tools
