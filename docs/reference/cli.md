---
title: CLI Reference
description: Complete reference for the poo CLI front door, shared server, flags, and every subcommand.
---

# CLI Reference

Every command, flag, and help text in `poo` comes from a single declaration in `cmd/poo/app.go`. Run `poo <command> --help` or `poo help <command>` for the exact usage of any command, or `poo --version` for the short build version.

## Front Door

A bare `poo` launches the front-door interface linked into the binary — `repl` by default, or whichever linked interface the resolved settings file names under `ui` (`repl` or `tui`). If no settings file exists yet, a bare `poo` on a terminal runs the [`poo init`](#poo-init) questions. It then opens the interface you chose. Without a terminal, it exits `1`.

Three top-level shortcuts dispatch directly without naming a subcommand:

| Invocation | Equivalent | Behavior |
|---|---|---|
| `poo` | `poo repl` (or `ui` setting) | Launches the configured front-door UI with the discovered settings file. |
| `poo -p <prompt> [flags]` | `poo run [flags] -- <prompt>` | Runs a one-shot session. `--print` is an alias for `-p`. Accepts `run` and shared flags before or after the prompt; `--` ends flag parsing. |
| `poo -c [flags]` | `poo <ui> --continue [flags]` | Reopens the most recent session in the working directory, in the interface `ui` names. `--continue` is the long form. |
| `poo --resume <id> [flags]` | `poo <ui> --resume <id> [flags]` | Reopens the session identified by `<id>`, in the interface `ui` names. Mutually exclusive with `-c`/`--continue`. |

Both reopen shortcuts follow the settings' `ui`, so `ui: tui` makes `poo -c` reopen the session in the fullscreen interface. A settings file naming an interface the binary does not link is refused for the shortcuts the same way a bare `poo` refuses it.

```bash
# One-shot prompt with flags after the prompt
poo -p "Summarize the git log" --max-turns 4 --ephemeral

# Reopen the latest session in this directory
poo -c

# Reopen a specific session by ID
poo --resume 0195c8a2-7b1e-7000-8000-000000000001
```

## Shared Flags

Every subcommand accepts these common flags, except `poo workspace host`. That subcommand accepts only `--settings`, which names its host-policy file and is required rather than discovered. Precedence is profile, then settings file, then CLI flags (last writer wins), except repeated manifest path flags append to the settings' paths. See [Settings Discovery](/configuration/settings-discovery) for how `--settings` is resolved when omitted.

| Flag | Type | Default | Description |
|---|---|---|---|
| `--settings` | string | discovered | Path to the settings file (JSON, TOML, or YAML). Required host-policy path for `poo workspace host`, never discovered there. |
| `--system-prompt` | string | — | File holding the system prompt's base section. |
| `--append-system-prompt` | string | — | Text appended to the system prompt, or `@file` to read from a file. |
| `--permission-unmatched` | string | profile/settings | Action for side-effecting tool calls no rule covers: `allow`, `ask`, or `deny`. |
| `--session-dir` | string | settings | Directory where session files are stored. |
| `--user-prompt-file` | string | platform config `AGENTS.md` | File holding the user's own instructions. |
| `--ephemeral` | bool | `false` | Run without writing a session to disk. |
| `--profile` | string | settings / `code` | Profile to run under (for example `base`, `search`, `sync`, `lite`, `code`, or a custom profile). |
| `--model` | string | settings / roles file | Catalog model for the `chat` role. Overrides only `chat`, resets inherited reasoning unless `--reasoning-effort` is given, and is mutually exclusive with the endpoint flags. |
| `--roles-file` | string | settings | YAML or JSON roles file for launch role models, reasoning, and exact-profile entries. A relative path resolves against the invocation directory. |
| `--feeds-path` | string (repeatable) | — | Additional feed manifest path. |
| `--mcp-path` | string (repeatable) | — | Additional MCP manifest path. |
| `--lsp-path` | string (repeatable) | — | Additional language-server manifest path. |
| `--cli-registry-path` | string (repeatable) | — | Additional CLI registry manifest path. |
| `--strict-settings` | bool | `false` | Fail on any settings key poo does not know, including keys a newer release would accept. Without it, unknown keys load with a warning on stderr. |

## Endpoint Flags

`run`, `repl`, `serve`, and `daemon` accept these endpoint flags to define or override the `chat` model on the command line. When any endpoint flag is supplied, `--endpoint`, `--model-id`, and a positive `--context-limit` are all required.

| Flag | Type | Default | Description |
|---|---|---|---|
| `--endpoint` | string | — | OpenAI-compatible endpoint URL, e.g. `http://localhost:4000/v1`. |
| `--model-id` | string | — | Model identifier sent to the endpoint. |
| `--context-limit` | int | `0` | Model's context window in tokens (required and `> 0` when using endpoint flags). |
| `--api-key-env` | string | — | Name of the environment variable holding the API key. |
| `--tools-mode` | string | `native` | How tool calls are requested: `native`, `text`, or `auto`. |

## Subcommands

### `poo init`

Write a starter configuration into the user config directory. The command writes three files: `settings.yaml`, `roles.yaml`, and `profiles.yaml`.

```bash
poo init [--posture careful|balanced|yolo] [--ui tui|repl] [--model <ref>] [--dry-run] [--force] [--yes]
```

At a terminal, the command asks four questions. A flag answers its own question.

1. **Model source:** a [built-in provider](/configuration/providers-and-auth), a local OpenAI-compatible endpoint, or the `claude-agent` CLI.
2. **Chat model:** the model for [`roles.chat`](/configuration/models-and-catalog#roles-and-required-operations). A decision-capable model can also fill `roles.decider`.
3. **Interface:** `tui` (default) or `repl`.
4. **Safety posture:** `balanced` (default), `careful`, or `yolo`.

| Flag | Type | Default | Description |
|---|---|---|---|
| `--posture` | string | ask | Safety posture: `careful`, `balanced`, or `yolo`. With `--yes`, the default is `balanced`. |
| `--ui` | string | ask | Interface a bare `poo` opens: `tui` or `repl`. With `--yes`, the default is `tui`. |
| `--model` | string | ask | Catalog model for `roles.chat`, or `claude-agent/<id>`. |
| `--dry-run` | bool | `false` | Print the files under `--- <path> ---` headers and write nothing. Does not sign in. |
| `--force` | bool | `false` | Overwrite existing files. An existing `settings.json` moves to `settings.json.bak`. |
| `--yes` | bool | `false` | Ask nothing. Without `--model`, take the first chat model that a stored credential or environment key serves. |

| Posture | Unmatched side-effecting call | Other protection |
|---|---|---|
| `balanced` | allow | Asks before `rm -rf` and `git push --force`. This is a tripwire, not a security boundary. |
| `careful` | ask, then deny | Protects `~/.ssh`, `~/.aws`, and `.env` files. On Linux with `bwrap`, offers the [sandbox](/operations/sandbox). |
| `yolo` | allow | None. Use it in containers, VMs, or full-trust work. |

Every posture stops repeated calls with the doom-loop check. With the sandbox on, `.env` protection covers only files under your home directory.

The command refuses to run if the directory holds any `settings.*` file, `roles.yaml`, or `profiles.yaml`. In that case it writes nothing unless you pass `--force`. `--settings` does not apply.

### `poo run`

Run a single one-shot session. The final answer is written to stdout and progress/diagnostics to stderr. Flags stop at the first non-flag argument, so everything from the first prompt word onward is prompt text. Use `poo -p` to place flags after the prompt.

Unless the settings file or a roles file assigns a `chat` role, `--endpoint`, `--model-id`, and `--context-limit` are required. Use `--model` to name an existing catalog model instead. See [Limits & Exit Codes](/operations/limits-and-exit-codes) for exit codes and signal handling.

**Positional arguments:** `prompt...` (required, variadic)

**Flags:** Accepts [Shared Flags](#shared-flags), [Endpoint Flags](#endpoint-flags), and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--permission-fallback` | string | settings | Decision when the permission asker chain is exhausted: `allow` or `deny`. |
| `--reasoning-effort` | string | settings | Reasoning level to send: `default` (no field), `off`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or `persistent` (only for a model that declares it). |
| `--max-turns` | int | `0` (unlimited) | Turn limit for the run. |
| `--max-output` | int | model default | Override the model's output-token limit. |
| `--truncation-retries` | int | `1` | Consecutive output-limit truncations to retry more concisely before settling (`0` disables retries). |
| `--context-strategy` | string | `pointer` | Compaction strategy: `summary`, `mine`, `pointer`, `native`, `handoff`, or `none`. |
| `--context-keep-recent` | int | strategy default | Verbatim tail retained by block compaction strategies (`summary`, `mine`, `pointer`), in tokens. |
| `--log` | string | — | Write session records to a specific JSONL file instead of the session store. |
| `--working-dir` | string | current directory | Working directory for tools (must exist). |
| `--executor` | string | `local` | Bash tool executor: `local` or `bwrap`. |
| `--project-prompt` | bool | `false` | Include the working directory's `AGENTS.md` (or `CLAUDE.md`) in the system prompt. |
| `--prompt-file` | string | — | Read the prompt from a file instead of positional arguments. |
| `--timeout` | duration | — | Wall-clock context deadline for the run, e.g. `5m`. |
| `--no-wait-jobs` | bool | `false` | Exit at the first settle instead of waiting for background jobs; running jobs stop on close. |

```bash
poo run --max-turns 12 --timeout 5m --project-prompt "Find and fix the failing unit test."

poo run --endpoint http://localhost:4000/v1 --model-id gemma4 \
  --context-limit 262144 --log session.jsonl \
  "List the Go packages in this repository."
```

---

### Interactive Server Flags

`poo`, `poo repl`, and `poo tui` start a private `poo serve` by default.

| Flag | Effect |
|---|---|
| `--attach` | Require a running `poo server`. A nonempty `POO_SERVER` also requires attachment and supplies the socket path. |
| `--server <path>` | Select the Unix socket and imply `--attach`. |
| `--standalone` | Ignore `POO_SERVER` and `server.auto_attach`. Conflicts with `--attach` and `--server`. |

Set process flags such as `--executor` when starting the server, not when attaching.

### `poo repl`

Launch an interactive terminal session with vi keybindings and markdown rendering. By default, the REPL starts `poo serve` as a child process and forwards supplied shared, endpoint, and tool flags to it. Type `/help` inside the REPL for interactive commands. See [Interactive REPL](/getting-started/repl).

**Flags:** Accepts [Shared Flags](#shared-flags), [Endpoint Flags](#endpoint-flags), and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--working-dir` | string | current directory | Working directory for tools. |
| `--executor` | string | `local` | Bash tool executor: `local` or `bwrap`. |
| `-c`, `--continue` | bool | `false` | Continue the most recent session in the working directory. |
| `--resume` | string | — | Resume the session named by this ID. |

```bash
poo repl --working-dir ./my-repo --executor bwrap
poo repl --resume 0195c8a2-7b1e-7000-8000-000000000001
```

---

### `poo tui`

Launch a fullscreen terminal session. It takes the same flags as `poo repl`, starts a private server by default, and drives the session through the wire protocol. The transcript fills the terminal, the editor sits below it, and the footer carries the model, its context, and the job and feed chip. See [Fullscreen TUI](/getting-started/tui).

Against a server that links a view host, the interface draws the host's chrome, keymap and availability. Against a server with no view host, it evaluates the base intents itself and draws its own footer. `Enter` submits a prompt when the session is idle, and steers the run when one is active.

**Flags:** Accepts [Shared Flags](#shared-flags), [Endpoint Flags](#endpoint-flags), and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--working-dir` | string | current directory | Working directory for tools. |
| `--executor` | string | `local` | Bash tool executor: `local` or `bwrap`. |
| `-c`, `--continue` | bool | `false` | Continue the most recent session in the working directory. |
| `--resume` | string | — | Resume the session named by this ID. |
| `--mouse` | bool | `true` | Capture the mouse at startup, so the wheel scrolls the transcript. `--mouse=false` leaves the mouse to the terminal's own text selection. `Alt-M` toggles capture while the interface runs. |
| `--doctor` | bool | `false` | Run the startup terminal queries, print what answered and what fell back, say which pasted files attach, and exit 0. Starts no server and ignores the session flags. |

```bash
poo tui --working-dir ./my-repo
poo tui --resume 0195c8a2-7b1e-7000-8000-000000000001
poo tui --doctor
```

See [tmux and remote terminals](/getting-started/tui#tmux-and-remote-terminals) for the queries, their fallbacks, and tmux passthrough.

---

### `poo server`

Host sessions on a Unix socket. Startup accepts [Shared Flags](#shared-flags), `--working-dir`, and `--listen <path>`.

The server discovers user settings only for its base configuration. Each session discovers repository settings and manifests from its working directory. The server indexes session roots in `$XDG_STATE_HOME/poo/session-roots.json` to locate sessions across repositories. If `XDG_STATE_HOME` is unset or relative, the index lives under `~/.local/state/poo/`.

Explicit socket flags take precedence over `POO_SERVER`, then `server.socket`. On Linux, an absolute `XDG_RUNTIME_DIR` gives the default `$XDG_RUNTIME_DIR/poo/server.sock`. Otherwise the default is `~/.local/state/poo/server.sock`.

### `poo server ps`

List live sessions, including ephemeral sessions. The table shows IDs, names, working directories, attachment counts, run status, and job and feed counts. Use `--json` for a JSON array and `--server <path>` to select the socket.

### `poo server kill <session-id>`

Close the session for all clients, even during active work. Use `--server <path>` to select the socket. The server keeps hosting other sessions.

### `poo serve`

Serve the JSON-RPC 2.0 wire protocol over stdin and stdout (one JSON object per line). See [Wire Protocol](/extending/wire-protocol).

**Flags:** Accepts [Shared Flags](#shared-flags), [Endpoint Flags](#endpoint-flags), and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--working-dir` | string | current directory | Working directory for tools. |
| `--executor` | string | `local` | Bash tool executor: `local` or `bwrap`. |

```bash
poo serve --profile code --working-dir /srv/project
```

### `poo workspace host`

Serve one remote workspace host beside the files. The host runs poo's file tools and contained `bash` against the workspace root. See [Remote Workspaces](/capabilities/remote-workspaces) for the binding settings, host policy, credentials, and cancellation.

```bash
poo workspace host --listen ADDRESS --credential-env ENV [--root DIR] --settings FILE
poo workspace host --listen unix:///run/poo/build.sock \
  --credential-env POO_BUILD_TOKEN --root /srv/project --settings /etc/poo/host-policy.yaml
```

**Flags:** Accepts `--settings` and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--settings` | string | required | Dedicated host-policy file. Required, never discovered, and the only shared flag accepted. |
| `--listen` | string | required | Listen address: `unix:///absolute/path` or `tcp://host:port`. |
| `--credential-env` | string | required | Name of the environment variable holding the bearer credential. Never its value, and the value cannot carry whitespace or control characters. |
| `--root` | string | current directory | Workspace root directory the host serves. Resolved by OS path rules and refused if it contains control characters. |

`--settings` names a dedicated host-policy file, not a session settings file. The file accepts only the `protected_paths` and `restrict` keys, is read once before listening, and requires at least one protection. Unknown keys, duplicate keys, extra YAML documents, wrong types, missing files, and other flags are refused. There is no credential value flag.

The host fails closed when containment is unavailable. On startup it prints one line naming only the listen address and root. `SIGINT` and `SIGTERM` stop it, cancel active calls, and remove its Unix socket.

### `poo inspect`

Find out why a live session stopped advancing. Run this command in another terminal while `poo serve` or `poo server` is running.

```bash
poo inspect
poo inspect daywatch --watch
poo inspect 01MAWP1S --json --goroutines
```

Without a selector, the command lists all local sessions. Supply a session ID prefix, working directory path or directory name to see all matches.

If the provider returns `X-Request-ID`, `poo inspect` shows the latest attempt’s `request_id`. You can also find it in the session’s `usage` record for that request. Include it when contacting provider support.

| Flag | Description |
|---|---|
| `--json` | Print an array of process snapshots. Timestamps use UTC and timeout durations use nanoseconds. |
| `--watch` | Repeat every second until interrupted. With `--json`, each snapshot occupies one line. |
| `--items` | Include each request's item count, size, hash and last five items. |
| `--memory` | Show Go heap, stack, allocation and garbage collection counters once per matching server process. |
| `--goroutines` | Include function stacks for the entire matching process, not just the selected session. |

Use `poo inspect --memory --watch --json` to compare snapshots for the same PID. On a shared server, counters cover all sessions even when you select one. Restart older servers if the `memory` object is missing.

`heap_bytes` includes objects awaiting collection. `total_alloc_bytes` counts all heap allocations since startup, including memory Go has freed. `heap_idle_bytes` includes `heap_released_bytes`, the portion Go returned to the OS. These counters do not measure resident memory.

Check `wait`, pending inputs and permissions, and the tools that have started:

- `headers` and `body` indicate a wait for the HTTP response or its body.
- During `streaming`, compare the last byte, [watchdog event](/configuration/reasoning-and-sampling#stream-watchdog) and model output. Keep-alive comments advance only the byte count. Events can arrive without text, reasoning or tool fragments.
- `dispatch` means the model requested tools but none is running yet. Check `permissions` for unanswered requests, `tool` for execution and `tool_result` for result processing.

With `--items`, each request also shows what its body carried:

- the number of history items, the body size in bytes and a short SHA-256 hash
- the type, role, `phase`, size and hash of each of the last five items

The values appear after the transport returns the response stream. A compaction's request and a CLI-agent transport, which renders no body, show none. The [session log](/reference/session-log-v0#usage) keeps them in each `usage` record, so you can check a request after the server exits.

The server keeps four recent main model requests, including cancellations, and 32 transitions in memory. HTTP details describe the latest attempt on supported SSE transports. Inspection does not change timeouts.

The read-only Unix socket uses a private directory under `inspect/` in the user configuration directory. The same user can inspect sessions even when the [observer stream](/extending/wire-protocol#observer-stream) is off. Snapshots omit prompts, model text, tool arguments and results. Restart older servers to enable inspection.

---

### `poo daemon`

Host a long-lived, feed-driven session without reading stdin. Defaults the session mode to `durable` when neither `--ephemeral` nor `session.mode` is set, starts all non-optional feeds, and writes lifecycle events one fact per line to stderr. See [Feeds & Daemon](/capabilities/feeds-and-daemon) and [Daemon Exit Codes](/operations/limits-and-exit-codes#poo-daemon-exit-codes).

**Flags:** Accepts [Shared Flags](#shared-flags), [Endpoint Flags](#endpoint-flags), and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--session` | string | generated | Session ID to load, or create if it does not exist. When omitted, a new ID is generated and printed to stderr. |
| `--auto-resume` | bool | `true` | Resume a pending unsettled run automatically on load. |
| `--working-dir` | string | current directory | Working directory for tools. |

```bash
poo daemon --session ops-watcher --working-dir /srv/app
poo daemon --session ops-watcher --auto-resume=false
```

---

### `poo models`

List the effective model catalog — combining settings, `models_file`, curated built-ins, and live endpoint probes — or explain where each field of a single model came from. See [Models & Catalog](/configuration/models-and-catalog).

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--json` | bool | `false` | Print the model list as JSON. |
| `--explain` | string | — | Print each field of the named model and the catalog layer that set it. |

```bash
poo models
poo models --json
poo models --explain codex/gpt-5.4
```

---

### `poo roles`

Resolve every configured role (`chat`, `decider`, `compaction`, and `embed`) against the catalog and print the model, provider, credential source (`env:<VAR>`, `static`, or `none`), and assignment source. A `reasoning` row carries the effective chat level and its source. Prints no secrets, trades no credentials, and exits non-zero if any assigned role or the effective reasoning fails to resolve.

**Flags:** Accepts [Shared Flags](#shared-flags), including `--profile`, `--roles-file`, and `--model`.

```bash
poo roles
poo roles --settings ./codex.settings.yaml
poo roles --profile reviewer --roles-file ./roles.yaml
poo roles --model local/qwen3-8b
```

---

### `poo prompt`

Print the rendered system prompt a session would send to the model, from the binary's and profile's tools. By default the preview omits session tools such as `jobs`, `feeds` and `scripts`. `--include-tools` adds their prompt sections and lists the full inventory. Does not require a configured chat model. See [Profiles & Prompts](/configuration/profiles-and-prompts).

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--project-prompt` | bool | `false` | Include the working directory's `AGENTS.md` (or `CLAUDE.md`) in the prompt. |
| `--include-tools` | bool | `false` | Append a JSON array of tool definitions, including session tools and argument schemas, before provider conversion. |
| `--tools-only` | bool | `false` | Print just that array. Incompatible with `--pretty`, `--project-prompt` and `--include-tools`. |
| `--pretty` | bool | `false` | Format each section under a `--- <name> ---` header and summarize the skill catalog. |

```bash
poo prompt --pretty --project-prompt
poo prompt --profile search
poo prompt --tools-only | jq '.[] | select(.name == "read").schema'
```

---

### `poo login`

Sign in to a provider and store the credential in `auth_file` (or poo's default `auth.json`). Keys are read from an interactive terminal prompt or stdin — never via a flag. Existing credentials are not overwritten unless confirmed interactively or forced with `--force`. See [Providers & Auth](/configuration/providers-and-auth).

**Positional arguments:** `[provider]` (optional). Supported providers:

- `codex` — OpenAI Codex (browser OAuth sign-in with loopback callback or URL paste fallback)
- `codex-device` — OpenAI Codex (device-code sign-in for a headless machine: poo prints a code, the operator enters it at auth.openai.com/codex/device)
- `ollama-cloud` — Ollama Cloud (API key)
- `deepseek` — DeepSeek (API key)
- `baseten` — Baseten (API key)
- `opencode` — OpenCode (API key)
- `typesafe` — TypeSafe (API key)
- `subq` — SubQ (API key)
- `zai` — Z.ai (API key)

A bare `poo login` presents the provider list interactively. On a machine with no browser (an SSH session or no display), `poo login codex` uses the device sign-in; otherwise it uses the browser sign-in. Typing `codex-device` (or `OpenAI Codex (device)`) always uses the device sign-in.

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--force` | bool | `false` | Replace an existing credential without asking. |
| `--no-browser` | bool | `false` | Print the sign-in URL instead of opening a browser. Not applicable to `codex-device`. |
| `--wait` | int | `300` | Seconds to wait for a browser sign-in callback. Not applicable to `codex-device`. |

```bash
poo login codex
poo login codex --no-browser --wait 600
printf '%s' "$OPENCODE_API_KEY" | poo login opencode --force
```

---

### `poo auth login`

`poo auth login` is an alias for [`poo login`](#poo-login). Both commands accept the same providers and flags.

---

### `poo auth status`

Report the resolved credential file, file format, provider, OAuth client, account ID, expiry, and state (`live`, `refresh needed`, `no readable expiry`, or expired under a read-only file). Prints no secrets and does not refresh tokens.

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--json` | bool | `false` | Print the status report as JSON. |

```bash
poo auth status
poo auth status --json
```

---

### `poo auth refresh`

Refresh the OpenAI Codex credential in the resolved credential file when the access token is within the leeway window of expiring. Exits `0` silently on success (including when no refresh is due) and non-zero on failure.

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--leeway` | duration | `5m` | Refresh when this much time or less remains before expiry (must be positive). |
| `--force` | bool | `false` | Refresh immediately even if the access token is still fresh. |

```bash
poo auth refresh
poo auth refresh --leeway 15m
poo auth refresh --force
```

---

### `poo auth import pi`

Copy the OpenAI Codex credential from another harness's file into poo's credential file. Because OAuth refresh rotates the refresh token, only one tool can keep the imported credential alive after the first refresh. Does not modify the file read from.

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--from` | string | `pi_auth_file`, then `~/.pi/agent/auth.json`, then OpenCode's stores in its data directory | Source credential file to copy from. |
| `--force` | bool | `false` | Replace an existing credential in poo's file without asking. |

```bash
poo auth import pi
poo auth import pi --from ~/.pi/agent/auth.json --force
```

---

### `poo sessions list`

List sessions in the session store with columns `ID`, `NAME`, `WORKDIR`, `CREATED`, `PROFILE`, `RUNS`, `REASON`, `SIZE`, and `LOCKED`. By default the list shows the front-door profiles from settings. See [Sessions & Durability](/operations/sessions-and-durability).

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--json` | bool | `false` | Print the session summaries as JSON. |
| `--here` | bool | `false` | Only sessions working in the current repository; outside one, the current directory exactly. |
| `--profiles` | string (repeatable) | — | Only sessions under this profile. Replaces the default front-door profile filter. |
| `--all` | bool | `false` | List every profile, not only the front-door profiles. Mutually exclusive with `--profiles`. |

```bash
poo sessions list
poo sessions list --here
poo sessions list --profiles interactive --profiles code
poo sessions list --all --session-dir /var/lib/poo/sessions
```

---

### `poo sessions prune`

Delete sessions matched by the retention policy (`session.retention` in settings, overridden by flags). Locked sessions are skipped and reported on stderr. Exits `2` if neither settings nor flags specify a retention policy.

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--older-than` | int | settings (`max_age_days`) | Delete sessions whose last activity is older than this many days. |
| `--keep` | int | settings (`max_sessions`) | Keep this many most recently active sessions. |
| `--dry-run` | bool | `false` | Print sessions that would be deleted without deleting anything. |

```bash
poo sessions prune --older-than 30 --dry-run
poo sessions prune --keep 20
```

---

### `poo docs`

Read the markdown documentation embedded in the binary. The command runs offline without a settings file or chat model. It adds nothing to the default system prompt.

**Positional arguments:** `[topic]` (optional). A topic resolves an exact path, a page slug, or a unique short name such as `profiles`, `permissions`, `settings`, `mcp`, or `auth`. Without a topic, the command prints the grouped topic index.

**Flags:**

| Flag | Type | Default | Description |
|---|---|---|---|
| `--search <query>` | string | — | Search titles, slugs, descriptions, headings, and body lines. |
| `--json` | bool | `false` | Print the index metadata, search matches, or page object as JSON. |

A search with no matches prints a message to stderr and exits `1`. An unknown or ambiguous topic, or `--search` combined with a topic, exits `2`.

```bash
poo docs
poo docs settings
poo docs profiles
poo docs --search compaction
poo docs --json
poo docs --search compaction --json
```

---

### `poo schema`

Print the settings schema embedded in the binary. The command runs offline without a settings file or chat model.

**Flags:**

| Flag | Type | Default | Description |
|---|---|---|---|
| `--keys` | bool | `false` | Print the sorted settings leaf keys, one dotted key per line. |

```bash
poo schema
poo schema --keys
```

---

### `poo version`

Print the binary's version, VCS revision, commit timestamp, dirty/modified status, and Go toolchain version embedded by the Go build.

**Flags:** Accepts [Shared Flags](#shared-flags) and:

| Flag | Type | Default | Description |
|---|---|---|---|
| `--json` | bool | `false` | Print build information as JSON (`version`, `revision`, `time`, `modified`, `go_version`). |

```bash
poo version
poo version --json
poo --version
```
