---
title: Manifests Reference
description: Side-by-side schema reference for feeds, cli_registry, mcp.json, and lsp.json manifests, XDG default directories, and profile interaction.
---

# Manifests Reference

`poo` loads four external manifest types: **feeds**, **CLI registry** (`cli_registry`), **MCP servers** (`mcp.json`), and **language servers** (`lsp.json`). All four share a discovery model and XDG default directories, while differing in format support, strictness, and how entries activate.

## Comparison

| Aspect | `feeds` | `cli_registry` | `mcp.json` (+ `poo` block) | `lsp.json` |
|---|---|---|---|---|
| **Purpose** | Long-lived event sources (`feed:<name>`) | Typed CLI and script tools (`call_cli`) | Stdio MCP servers (`call_mcp`) and MCP resource feeds | Language servers behind `codegraph`'s resolution |
| **Formats** | `.json`, `.yaml`, `.yml`, `.toml` | `.json`, `.yaml`, `.yml`, `.toml` | `.json` only (non-`.json` files skipped in dirs; rejected if named directly) | `.json` only (same rule) |
| **Top-level envelope** | `version: 1`, `feeds: {...}` | `version: 1`, `tools: {...}`, optional `availability` | `mcpServers: {...}`, optional `poo: {...}` | `servers: {...}` |
| **Unknown fields** | Rejected everywhere | Rejected everywhere | Ignored at top level and inside `mcpServers.<name>`; **rejected** inside `poo` | Rejected everywhere |
| **Duplicate keys** | Rejected | Rejected | Rejected everywhere in file | Rejected everywhere in file |
| **Duplicate names** | Load error (names both files) | Load error (names both files) | Load error (names both) | Load error (names both, or one extension twice) |
| **Default XDG directory** | `$XDG_CONFIG_HOME/poo/feeds/` | `$XDG_CONFIG_HOME/poo/cli-registry/` | `$XDG_CONFIG_HOME/poo/mcp/` | `$XDG_CONFIG_HOME/poo/lsp/` |
| **Settings keys** | `feeds.paths`, `feeds.commands`, `feeds.defaults` | `cli_registry.paths`, `cli_registry.commands`, `cli_registry.defaults` | `mcp.paths`, `mcp.defaults` | `lsp.paths`, `lsp.defaults` |
| **Profile override** | `profiles.<name>.feeds_paths`, `profiles.<name>.feeds_commands`, `profiles.<name>.feeds_defaults` | `profiles.<name>.cli_registry_paths`, `profiles.<name>.cli_registry_commands`, `profiles.<name>.cli_registry_defaults` | `profiles.<name>.mcp_defaults`, `profiles.<name>.mcp_servers` | `profiles.<name>.lsp_servers` |
| **Skills catalog** | `profiles.<name>.skills_defaults: false` turns the settings' own skills catalog (`skills.default` / `skills.user_path`) off for the profile; the settings' global `skills.paths` still load | | | |
| **Env var** | `POO_FEEDS_PATH` | `POO_CLI_REGISTRY_PATH` | `POO_MCP_PATH` | `POO_LSP_PATH` |
| **CLI flag (repeatable)** | `--feeds-path` | `--cli-registry-path` | `--mcp-path` | `--lsp-path` |
| **Activation** | Feeds start at once; `optional` via `feeds` with `action: "subscribe"` | Offered on profiles with a side-effecting tool (filtered by `availability`) | Started when named in `profiles.<name>.mcp_servers` | Started on the first `codegraph` call |

## Discovery and default XDG directories

For each manifest kind, `poo` discovers files from:

1. The default XDG directory (when defaults are enabled):
   - `$XDG_CONFIG_HOME/poo/feeds/`
   - `$XDG_CONFIG_HOME/poo/cli-registry/`
   - `$XDG_CONFIG_HOME/poo/mcp/`
