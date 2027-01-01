---
title: Built-in Tools & Jobs
description: Reference for poo's built-in tools and background jobs, including file access, Go navigation, and command execution.
---

# Built-in Tools & Jobs

`poo` ships a focused set of built-in tools. Profiles choose which tools a session offers; settings can narrow file-tool reach, tune limits, or remove individual tools with `tools.disabled`.

## Built-in tools overview

| Tool | Class | Primary arg | Backgroundable | Purpose |
|---|---|---|---|---|
| `bash` | `side_effecting` | `command` | Yes (`background: true`, `/bg`) | Run one command via `bash -c` |
| `read` | `read_only` | `path` | No | Read text line ranges, images, or audio |
| `edit` | `side_effecting` | `path` | No | Exact-string replacement (or file creation) |
| `write` | `side_effecting` | `path` | No | Create or overwrite a file (refuses directory targets) |
| `grep` | `read_only` | `pattern` | No | RE2 regex search across a file or directory tree |
| `codegraph` | `read_only` | `symbol` | No | Find declarations, references or callers, or list a file's declarations. Uses a configured language server when available. |
| `fetch` | `read_only` | `url` | No | HTTP(S) GET with HTML-to-Markdown conversion |
| `history` | `read_only` | `pattern` | No | Read or search retained session turns |
| `finish` | `read_only` | — | No | Opt-in typed JSON result validated by schema |
| `jobs` | `read_only` (list, inspect, cancel, yield), `side_effecting` (detach) | — | No | List, inspect, yield or stop jobs and feeds, or detach a local service |
| `scripts` | `read_only` (list, inspect), `side_effecting` (save, remove) | — | No | Save, list, inspect and remove named scripts for this session |

## `bash`

Runs a shell command via `bash -c` in the session's working directory, inside its own process group. When a call finishes, times out, or is cancelled, `poo` signals the group (`SIGTERM`, then `SIGKILL` after a 2-second grace period). For example, `sleep 30 & echo hi` prints `hi` but leaves no running `sleep`. To keep a server running, [start a service job](#service-jobs).

**Arguments:**

- `command` (string): Shell command to execute with `bash -c`. Supply either `command` or `saved`, not both.
- `saved` (string): Name of a Bash script saved with the `scripts` tool. The saved source runs with the same arguments and stdin as an inline command.
- `args` (string[], optional): Arguments bound to `$1`, `$2`, ... as data, never as source text.
- `input` (string, optional): Text written to the command's stdin. Omitted reads the null device.
- `timeout` (number, optional): Timeout in milliseconds. Foreground calls default to 120 seconds and cannot exceed `tools.bash.timeout_s` or 10 minutes. For bounded background jobs, this value can extend `jobs.timeout_s` up to 4 hours.
- `description` (string, optional): Human-readable summary for the event stream and transcript. Permission asks always show the raw `command` plus any positional `args` and `input`, never `description`.

**Output & caps:**

- stdout is the payload and stderr is diagnostics. Both streams are captured separately and share the observation cap, so diagnostics never corrupt the payload.
- Each line keeps the last nonempty progress update after a carriage return. Each stream keeps a **1 MiB** prefix. Beyond that, `truncated: true` signals that the capture keeps only a rolling suffix of up to **64 KiB** after the prefix.
- Observations share `min(30000, floor(0.06 × context_limit × 3.5))` characters. Long streams reserve one third for the head and two thirds for the tail, cutting at nearby line breaks when possible. `output_head` and `output_tail` (or `stderr_head` and `stderr_tail`) show the two ends. `elided_chars` counts omitted characters, and `hint` names omitted lines when known.
- To inspect omitted output without repeating a command, use `grep`, `read`, or `sed` on `output_file` or `stderr_file`. The local executor saves each affected raw stream in a private temporary file, up to **64 MiB** per stream. Remove the file when finished. If reads are restricted, the executor is sandboxed, or a complete file is unavailable, redirect output to a workspace file instead.
- Timeout hints report the duration. Other commands lasting at least 30 seconds report `elapsed_s` in seconds.
- Returns a JSON envelope with `returncode` (`null` if killed or timed out), `timed_out`, and `signal` (such as `SIGKILL`) on signal death. Timeouts and signal kills are marked as recoverable errors so the model does not mistake partial output for success.

**Settings:**

