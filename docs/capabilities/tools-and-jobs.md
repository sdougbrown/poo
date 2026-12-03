---
title: Built-in Tools & Jobs
description: Reference for poo's built-in tools and background jobs, including file access, Go navigation, and command execution.
---

# Built-in Tools & Jobs

`poo` ships a focused set of built-in tools. Profiles choose which tools a session offers; settings can narrow file-tool reach, tune limits, or remove individual tools with `tools.disabled`.

## Built-in tools overview

| Tool | Class | Primary arg | Backgroundable | Purpose |
|---|---|---|---|---|
| `bash` | `side_effecting` | `command` | Yes (`background: true`, `/bg`) | Run one command via `/bin/bash -c` |
| `read` | `read_only` | `path` | No | Read text line ranges, images, or audio |
| `edit` | `side_effecting` | `path` | No | Exact-string replacement (or file creation) |
| `write` | `side_effecting` | `path` | No | Create or overwrite a file (refuses directory targets) |
| `grep` | `read_only` | `pattern` | No | RE2 regex search across a directory tree |
| `outline` | `read_only` | `path` | No | List declarations and source line ranges in source files |
| `codegraph` | `read_only` | `symbol` | No | Find where a symbol is declared, referenced, or called across source files |
| `fetch` | `read_only` | `url` | No | HTTP(S) GET with HTML-to-Markdown conversion |
| `history` | `read_only` | `pattern` | No | Read or search retained session turns |
| `finish` | `read_only` | — | No | Opt-in typed JSON result validated by schema |
| `wake` | `side_effecting` | `then` | Yes (always) | Opt-in one-shot timer or file watch that wakes the model later |
| `jobs` | `read_only` | — | No | List running jobs, held results, and feeds |
| `cancel_job` | `read_only` | — | No | Stop a running job or feed |

## `bash`

Runs a shell command via `/bin/bash -c` in the session's working directory, inside its own process group. When a call finishes, times out, or is cancelled, `poo` signals the entire process group (`SIGTERM`, then `SIGKILL` after a 2-second grace period). A descendant that leaves the group (`setsid`) escapes the teardown; that is the local executor's documented limit, and a sandboxed executor closes it.

**Arguments:**

- `command` (string, required): Shell command to execute.
- `timeout` (number, optional): Foreground timeout in milliseconds. Clamped to 10 minutes (`600000` ms), and can shorten — never exceed — `tools.bash.timeout_s`. Defaults to 120 seconds when unconfigured. Background calls use `jobs.timeout_s` instead.
- `description` (string, optional): Human-readable summary for the event stream and transcript. Permission asks always show the raw `command`, never `description`.

**Output & caps:**

- Captures up to **1 MiB** of output; excess output is drained and flagged with `truncated: true`.
- Observations are capped at `min(30000, floor(0.06 × context_limit × 3.5))` characters. Longer output is elided in the middle (`output_head`, `output_tail`, `elided_chars`, `hint`).
- Returns a JSON envelope with `returncode` (`null` if killed or timed out), `timed_out`, and `signal` (such as `SIGKILL`) on signal death. Timeouts and signal kills are marked as recoverable errors so the model does not mistake partial output for success.

**Settings:**

```yaml
tools:
  bash:
    timeout_s: 120
    executor: local   # or bwrap (see Sandboxing)
  env:
    scrub: [OPENAI_API_KEY, ANTHROPIC_API_KEY]
    # passthrough: [PATH, HOME, TERM]  # exclusive allowlist
```

## `read`

Reads text files by line range, or returns image and audio files as native model attachments.

**Arguments:**

- `path` (string, required): File path (relative to working directory or absolute).
- `offset` (integer, optional): 1-indexed starting line (default `1`).
- `limit` (integer, optional): Number of lines to return (default `2000`).

**Text behavior:**

- Lines longer than `2000` characters are truncated so minified files cannot flood context.
- Output is capped at `min(70000, floor(0.10 × context_limit × 3.5))` characters.
- Prefixes output with `[<path> · lines <first>–<last> of <total>]` (and `· capped` when truncated).
- Non-media binary files (containing a NUL byte in the first 8 KiB) are refused with a hint to use `grep` or a command.

**Image and audio attachments:**

`read` sniffs file headers before the binary check:

- **Images**: Returned as `image` attachments up to **5 MB** when the active model declares `image` in `inputs`.
- **Audio**: `audio/wav` (`RIFF…WAVE`) and `audio/mpeg` (`ID3` or MP3 frame header) returned as `audio` attachments up to **25 MB** when the active model declares `audio` in `inputs`.
- If the active model does not support that modality or the file exceeds the size limit, `read` returns a one-line text description. This avoids sending an attachment the provider would reject.

**Reach & protection:**

- `tools.read.restrict_to_working_dir: true` confines reads to the working directory (configured [skills](/capabilities/skills) roots remain readable).
- `tools.read.ask_outside_working_dir: true` routes reads outside the working directory through the permission asker.
- `tools.protected_paths` blocks matching paths before opening the file.

## `edit`

Replaces an exact string in a file, or creates a missing file when `old` is empty.

**Arguments:**

- `path` (string, required): Target file path.
- `old` (string, required): Exact text to replace. Empty string creates a missing file; rejected if the file already exists.
- `new` (string, required): Replacement text.
- `replace_all` (boolean, optional): Replace every occurrence instead of requiring a unique match.

**Safety guarantees:**

- Fails loudly if `old` is not found or matches more than once without `replace_all: true`.
- Writes atomically and preserves the existing file's permission mode.
- Guards against concurrent edits to the same file (`{"code": "edit_conflict"}`).
- Honors `tools.edit.restrict_to_working_dir`, `tools.edit.ask_outside_working_dir`, and `tools.protected_paths`.

## `write`

Creates a new file or overwrites an existing file with the given content, creating missing parent directories as needed.

**Arguments:**

- `path` (string, required): Path of the file to write.
- `content` (string, required): Full file contents.

`write` writes atomically, preserves an existing file's permission mode on overwrite, and refuses directory targets. It uses the same concurrent-write reservation (`edit_conflict`) and respects `tools.write.restrict_to_working_dir`, `tools.write.ask_outside_working_dir`, and `tools.protected_paths`.

## `grep`

Searches files in a directory tree using Go's RE2 regular expression engine — no external `ripgrep` binary required.

**Arguments:**

- `pattern` (string, required): RE2 regular expression. May be empty only when `mode` is `files_with_matches` (lists files).
- `path` (string, optional): Directory to search (defaults to working directory).
- `glob` (string, optional): Path filter matched against paths relative to the search root (e.g., `*.go`).
- `mode` (string, optional): `content` (default, matching lines), `files_with_matches`, or `count`.

**File selection & limits:**

- Inside a git work tree, `grep` asks `git ls-files --cached --others --exclude-standard` so `.gitignore` rules apply. The `git` invocation isolates config and disables hooks/fsmonitor (`core.fsmonitor=false`, `core.hooksPath=/dev/null`, scrubbed environment).
- Outside a git work tree, `grep` walks the directory and skips dot-directories.
- Symlinks, binary files (NUL byte in first 8 KiB), and `tools.protected_paths` are skipped (the footer reports how many protected files were skipped).
- Defaults to `250` results, `2000` characters per line, and the session's observation cap.
- Honors `tools.grep.restrict_to_working_dir` and `tools.grep.ask_outside_working_dir`.

## `outline`