2. Paths listed in `<kind>.paths` in settings, plus `profiles.<name>.<kind>_paths` for `feeds` and `cli_registry` (appended in base-chain order and deduplicated).
3. Paths from `POO_FEEDS_PATH`, `POO_CLI_REGISTRY_PATH`, or `POO_MCP_PATH` (OS path-list separated; scrubbed from child processes).
4. Repeatable CLI flags: `--feeds-path`, `--cli-registry-path`, `--mcp-path`.
5. Commands listed in `<kind>.commands` in settings. Only feeds and `cli_registry` take commands.

Discovery rules:

- A missing default XDG directory is ignored, not an error.
- Paths starting with `~/` resolve under the user's home directory. Relative paths resolve against the binary's working directory (where the process starts), not a per-session working directory.
- Every path may be a file or a directory. Discovered files are deduplicated and sorted deterministically.
- Loading is all-or-nothing: a schema error, duplicate name, or missing explicit path fails the build and names the offending file.

## Commands as manifest sources

A feed or registry manifest may also come from a command's standard output. The settings name one bare argv per entry under `<kind>.commands`.

```yaml
cli_registry:
  commands:
    - [avenor, manifest, cli-registry, --bind-host=poo, --delegation]
feeds:
  commands:
    - [avenor, manifest, feed, --bind-host=poo, --parent-broker-env]
```

A command runs once, when the session is built, in the order the settings name it. It runs beside the manifests the paths hold. Its output is a manifest in JSON, checked exactly as a file is. The same schema, reference rules and duplicate-name rule apply to every source. Standard input is not connected and the host environment is inherited. A command that runs past 30 seconds is stopped, and the build fails with the timeout.

A failure names the command by its own argv, as `command: <argv>`:

- A non-zero exit fails the build with the command's stderr.
- Output that is not a manifest fails the build.
- A name another source already defines fails the build and names both sources.