```yaml
tools:
  bash:
    timeout_s: 120
    executor: local   # or bwrap (see Sandboxing)
  env:
    scrub: [OPENAI_API_KEY, ANTHROPIC_API_KEY]
    # passthrough: [PATH, HOME, TERM]  # exclusive allowlist; set names
    #                                   # and unclaimed editor defaults still land
    # set:                            # literal vars added to every child
    #   PAGER: cat
    #   NO_COLOR: "1"
```

## `read`

Reads text files by line range, or returns image and audio files as native model attachments.

**Arguments:**

- `path` (string, required): File path (relative to working directory, absolute, or under `~/`).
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

Replaces exact strings in a file, or creates a missing file when `old` is empty.

**Arguments:**

- `path` (string, required): Target file path (relative to working directory, absolute, or under `~/`).
- `old` (string, required without `edits`): Exact text to replace. Empty string creates a missing file; rejected if the file already exists.
- `new` (string, required without `edits`): Replacement text.
- `replace_all` (boolean, optional): Singular form only. Replace every occurrence instead of requiring a unique match.
- `edits` (array, optional): Batch one or more replacements to the file `path` names. Each item holds `old` (string, required, non-empty), `new` (string, required), and `replace_all` (boolean, optional). Each item runs against the previous result. The file changes once, only if all items match. A batch cannot create a file, and two items cannot replace the same `old` text. Give either `old` and `new` or `edits`; a call that mixes both is refused.

On success the result reports the path and replacement count, followed by the resulting lines with up to three lines of context. Live events show a unified diff instead when no after-tool hooks are configured. Both previews stop at 3000 characters. Neither appears when `read` cannot reach the file. Creating a file reports its path, line count, and byte count.

**Safety guarantees:**

- Fails loudly if `old` is not found or matches more than once without `replace_all: true`, item by item in a batch, before any write lands.
- A missing `old` that matches one whole-line span after whitespace normalization gets its source line range in the failure. The failure shows that span as a JSON-quoted candidate of at most 2000 characters, without changing the file.
- `tools.read.restrict_to_working_dir: true` withholds the candidate when `read` cannot reach the file.
- Writes atomically and preserves the existing file's permission mode; a batch writes once.
- Rejects identical replacements and batches that leave the file unchanged. An empty `old` can still create an empty file.
- Refuses a batch whose intermediate content would grow past a multiple of the file's starting size.
- Guards against concurrent edits to the same file (`{"code": "edit_conflict"}`).
- Honors `tools.edit.restrict_to_working_dir`, `tools.edit.ask_outside_working_dir`, and `tools.protected_paths`.

## `patch`

Applies a multi-file patch document as one all-or-nothing change.

**Arguments:**

- `patch` (string, required): A document with `*** Update File:`, `*** Add File:`, or `*** Delete File:` sections. Context lines start with a space and must match the file. Each `@@` hunk needs at least one `+` line to add text or `-` line to remove it.
- An `*** Update File:` section can carry `*** Move to: <new path>` to rename the file as part of the update.

On success the result appends bounded unified diff sections for each updated file. The sections share a 3000-character cap across the result.

**Safety guarantees:**

- Every hunk matches before any file is written; a failure names the section and leaves every file untouched.
- A hunk whose context matches more than one place is refused; the model anchors on more lines.
- Writes atomically, guards against concurrent writes (`{"code": "edit_conflict"}`), and honors `tools.patch.restrict_to_working_dir`, `tools.patch.ask_outside_working_dir`, and `tools.protected_paths`.

## `write`

Creates a new file or overwrites an existing file with the given content, creating missing parent directories as needed.

**Arguments:**

- `path` (string, required): Path of the file to write (relative to working directory, absolute, or under `~/`).
- `content` (string, required): Full file contents.

`write` writes atomically, preserves an existing file's permission mode on overwrite, and refuses directory targets. It uses the same concurrent-write reservation (`edit_conflict`) and respects `tools.write.restrict_to_working_dir`, `tools.write.ask_outside_working_dir`, and `tools.protected_paths`. On success the result reports `wrote` or `created` with the path, line count, and byte count.

## `grep`

Searches a single file or files in a directory tree using Go's RE2 regular expression engine — no external `ripgrep` binary required.

**Arguments:**

- `pattern` (string, required): RE2 regular expression. May be empty only when `mode` is `files_with_matches` (lists files).
- `path` (string, optional): File or directory to search (defaults to working directory; leading `~/` expands to the home directory).
- `glob` (string, optional): Path filter matched against paths relative to the search root, or the file name when `path` is a file (e.g., `*.go`).
- `mode` (string, optional): `content` (default, matching lines), `files_with_matches`, or `count`.
- `ignore_case` (boolean, optional): Match case-insensitively (alias `-i`).
- `after_context` (integer, optional): Trailing lines to show after each match in `content` mode (alias `-A`).
- `limit` (integer, optional): Maximum results to show, capped at `250` (alias `head_limit`).