Find which declarations overlap a changed range, then use [`read`](#read) to inspect a declaration's body. The tool lists names, short signatures where available, and inclusive line ranges.

- `path` (string, required): A supported source file inside the working directory.
- `line` (integer, optional): 1-based start line. Omit it to outline the file.
- `end_line` (integer, optional): Inclusive end line. Requires `line` and defaults to it.
- `dialect` (string, optional): `auto` (default), `c`, or `cpp`, for a `.h` file. A value on any other extension is refused.

```json
{"path": "src/Checkout.tsx", "line": 42, "end_line": 45}
```

| Language | File names and extensions |
|---|---|
| C | `.c` |
| C or C++ | `.h`, with the dialect chosen at call time |
| C++ | `.C`, `.cc`, `.cpp`, `.cxx`, `.c++`, `.hh`, `.hpp`, `.hxx`, `.h++` |
| Go | `.go` |
| JavaScript | `.js`, `.mjs`, `.cjs`, `.jsx` |
| Make | `GNUmakefile`, `makefile`, `Makefile`, `.mk` |
| Python | `.py`, `.pyi` |
| Rust | `.rs` |
| TypeScript | `.ts`, `.mts`, `.cts`, `.tsx` |

Make outlines show rules, targets and prerequisites as written, and recipe line ranges without expanding variables or running recipes.

A `.h` file needs a dialect, because its extension names neither language. The tool picks one and prints the choice in the header. It reads the caller's `dialect` first, then `compile_commands.json`, then the header's own syntax, then the sources beside it. Only a header with no evidence falls back to C++.

The tool reads the current file on each call, at the same reach as [`read`](#read): the working directory plus any read root the session offers. `tools.read.restrict_to_working_dir` confines those reads. It honors `tools.protected_paths` and reads files up to 1 MiB. It starts no subprocesses and builds no index. Incomplete parses or analysis limits can produce a result marked `partial`. Use [`grep`](#grep) or [`read`](#read) for unsupported formats.

## `codegraph`

Answer one symbol's questions across files: where it is declared, where it is referenced, and which functions call it. The tool parses on every call and holds no index, so an answer is as fresh as the tree. Use [`outline`](#outline) to read one file's shape, and `codegraph` to trace a name across the tree.

- `verb` (string, required): `defs` lists declarations, `refs` lists uses, `callers` lists uses in call position inside a function or method.
- `symbol` (string, required): The identifier to look up.
- `path` (string, optional): Restrict the search to one file or directory. The default is the working directory.

```json
{"verb": "callers", "symbol": "Start", "path": "server"}
```

Rows match by name. Go answers are resolved with the parser. The other languages' rows come from parse-tree walks, and the result header states how far a row is resolved. Verify a surprising row with [`read`](#read) before building on it.

The search skips `.git`, `node_modules` and `vendor`, and reads source files of at most 1 MiB. Rows beyond the display cap are cut, and the header reports the cut.

| Language | `defs` | `refs` and `callers` |
|---|---|---|
| C | declaration query | name-based candidates |
| C++ | declaration query | name-based candidates |
| Go | parser-resolved | parser-resolved |
| JavaScript | declaration query | name-based candidates |
| Python | declaration query | name-based candidates |
| Rust | declaration query | name-based candidates |
| TypeScript | declaration query | name-based candidates |

A `.h` file reads as C++, whose queries see C shapes; `.C`, `.cc`, `.cpp`, `.cxx`, `.c++`, `.hh`, `.hpp`, `.hxx` and `.h++` read as C++.


## `fetch`

Performs a read-only HTTP(S) `GET` request and returns the response body as text.

**Arguments:**

- `url` (string, required): `http://` or `https://` URL.
- `format` (string, optional): `markdown` or `raw`. Defaults to `markdown` for `text/html` and `application/xhtml+xml` responses, and `raw` for all other text types (`text/*`, JSON, XML, JavaScript, or valid UTF-8).

**Behavior:**

- Follows up to **5 redirects**.
- Non-text / binary bodies return headers and metadata only.
- Output is capped at `tools.fetch.max_bytes` during download and elided to the observation cap when rendered.

**Private-host guard:**

`fetch` validates resolved IP addresses at dial time and dials the validated IP directly to prevent DNS rebinding. It also checks hosts on every redirect and when an environment proxy (`HTTP_PROXY` / `HTTPS_PROXY`) is active:

- **Blocked by default (liftable)**: Loopback (`127.0.0.0/8`, `::1`) and private ranges (RFC 1918, `fc00::/7`). Set `tools.fetch.allow_private_hosts: true` to allow them.
- **Always blocked (never liftable)**: Link-local addresses (including cloud metadata `169.254.169.254`), unspecified addresses, `0.0.0.0/8`, `100.64.0.0/10` (CGNAT), `198.18.0.0/15`, and `fec0::/10`.

**Settings:**

```yaml
tools:
  fetch:
    timeout_s: 30              # default: 30
    max_bytes: 4194304         # default: 4 MiB
    user_agent: "poo-fetch"    # default: poo-fetch
    allow_private_hosts: false # default: false
```

## `history`

Reads or searches turns retained in the session's store, including turns that [context compaction](/capabilities/compaction) replaced in the model's active view.

**Arguments (mutually exclusive):**

- `turn` (integer): 1-indexed turn number to read whole (truncated to the observation cap).
- `pattern` (string): RE2 regular expression to search across retained turns (up to `250` matches, `2000` characters per line, capped at the observation cap).

## `finish`

An opt-in read-only tool for headless runs that require structured JSON output instead of freeform prose. Enable it by setting `finish.schema_file` in settings (relative to the settings file, or `~/` under home):

```yaml
finish:
  schema_file: ./result-schema.json
```

`poo` wraps your schema in `{"result": <your-schema>}` and exposes `finish` to the model. On call:

- Arguments are validated against the schema (`type`, `properties`, `required`, `enum`, `items`, `additionalProperties`).
- Validation errors are returned as recoverable tool errors so the model can fix its payload and call `finish` again.
- A valid call records the structured result and settles the run as finished.

## `jobs` and `cancel_job`

Automatically registered by the core whenever a session has backgroundable tools or feeds (cannot be removed via `tools.disabled`):

- `jobs` (no arguments): Lists all running background jobs, held job results, and session feeds (`feed:<name>` or `feed:<name>[scope]`) with status and elapsed time.
- `cancel_job` (`{"job": "j3"}` or `{"job": "feed:inbox"}`): Stops a running job (delivering its partial output as its result) or stops a running/suspended feed.

The core's built-in [timer feed](/capabilities/feeds-and-daemon#timer-feed-timer) makes `jobs`, `cancel_job`, and `subscribe_feed` available in every session, even one with no manifest feeds.

---

## Background jobs

Long-running commands and RPCs can run asynchronously as session-owned background jobs.

### Starting a background job (`background: true`)

Any tool that allows background execution — `bash`, `call_cli` (and promoted CLI registry tools), `call_mcp`, and `codemode` — accepts an extra `"background": true` argument:

```json
{
  "command": "go test ./...",
  "background": true
}
```

A `bash` command that ends in a bare `&` is the same request. For example, `go test ./... &` starts the job too; the `&` is dropped from the command the job runs. The shorthand takes a single list (a pipeline or `&&` chain is fine, and so is a `time` prefix). These are refused with the guidance to use `"background": true` instead:

- A compound body (`{ …; } &`, `( … ) &`, or `for`/`if`/`while … &`).
- A negation (`! cmd &`), whose `!` bash would drop.
- A `coproc`, a nested `&`, or a here-document.
- A `nohup` or `disown` prefix.

`setsid` gets different advice: it leaves the process group, so it is the one shape that can outlive a foreground call. A job would tear it down like any other call — drop the `&` and detach it with `setsid` instead.

- The call returns immediately with a job handle (for example `j1`).
- There is no `wait_job` tool: the model ends its turn and receives the job's result later as an incoming message.
- A job runs under `jobs.timeout_s` (default 30 minutes), not the foreground `bash` timeout. A watcher or listener that needs longer belongs in a feed rather than a job.
- Starting a duplicate background job with the same tool and canonical arguments as an already-running job is refused.
- A `bash` call whose first executed statement is a bare `sleep` of 15 seconds or more is refused while the run has background jobs. This applies whatever the shape (`sleep 60`, `sleep 60; tail …`, `sleep 60 && …`, `sleep 60 &`). The refusal names the running jobs and says to end the turn instead. A sleep inside a script, a loop, or a pipeline is left alone, and no check applies when the run has no jobs running.
- A job belongs to the **session**, not the run: it keeps running after the turn ends and survives run cancellation or interrupts. Only `cancel_job`, the job timeout, or closing the session stops it.

### Promoting a running call (`/bg` and auto-background)

In `poo repl`, typing `/bg` while a foreground `bash`, `call_cli`, or `call_mcp` call is running detaches it into a background job without restarting the process. Foreground backgroundable calls also auto-promote after `jobs.auto_background_s` seconds (default `120`, `0` disables). A promoted `bash` or `call_cli` call reports a tail of the output captured so far; a promoted `call_mcp` call has no captured output to report:

- The promoted job survives run cancellation.
- **Extended timeout**: A promoted `bash` call gets twice its foreground timeout, capped at `jobs.timeout_s`. If that bound has already elapsed when the move lands, it gets one foreground timeout more, still capped at `jobs.timeout_s`. Pass `background: true` at launch when a command needs the full job timeout.

### Job settings (`jobs.*`)

```yaml
jobs:
  max_running: 64           # default: 64 concurrent jobs per session
  timeout_s: 1800           # default: 1800s (30 minutes) per job
  auto_background_s: 120    # default: 120s (0 disables auto-promotion)
  on_idle: wake             # wake (default) or hold
  max_unattended_wakes: 0   # default: 0 (unlimited)
```

| Setting | Default | Behavior |
|---|---|---|
| `jobs.max_running` | `64` | Maximum concurrent background jobs per session. Further background calls are refused until a job finishes or is cancelled. |
| `jobs.timeout_s` | `1800` | Per-job wall-clock timeout in seconds (30 minutes). |
| `jobs.auto_background_s` | `120` | Seconds before a running foreground backgroundable call is auto-promoted to a background job (`0` disables). Promoted `bash` and `call_cli` calls include a tail of partial output. A promoted `bash` call extends its timeout to 2× the foreground bound, or one foreground bound more if that has already elapsed, capped at `jobs.timeout_s`. |
| `jobs.on_idle` | `wake` | What happens when a job result arrives while the session is idle. `wake` starts a new run with the result; `hold` queues it until the next run starts. |
| `jobs.max_unattended_wakes` | `0` | Maximum consecutive woken runs with no client input in between (`0` = no limit). Once reached, subsequent results are held (`wake_limit`) until the user sends input. |

### Wakes

The `wake` tool is a one-shot timer or file watch that wakes the model with a payload. It is opt-in: only a profile that links it offers it, and it is not one of the core's tools. A `wake` call always runs as a background job. It returns at once with a receipt, and its result arrives later as a message.

**Arguments:**

- `after_s` (number, optional): Seconds to wait, at least `1`. Required unless `path` and `pattern` are set. The wait is capped one second below `jobs.timeout_s` (default `1800`). The job that carries it is then never stopped as a timeout before it fires.
- `then` (string, optional): A shell command run once when the wake fires, through the session's executor in the working directory. It runs on the timer, a match, or the watch deadline. Its combined stdout and stderr are the payload, capped at 6 KB. A non-zero exit is reported beside the output and is not an error result. The command runs in the foreground: a trailing `&` is refused.
- `path` (string): A file to watch. Give it with `pattern`. It is resolved against the working directory; a protected path, or one outside the working directory when reads are restricted, is refused. A file that does not exist yet is watched for its appearance.
- `pattern` (string): A Go RE2 regular expression matched against the watched file. Give it with `path`.
- `every_s` (number, optional): Seconds between file polls. Default `5`, minimum `1`.
- `tail_lines` (integer, optional): Lines of the file in the default payload. Default `20`, maximum `100`; `0` omits the tail.
- `context` (integer, optional): Lines around each match in the default payload. Default `3`, minimum `0`.
- `on_job` (string, optional): The id of a running job to pair with. The wake retires if that job ends first, and the job's result is the wake. A wake still needs `after_s` or `path` and `pattern`.

A wake is side-effecting because `then` can change the world. A profile that asks about side-effecting calls asks when the wake is armed, with the command visible. The command does not ask again when it runs.

`path` and `pattern` are given together or not at all, and a wake needs `after_s` or the pair. With both, whichever fires first wins. With a watch and no timer, the watch runs until the job-timeout cap.

`on_job` pairs the wake with a running job. If the job ends first, the wake is cancelled with the `superseded` cause. Its `job.ended` record stays in the log for the trace, but its result is not delivered: the job's result is the wake. If the wake fires first, its result arrives as usual and the pairing is dropped. The core refuses an `on_job` that names an unknown or ended job, or the wake itself.

At arm time the tool scans the last ~64 KiB of the file. A pattern that already matches fires at once and says the match was present when armed. While watching, each poll reads the new bytes. A bounded overlap catches a match that spans the boundary, and a match fires the wake. The default match payload carries the matching lines with `context` lines around them, then the last `tail_lines` of the file. The deadline payload says no match after the wait and carries the tail. Both payloads are capped at 6 KB. With `then`, its output replaces the match or tail payload.

A timer-only wake with no `then` returns the session's job snapshot instead. It shows one line per job (`id · tool · elapsed · status`). Under each running job it shows up to two lines of output, each capped at about 200 characters. The whole snapshot is capped at 40 lines, then `… N more`. The `jobs` tool itself stays status-only.

Ending the turn is how you wait: do not sleep or poll. The result arrives as a message and starts the next run, wrapped as `<outside source="wake" id="jN" outcome="ok">…</outside>`.

## Related

- [CLI Registry & Script Tools](/capabilities/cli-registry) — add custom tools via JSON manifests
- [MCP Servers](/capabilities/mcp-servers) — connect stdio MCP servers and resource feeds
- [Feeds & Daemon](/capabilities/feeds-and-daemon) — long-lived event feeds and idle wake policies
- [Permissions & Safety](/operations/permissions-and-safety) — rules, askers, protected paths, and doom-loop detection
- [Sandboxing (bwrap)](/operations/sandbox) — isolate `bash` and CLI registry commands with bubblewrap