A command's manifest is only loaded. Nothing starts a feed early, and its `session:id`, `env:` and `scope:` references resolve when the session runs, as a file's do. See [Feed manifests](#feed-manifests).

A profile's list replaces the top-level one whole, the way permission rules do:

| Profile key | Effect |
|---|---|
| *(omitted)* | Inherits the nearest `base` that names one, then `<kind>.commands`. |
| `[]` | Runs no command. |
| A list | Replaces the inherited commands whole. |

## `*.defaults` and profile interaction

Whether a manifest kind's default XDG directory loads is decided by a two-level precedence chain:

1. **`profiles.<name>.<kind>_defaults`** (wins when set; inherited from the profile's `base` if omitted)
2. **`<kind>.defaults`** in top-level settings
3. **Default: `true`** (when neither is set)

```yaml
feeds:
  defaults: false        # off globally

profiles:
  worker:
    base: code
    feeds_defaults: true # re-enabled for this profile and its children
    cli_registry_defaults: false
    mcp_defaults: false
    mcp_servers: [avenor]
```

Two profile lists interact with manifests differently:

- **`profiles.<name>.mcp_servers`** is a **selection**: loading `mcp.json` only declares servers; a session starts only the servers named in its profile's `mcp_servers` (merged with `base`). An unknown server name emits a warning.
- **`profiles.<name>.feeds`** is a **presence assertion** over **model** feeds, not a filter. It declares feeds the profile expects to exist as model feeds, satisfied by a model-targeted feed manifest or an active MCP server's resource feed. A loaded state/view feed does not answer it. Missing names emit a warning; loaded feeds still run regardless of this list.

See [Profiles & Prompts](/configuration/profiles-and-prompts) for full profile inheritance rules.

---

## Feed manifests

Top-level envelope:

```json
{
  "version": 1,
  "feeds": {
    "<name>": {
      "description": "Short summary shown in the jobs prompt.",
      "command": ["my-watcher", "--stream"],
      "env": {
        "API_TOKEN": "env:API_TOKEN",
        "SESSION_ID": "session:id",
        "TARGET_URL": "scope:url",
        "MODE": "watch"
      },
      "restart": true,
      "on_idle": "wake",
      "max_pending": 16,
      "optional": true,
      "scope": {
        "url": {"type": "string", "pattern": "^https://"}
      },
      "filter": {
        "question": "Does this event require action?",
        "min_no_probability": 0.9
      }
    }
  }
}
```

### Feed entry fields

| Field | Type | Required | Description |
|---|---|---|---|
| `command` | `string[]` | Yes | Non-empty argv executed by the session's executor. |
| `description` | `string` | No | Description rendered in the jobs prompt (for model feeds). |
| `kind` | `"messages" \| "state"` | No | Default `"messages"`. Whether the feed emits messages or a current JSON state value. |
| `target` | `"model" \| "view" \| string[]` | No | Default `"model"`. Where output goes. v1 supports `messages` to `model` and `state` to `view`; other combinations are refused. |
| `env` | `map<string, string>` | No | Added on top of benign env vars. Values: literal, `env:NAME` (required, scrubbed host env), `env?:NAME` (optional, forwarded when present in scrubbed host env and omitted when absent), `session:id`, or `scope:NAME` (must match a declared `scope` field). |
| `restart` | `bool` | No | Default `false`. Restart with exponential backoff (`1s` to `60s`, reset after `60s` uptime). Ignored when suspended by a command filter fault. |
| `on_idle` | `"wake" \| "hold"` | No | Whether inputs wake an idle session. Defaults to `jobs.on_idle` (always-on) or `"hold"` (`optional: true`). Refused on `state` to `view` feeds. |
| `max_pending` | `int` (`>= 0`) | No | Maximum queued undelivered inputs before dropping oldest. `0` or omitted uses default `16`. Refused on `state` to `view` feeds. |
| `optional` | `bool` | No | Default `false`. When `true`, starts only via `feeds` with `action: "subscribe"`. Refused on `state` to `view` feeds. |
| `scope` | `map<string, ScopeField>` | No | Allowed only when `optional: true`. Keys match `^[a-z][a-z0-9_]*$`. Each value has `type: "string"` (required) and optional Go regex `pattern`. Refused on `state` to `view` feeds. |
| `filter` | `Filter` | No | Either a question filter or `{"command": [...]}`. Never both. Refused on `state` to `view` feeds. |
| `filter.question` | `string` | For question filters | Ask a question where yes means deliver. |
| `filter.min_no_probability` | `number` (`0.5 < p <= 1`) | For question filters | Drop threshold for a no answer. |
| `filter.data` | `string[]` | No | Top-level keys from the record's `data` to send to the decision model. An omitted or empty list sends none. Not accepted on command filters. |

Validation rules:

- `version` must be `1`.
- Feed names must match `^[a-z0-9][a-z0-9_-]*$` and cannot collide with another feed manifest or an MCP resource feed.
- Only `kind: "messages"` with `target: "model"` and `kind: "state"` with `target: "view"` are supported in v1; other combinations fail load with `"not supported yet"`.
- A `state` to `view` entry accepts only `command`, `env`, `description`, `restart`, `kind`, and `target`. Setting `optional`, `scope`, `filter`, `on_idle`, or `max_pending` fails load.
- View-targeted feeds load from `$XDG_CONFIG_HOME/poo/feeds/`, `feeds.paths`, and `profiles.<name>.feeds_paths`. View entries from commands or untrusted sources are skipped with a warning naming the source; model feeds still load.
- A `scope` block on a non-optional feed fails load.
- A `scope:NAME` reference in `env` must name a declared field in `scope`.

The name `timer` is reserved for the core's optional [timer feed](/capabilities/feeds-and-daemon#timer-feed-timer). A manifest feed or MCP resource feed **named** `timer` fails the build: one origin has to mean one feed.

For stdout line format, filter runtime behavior, and `feeds` with `action: "subscribe"`, see [Feeds & Daemon](/capabilities/feeds-and-daemon).

---

## CLI Registry manifests

CLI registry manifests are loaded by `github.com/sdougbrown/cli-registry` and exposed through `call_cli` (and `find_tool` when a decision model is active and the catalog exceeds 30 entries).

Top-level envelope:

```json
{
  "version": 1,
  "tools": {
    "<name>": {
      "description": "Wait for a child run to finish.",
      "command": ["avenor", "await", "--until=done", "--format=json"],
      "env": {
        "AVENOR_BIND_HOST": "poo",
        "AVENOR_BIND_SESSION": "session:id"
      },
      "timeout": "36m",
      "inputSchema": {
        "type": "object",
        "properties": {
          "target": {"type": "string", "description": "Child run ID or label."}
        },
        "required": ["target"],
        "additionalProperties": false
      },
      "bindings": [
        {"property": "target", "style": "positional"}
      ],
      "output": {
        "mode": "json",
        "success_exit_codes": [0, 10, 11, 12]
      }
    }
  }
}
```

### Tool entry fields

| Field | Type | Required | Description |
|---|---|---|---|
| `description` | `string` | Yes | Shown in the catalog prompt and `find_tool` results. |
| `command` | `string[]` | Yes | Base argv executed through the session's executor. |
| `env` | `map<string, string>` | No | Added on top of benign env vars. Supports literals, `env:NAME` (required, scrubbed host env), `env?:NAME` (optional, forwarded when present in scrubbed host env and omitted when absent), and `session:id`. |
| `timeout` | `string` | No | Go duration string (e.g. `"36m"`, `"30s"`) overriding default command timeout. |
| `inputSchema` | `object` | No | JSON Schema validating model arguments before spawning a process. |
| `bindings` | `Binding[]` | No | Maps `inputSchema` properties onto argv or stdin. Each entry names `property`, `style` (`positional`, `equals`, `stdin`, `json`, etc.), and optional `flag`. |
| `output` | `object` | No | `mode`: `"raw"`, `"json"`, or `"json-pointer"`. Optional `success_exit_codes` (`int[]`) treats listed exit codes as non-errors. |
| `background` | `string` | No | Who decides whether a call becomes a background job. `"allowed"` (default) lets the model ask with `background: true`; `"always"` runs every call as a job; `"never"` runs in the turn and offers no `background` argument. Any other value fails the load. See [CLI Registry & Script Tools](/capabilities/cli-registry#declaring-a-background-mode). |

An optional top-level `availability` block may declare Umpire v1 rules over load-time conditions to filter which entries a session offers. Each manifest owns its own block, so multiple manifests may declare `availability` independently. Conflicting condition types across manifests fail the load. Entries from manifests without an `availability` block remain ungated unless another manifest's rule targets them. Rules targeting tools not loaded in the session are validated and then skipped.

### Non-CLI script (`fn`) tools

A `cli_registry` entry can wrap a script with a pure JSON stdin/stdout contract:

```json
{
  "description": "Sum a pair",
  "command": ["python3", "fn_notes.py"],
  "bindings": [{"property": "data", "style": "json"}],
  "output": {"mode": "json"}
}
```

- `style: "json"` serializes a concrete `object` or `array` schema property to the script's stdin (a tool may have at most one `stdin` or `json` binding; `flag` is optional).
- `output.mode: "json"` returns stdout JSON directly as the tool result (nonzero exit is an error with stderr diagnostics).
- Edge case: a JSON `null` result falls back to the exit-code envelope; wrap nullable results in an object such as `{"result": null}`.

See [CLI Registry & Script Tools](/capabilities/cli-registry) for usage details.

---

## MCP manifests (`mcp.json` + `poo` block)

`mcp.json` uses the standard `mcpServers` format shared with Claude Code and other harnesses, plus an optional top-level `poo` block for resource feeds.

```json
{
  "mcpServers": {
    "avenor": {
      "command": "avenor",
      "args": ["mcp", "--bind-host", "poo", "--bind-session", "${session:id}"],
      "env": {
        "AVENOR_LOG": "${AVENOR_LOG:-info}"
      }
    }
  },
  "poo": {
    "servers": {
      "avenor": {
        "feeds": {
          "avenor-inbox": {
            "resource": "avenor://inbox",
            "on_idle": "wake",
            "description": "Messages from Avenor children.",
            "filter": {
              "command": ["jq", "-c", ".text | fromjson | .messages[]"]
            }
          }
        }
      }
    }
  }
}
```

### `mcpServers.<name>` fields

Server names must match `^[A-Za-z0-9_-]+$` and be unique across all loaded MCP manifests.

| Field | Type | Required | Description |
|---|---|---|---|
| `command` | `string` | Yes (for `stdio`) | Executable path or name (template string). |
| `args` | `string[]` | No | Command arguments (template strings). |
| `env` | `map<string, string>` | No | Environment variables (template strings), merged on top of the scrubbed host environment. An explicit `${NAME}` can re-inject a scrubbed variable. |
| `type` | `string` | No | Must be absent or `"stdio"` to launch. `"http"`, `"sse"`, and `"streamable-http"` are skipped with a warning; any other value fails load. |
| `url` | `string` | No | If set with no `type`, treated as `"http"` and skipped with a warning. |

Unknown top-level keys and unknown fields inside an `mcpServers` entry are ignored so one `mcp.json` works across harnesses.

### Launch-time templates

`command`, each element of `args`, and each value in `env` are parsed at load time and resolved when the server launches for a session:

| Syntax | Resolution |
|---|---|
| `${NAME}` | Host environment variable `NAME`. Launch fails if unset. |
| `${NAME:-default}` | Host environment variable `NAME`, or `default` if unset. |
| `${session:id}` | The session's native ID (preserved across resumes). |
| `$$` | Literal `$`. |

Load-time errors: unterminated `${`, empty variable name, a `:-default` on `${session:...}`, or any `session:` key other than `id`.

### The `poo` block

The top-level `poo` key is owned strictly by `poo`: any unknown field inside `poo` fails load.

Path: `poo.servers.<server>.feeds.<feed>`

| Field | Type | Required | Description |
|---|---|---|---|
| `resource` | `string` | Unless `channel` is `true` | MCP resource URI to subscribe to. Unique per server. |
| `channel` | `boolean` | No | Set `true` to receive Claude Channel notifications instead of subscribing to a resource. |
| `description` | `string` | No | Description rendered in the jobs prompt. |
| `on_idle` | `"wake" \| "hold"` | No | Idle delivery policy; inherits `jobs.on_idle` when omitted. |
| `filter` | `Filter` | No | Same `command` or `question` filter schema as [Feed manifests](#feed-manifests). |

Validation rules:

- `<server>` must be defined in the same file's `mcpServers` and use the `stdio` transport.
- `<feed>` must match `^[a-z0-9][a-z0-9_-]*$` and be unique across all MCP resource feeds and all loaded `feeds` manifests.
- Set exactly one source: a nonempty `resource` or `channel: true`.
- Two feeds on the same server cannot subscribe to the same `resource` URI.
- A server can declare at most one channel feed.

See [MCP Servers](/capabilities/mcp-servers) for startup timeouts, relaunch budgets, and `call_mcp`.

## Language-server manifests (`lsp.json`)

`lsp.json` is poo's own format: a top-level `servers` object keyed by server name, each entry naming the process to run and the file extensions it answers for. The servers back `codegraph`'s resolution. Nothing starts until a call needs one, and nothing resolves without a profile's `lsp_servers` selection.

`command` and each `args` element carry the same launch templates the MCP manifests do: `${NAME}`, `${NAME:-default}`, `${session:id}`, and `$$`. See [Launch-time templates](#launch-time-templates). The forms resolve when the server launches, never when the manifest loads.

```json
{
  "servers": {
    "pyright": {
      "command": "pyright-langserver",
      "args": ["--stdio"],
      "extensions": [".py", ".pyi"]
    }
  }
}
```

Path: `servers.<name>`

| Field | Type | Required | Description |
|---|---|---|---|
| `command` | `string` | Yes | The server process to run, resolved against the host environment. |
| `args` | `string[]` | No | The command's arguments, in order. |
| `extensions` | `string[]` | Yes | The file extensions the server answers for, each lowercased with its leading dot. One extension means one server: two claiming the same one fail the load. |

Validation rules:

- `<name>` must match `^[A-Za-z0-9_-]+$` and be unique across all files.
- Unknown fields fail the load everywhere. The file is poo's own shape, so an unknown key is a typo to name.
- `servers` must be present and hold at least one entry.

See [Language Servers](/capabilities/lsp-servers) for the resolution tiers, the lifecycle, and what the `codegraph` header reports.