**File selection & limits:**

- When `path` names a single file, `grep` searches that file directly even if `.gitignore` would hide it.
- For a directory inside a git work tree, `grep` asks `git ls-files --cached --others --exclude-standard` so `.gitignore` rules apply. The `git` invocation isolates config and disables hooks/fsmonitor (`core.fsmonitor=false`, `core.hooksPath=/dev/null`, scrubbed environment).
- For a directory outside a git work tree, `grep` walks the directory and skips dot-directories.
- Symlinks inside directory trees, binary files (NUL byte in first 8 KiB), and `tools.protected_paths` are skipped (the footer reports how many protected files were skipped).
- Defaults to `250` results, `2000` characters per line, and the session's observation cap.
- Honors `tools.grep.restrict_to_working_dir` and `tools.grep.ask_outside_working_dir`.

## `codegraph`

Find declarations, references, and callers across source files, or list what a file or directory declares. By default, the tool parses source files on every call.

- `verb` (string, required): `defs` lists declarations, `refs` lists uses, and `callers` lists uses in call position inside a function or method. With an embed role, `semantic` reranks keyword-prefiltered declarations and Markdown sections by embedding similarity.
- `symbol` (string): The identifier to look up, or a natural-language query for `semantic`. Omit it only with `defs` and an explicit `path`.
- `path` (string, optional): Restrict the search to one file or directory. The default is the working directory.

Semantic search scores up to 100 candidates and returns at most 20 rows. It embeds the start of each declaration or Markdown section, including contiguous comments and annotations above declarations. Each text has an estimated-token budget of the embed model's `context_limit` minus 64, or 1,500 when the model declares none. The estimate counts ASCII letters and digits as half a token, whitespace as a quarter, and each other symbol as one token. The prefilter ranks matches in that text and the declaration name, weights name matches more heavily, and excludes short words and common stopwords. Queries with no usable words need more specific terms. Recall is limited to that prefilter. Functions, methods, and containers are candidates; nested function and method lines belong to their own candidates. Other members fold into their container.

A `defs` with a `path` and no `symbol` lists the declarations of the file or directory the path names. The language server that claims the extension supplies the listing. Otherwise the walk supplies declarations. Unsupported extensions prompt a refusal suggesting [`read`](#read) or [`grep`](#grep). Rows carry the same provenance the other verbs' do. For example, `{"verb":"defs","path":"src/Checkout.tsx"}` lists the declarations of `src/Checkout.tsx`.

To browse declarations in a directory and its subdirectories, use `defs` with `path` naming the directory and omit `symbol`. For example, `{"verb":"defs","path":"tui"}` lists declarations under `tui`. If an unscoped `defs` lookup finds no symbol and the name matches a directory, the tool suggests the directory call.

```json
{"verb": "callers", "symbol": "Start", "path": "server"}
```

Rows match by name. The parser resolves Go results. Other languages use parse-tree walks. The result header describes the level of resolution. Verify a surprising row with [`read`](#read) before building on it.

C++ member declarations without a body are listed as fields or methods. Method definitions, inline or out-of-class, are listed as functions, like Rust and Python function definitions.

`semantic` only reranks candidates found by its keyword prefilter, so its recall is limited to those candidates. Ties in prefilter rank favor non-test files; test files remain eligible. Function candidates include attached comments and decorators, and functions sharing a line can share that line's text. Before reading files or sending candidates to the embedder, it applies the same read-root and protected-path gates as the walk. Its header counts protected files skipped and files that failed or only partly parsed. If the embed model's declared context limit leaves no room for candidate text, `semantic` returns an error without embedding.

When settings load an [`lsp.json` manifest](/capabilities/lsp-servers) whose server claims the file's extension, that server's resolved rows stand in for the candidates. The header reports `lsp-resolved`, each row names its server, and the walk skips the claimed extensions so one tier answers per verb. A server that fails to start or answer adds a note to the header, and the walk answers beside it.

The search skips dot-directories such as `.git`, plus `node_modules` and `vendor`. It reads source files of at most 1 MiB. Rows beyond the display cap are cut, and the header reports the cut.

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

### Frozen mode

Enable frozen mode only when you can keep the working tree unchanged for the session. A read-only [profile](/configuration/profiles-and-prompts) alone does not stop other processes from writing to it.

```yaml
tools:
  codegraph:
    frozen: true
```

`defs`, `refs`, and `callers` reuse Go syntax trees and tree-sitter symbol data across queries. The tool adds entries per file and keeps them for the session. If an entry would exceed the 64 MiB estimated memory budget, the tool stops adding entries. The tool checks which files each call can read and parses uncached files normally. `semantic`, language-server queries, and files outside the working directory are unaffected. Start a new session after changing the tree, or leave frozen mode off.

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

## Workspaces

Use a local directory for one call without changing the session directory. The built-in `code` profile enables workspaces with the local executor. Other profiles can opt in. To add a preset, define a profile:

```yaml
profiles:
  multi:
    base: code
    workspaces:
      enabled: true
      presets:
        dev:
          APP_ENV: development
```

Call `workspaces` with `{"action":"save","name":"api","path":"/work/api","preset":"dev"}`. The path must be absolute. The preset and a short `description` are optional. Save again to replace the binding. Use `list` to see names, or `inspect` and `remove` with a name.

On a later turn, pass `"workspace":"api"` to `read`, `grep`, `edit`, `write` or `bash`. Use relative file paths. Bash starts a fresh shell in that folder, including for saved scripts. Only the local Bash executor accepts a local workspace. Sandboxed executors may use the starting directory as a writable mount. Each call resolves the name during preparation. Omitting the name keeps the session defaults.

A settings-owned remote binding runs the same tools on a host beside another tree. `read`, `write`, `edit`, `grep`, `patch`, `codegraph`, `bash`, and background jobs accept the remote `"workspace"` target. `workspaces.default` may name a remote binding as the session default. See [Remote Workspaces](/capabilities/remote-workspaces) for host startup, host policy, credentials, containment, and cancellation.

The `workspaces` tool lists and inspects remote bindings beside local names. Saving or removing a settings-bound remote name is refused. An explicit local workspace overrides a remote default for that call on tools that accept one. `patch` accepts only a remote workspace selection.

A local workspace grants no permissions and is not a sandbox. Its file restrictions still use the session root. Bash still applies the child environment policy. The session saves the preset name, not its values. Use non-secret settings only: shell commands can print their environment. A restored session uses the current profile's presets. A remote workspace runs on the host with host-owned policy and containment.

## `scripts`

Automatically registered by the core whenever the session offers `bash` or `codemode` and `scripts.enabled` is not `false` (cannot be removed via `tools.disabled`). It manages named scripts for the session without adding a second runner.

- `action: "save"` binds `name` to `command` (engine `bash`) or `script` (engine `codemode`). Saving does not run the code. Saving a name again creates the next revision.
- On save, add an optional `description` of up to 160 printable characters, such as `checks(pkg): run tests`. It appears in lists, inspections and library notices. Saving without it clears the hint for the new revision.
- `action: "list"` lists live names, engines, revisions and source SHA-256 hashes.
- `action: "inspect"` prints one definition's source and hash.
- `action: "remove"` removes a name; a later save continues its revision numbering.
- Call a saved definition with `bash` or `codemode` using `saved` instead of the inline source. `args` and `input` work the same inline and by name. The call resolves the definition at prepare time. Replacements affect only future calls. Permission checks and hooks see the resolved source and arguments. `tool.call` records carry the resolved name, engine, revision and hash.
- After session restore or context compaction, poo lists saved scripts in a `notice` before the next prompt. Saving or removing a script does not trigger a notice. Use `scripts` with `action: "list"` to see the current library.

## `jobs`

Use the `jobs` tool to inspect or manage session jobs and feeds. The [timer feed](/capabilities/feeds-and-daemon#timer-feed-timer) makes `jobs` and `feeds` available even without manifest feeds. You cannot remove them with `tools.disabled`.

- **List** (`{}` or `{"action":"list"}`): Show running jobs, held results and feeds with their IDs, status and elapsed time.
- **Inspect** (`{"action":"inspect","job":"j3"}`): Check a job’s status, command summary, elapsed time and timeout. When the tool exposes live output, you also get the last 40 lines, up to 4 KiB. Use a [feed ID](/capabilities/feeds-and-daemon) to check a subscription instead.
- **Yield** (`{"action":"yield"}`): Wait for a running bounded job result, feed input, or user message. Call it alone, without other tools. It refuses when no bounded job is running and does not accept `job`.
- **Cancel** (`{"action":"cancel","job":"j3"}`): Stop a job and receive its partial output. Use a feed ID such as `feed:inbox` to stop a running or suspended feed.
- **Detach** (`{"action":"detach","job":"j3"}`): Release a running local service from the session and return its process ID (PID).

## `feeds`

Use [`feeds`](/capabilities/feeds-and-daemon#managing-feeds) to list subscriptions and available sources. `list` is the default. For `inspect` or `cancel`, supply an `id` such as `feed:inbox`. Neither listing nor inspection consumes events or triggers the job polling guard.

Use `action: "yield"` alone to wait for the next feed input, job result, or user message.

Use `action: "subscribe"` to start an optional feed. When `feeds.ad_hoc.enabled` permits it, you can supply a Bash `command` or `saved` script instead. Set `once` or `until_job` to stop the feed automatically.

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

Use a session job for bounded work such as builds or tests. In `bash`, `go test ./... &` starts the same job and drops the `&`. This shorthand accepts one ordinary command, pipeline or `&&` chain, including a `time` prefix. Use `"background": true` without the trailing `&` for these other forms:

- A compound body (`{ …; } &`, `( … ) &`, or `for`/`if`/`while … &`).
- A negation (`! cmd &`), whose `!` bash would drop.
- A `coproc`, a nested `&`, or a here-document.

`disown` cannot keep a process alive after the call. Use a session job or [start a service job](#service-jobs) instead.

**Job lifetime and delivery:**

- The call returns immediately with a job handle (for example `j1`).
- To wait, call `jobs` with `action: "yield"` or end your turn with no tool calls. The job's result arrives later as an incoming message.
- Bounded jobs use `jobs.timeout_s` (default 30 minutes), not the foreground `bash` timeout. A `bash` call's `timeout` can extend this limit up to 4 hours but cannot shorten it.
- For a timed check-in or recurring ticks, subscribe the [timer feed](/capabilities/feeds-and-daemon#timer-feed-timer) (with `until_job` and `once` to tie a check-in to a job). See [Feeds & the Daemon](/capabilities/feeds-and-daemon#end-conditions).
- Starting a duplicate background job with the same tool and canonical arguments as an already-running job is refused.
- While the current run has **blocking background jobs**, `bash` refuses leading `sleep` commands of 15 seconds or more and standalone no-ops. Examples include `sleep 60; tail …`, `true`, `:` and literal-only `echo` or `printf` without a redirect or pipe. A `sleep` inside a script, loop or pipeline is unaffected. `jobs` refuses consecutive `list` calls when the set of blocking jobs hasn't changed. It also refuses consecutive `inspect` calls on the same running bounded job unless its output changes. Two consecutive lone wait-refusals with no intervening work or job change emit an `[auto-wait]` result and enter `waiting` automatically, before the doom-loop threshold (3). Multi-call batches, `jobs` `cancel` and `detach`, service or ended jobs, and failing normal commands never trigger `[auto-wait]`. Wait-class calls that do hit doom-loop point to `jobs` `action: "yield"` instead of asking for a different approach. Non-blocking [service jobs](#service-jobs) alone trigger neither restriction.
- Jobs belong to the session. They survive the end of a turn and run cancellation. Closing the session stops all jobs still under its control.

### Service jobs

To run a server across turns, send a separate `bash` call without `background` or `input`:

```json
{"command":"nohup python3 -m http.server 8000 --bind 127.0.0.1 >server.log 2>&1 &"}
```

The call returns a job ID. Pass that ID to `jobs` with `action: "inspect"` to check readiness.

Services and feeds skip the immediate check for unchanged output. The session still applies [doom-loop limits](/operations/permissions-and-safety#doom-loop-detection) to repeated calls.

Inspection shows whether you can detach the service. On `local`, it reads the end of `nohup.out` or a literal log path such as `server.log` in the working directory. If the service appends to the log, inspection skips content from before launch.

With `RestrictRead` (`tools.read.restrict_to_working_dir`) enabled, `jobs` cannot inspect logs on `local`. On `bwrap`, it shows captured output, so omit the redirect to see it here.

Service jobs have no `jobs.timeout_s` deadline and do not keep a run open. Use `jobs` with `action: "cancel"` to stop the server. Closing the session also stops it, including when `poo run` exits.

- **`local`:** Output defaults to `nohup.out`. To keep the service after session close, call `jobs` with `action: "detach"` and its job ID. Save the returned PID and use `kill PID` to stop the process. The session no longer tracks it or delivers an exit result.
- **[`bwrap`](/operations/sandbox):** The service stays inside its sandbox. You cannot detach it. Write logs in the working directory because each call gets a fresh `/tmp`.

For immediate detachment on `local` where `setsid` is installed, run `setsid CMD </dev/null >/tmp/NAME.log 2>&1 &` instead. Redirect all three streams and keep the trailing `&`. This form creates no job. Do not pass `background: true`, even for a saved script.

### Promoting a running call (`/bg` and auto-background)

In `poo repl`, typing `/bg` while a foreground `bash`, `call_cli`, or `call_mcp` call is running moves it into a background job without restarting the process. Foreground backgroundable calls also auto-promote after `jobs.auto_background_s` seconds (default `120`, `0` disables). A promoted `bash` or `call_cli` call reports a tail of the output captured so far; a promoted `call_mcp` call has no captured output to report:

- The promoted job survives run cancellation.
- **Extended timeout**: A promoted `bash` call gets twice its foreground timeout, capped at the job's timeout (`jobs.timeout_s`, or the call's own ask when that is longer). If that bound has already elapsed when the move lands, it gets one foreground timeout more, still capped. Pass `background: true` at launch when a command needs the full job timeout.

### Job settings (`jobs.*`)

```yaml
jobs:
  enabled: true                 # false disables background jobs for the session
  background_shorthand: true    # false disables trailing-& and service rewrites
  wait_guard:
    enabled: true               # false disables sleep/poll refusals and auto-wait
    sleep_threshold_s: 15       # 0 disables bash sleep/no-op refusal
    auto_wait_threshold: 2      # 0 disables automatic waiting
  max_running: 64               # default: 64 concurrent jobs per session
  timeout_s: 1800               # default: 1800s (30 minutes) per bounded job
  auto_background_s: 120        # default: 120s (0 disables auto-promotion)
  on_idle: wake                 # wake (default) or hold
  max_unattended_wakes: 0       # default: 0 (unlimited)
```

| Setting | Default | Behavior |
|---|---|---|
| `jobs.enabled` | `true` | Enables background jobs. Setting `false` omits `background`, skips shorthand and live promotion, and omits `jobs` unless feeds run. |
| `jobs.background_shorthand` | `true` | Rewrites trailing `&` and `nohup`/`setsid` shorthand in `bash`. Set `false` to require explicit `"background": true`. |
| `jobs.wait_guard.enabled` | `true` | Enables bash sleep/no-op refusals, repeated `jobs` poll refusals, and automatic waiting while bounded jobs run. |
| `jobs.wait_guard.sleep_threshold_s` | `15` | Minimum leading `sleep` duration refused in `bash` while bounded jobs run (`0` disables sleep and no-op refusals). |
| `jobs.wait_guard.auto_wait_threshold` | `2` | Consecutive lone wait refusals before entering `waiting` automatically (`0` disables auto-wait while keeping refusals). |
| `jobs.max_running` | `64` | Maximum concurrent background jobs per session. Further background calls are refused until a job finishes or is cancelled. |
| `jobs.timeout_s` | `1800` | Wall-clock limit in seconds for bounded jobs. Service jobs have no deadline. A `bash` call can extend the limit up to 4 hours without reducing a longer configured timeout. |
| `jobs.auto_background_s` | `120` | Seconds before a running foreground backgroundable call is auto-promoted to a background job (`0` disables). Promoted `bash` and `call_cli` calls include a tail of partial output. Promotion doubles the foreground timeout for `bash`. If that deadline has passed, promotion adds one foreground interval instead. The job's timeout caps both extensions. |
| `jobs.on_idle` | `wake` | What happens when a job result arrives while the session is idle. `wake` starts a new run with the result; `hold` queues it until the next run starts. |
| `jobs.max_unattended_wakes` | `0` | Maximum consecutive woken runs with no client input in between (`0` = no limit). Once reached, subsequent results are held (`wake_limit`) until the user sends input. |

## Related

- [CLI Registry & Script Tools](/capabilities/cli-registry) — add custom tools via JSON manifests
- [MCP Servers](/capabilities/mcp-servers) — connect stdio MCP servers and resource feeds
- [Feeds & Daemon](/capabilities/feeds-and-daemon) — long-lived event feeds and idle wake policies
- [Permissions & Safety](/operations/permissions-and-safety) — rules, askers, protected paths, and doom-loop detection
- [Sandboxing (bwrap)](/operations/sandbox) — isolate `bash` and CLI registry commands with bubblewrap
