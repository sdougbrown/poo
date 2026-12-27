---
title: Feeds & Daemon
description: Push asynchronous external events into a poo session with long-lived feeds, filter them before delivery, and host always-on agents with poo daemon.
---

# Feeds & Daemon

Most agent harnesses only move when a user types a prompt. `poo` can also run **feeds** — long-lived external commands or MCP resource subscriptions that push asynchronous inputs into a session as `feed:<name>`. Paired with `poo daemon`, a session becomes a durable, lease-backed resident process that sleeps while idle, wakes when something happens, and resumes across restarts.

## What feeds are

A feed is a source that runs beside a session and emits messages into it. Feeds come in three forms:

- **Command feeds** (declared in `feeds` manifests): long-lived processes started through the session's executor. Their stdout carries one JSON message per line.
- **MCP feeds** (declared in `mcp.json`'s `poo` block): resource subscriptions or Claude Channel notifications. Both use the same delivery and filter pipeline. See [MCP Servers](/capabilities/mcp-servers) for setup and relaunch behavior.
- **[Timer feed](#timer-feed-timer)** (built into the core): an optional feed the model starts with `feeds` with `action: "subscribe"`. It is driven by a cron expression or a Go duration instead of a process.

Every feed input is delivered to the model as untrusted outside input wrapped in a `<feed>` XML element:

```xml
<feed name="avenor-inbox" from="worker-1">Tests failed in pkg/auth; should I revert the fixture change?</feed>
```

- `name` is the feed's label: `<name>` for always-on or unscoped feeds, or `<name>[<field>=<value>]` for scoped optional subscriptions.
- `from` is omitted when the message has no sender.
- `&` and `<` are escaped in the text body (and `"`, `\n`, `\r` in attributes) so payload content cannot close the element.
- Lifecycle transitions are recorded as `feed.started` and `feed.ended` in the [session log](/reference/session-log-v0).

### Command feed stdout protocol

A command feed writes one JSON object per line to stdout:

```json
{"text": "PR #42 has a new review comment.", "from": "alice", "data": {"author": "alice"}}
```

A message may attach an image beside its text, or send an image alone with `text` omitted:

```json
{"text": "Build dashboard snapshot", "image": {"path": "shot.png", "media": "image/png"}}
```

Protocol rules:

- `text` is required unless `image` is present. `from` is optional; `id` is reserved and ignored; unknown fields are ignored; blank lines are skipped.
- `data` is optional. It must be a JSON object; `null` is treated as absent. The session stores delivered `data` separately from the text shown to the conversation model.
- Maximum line length is **1 MiB**.
- `image.path` is required (relative paths resolve against the feed command's working directory). `image.media` is optional; when present, the file's magic bytes must match it. Images are capped at **5 MB** and refused if unreadable, mismatched, oversized, or if the session's model does not accept image input.
- Protocol violations fail the attempt immediately, including malformed JSON, lines over 1 MiB, missing text or image, and refused inputs. `poo` stops the command, discards remaining output, and reaps the process.
- Stderr is written to the session's structured log (up to **64 KiB** per attempt) and never shown to the model.

### State feeds for the view (`kind: state`, `target: view`)

A feed manifest can also declare a view-only state feed (`"kind": "state"`, `"target": "view"`). Instead of sending messages to the model, it publishes a current JSON value into the session's live state.

```json
{
  "version": 1,
  "feeds": {
    "git-status": {
      "description": "Live repository status for the view.",
      "command": ["git-status-feed"],
      "kind": "state",
      "target": "view",
      "restart": true
    }
  }
}
```

View-feed rules:

- **Stdout protocol:** each non-blank line is one JSON object of the form `{"data": <JSON>}`. `data: null` is valid.
- **Line failures:** missing `data`, `text` or `image` present, invalid JSON, or a value over **64 KiB** fails the attempt. With `restart: true`, the feed row shows `restarting` with `last_error`. Otherwise it shows `faulted`. Every failure goes to the operator log; the model never sees it.
- **No log leakage:** state values update live state only. They never appear in the event log, wire notifications, or session record log.
- **Model isolation:** view feeds never appear in the system prompt, `jobs`, or `feeds`. They do not enable job tools or consume the 8-instance subscription cap. Previously accepted `input.queued` messages and recorded prompts stay intact if a feed's target later changes.
- **Provenance:** a view feed loads only from a manifest the operator trusts: the user feeds directory (`$XDG_CONFIG_HOME/poo/feeds/`) or a path `feeds.paths` names. poo skips view entries from other sources, such as `feeds.commands` manifests or MCP resources, and warns you which file it skipped. Model feeds in the same file still load. `feeds.defaults: false`, or a profile's `feeds_defaults: false`, stops the user feeds directory loading unless `feeds.paths` names it.
- **Activation and executors:** view feeds run only for openings whose client negotiated the `live_state` capability. A binary without an executor needs none for view feeds when `live_state` is not negotiated. On a negotiated opening without an executor, the opening succeeds and each view feed row shows `faulted` with `last_error` naming the missing executor.

#### Where the values surface

Each view feed instance is a row under `feeds` in the session's [live state](/extending/wire-protocol#live-state). The row carries `status`, `last_error`, and the latest `value` with its `value_rev`. The stock view host projects these rows by feed name into `ui.feeds`, which [UI plugins](/capabilities/ui-plugins) read when they render. A client reads the same rows from `session/live_state`.

#### Example: Avenor run status

[`_examples/feeds/avenor-status.json`](https://github.com/sdougbrown/poo/blob/main/_examples/feeds/avenor-status.json) feeds the run state of Avenor children into the footer:

```json
{
  "version": 1,
  "feeds": {
    "avenor-status": {
      "description": "Avenor runs bound to this session, for the footer.",
      "command": ["avenor", "feed", "status"],
      "kind": "state",
      "target": "view",
      "env": {
        "AVENOR_BIND_HOST": "poo",
        "AVENOR_BIND_SESSION": "session:id"
      },
      "restart": true
    }
  }
}
```

Copy it into `$XDG_CONFIG_HOME/poo/feeds/` or any directory `feeds.paths` names. The `dougpro` [plugin example](/capabilities/ui-plugins#a-complete-footer-dougpro) shows unread messages, nested runs and errors.

Avenor owns the `avenor feed status` command, not poo. The command has this contract:

- It reads the same bind coordinates as Avenor's other bound commands: `AVENOR_SOCKET`, `AVENOR_BIND_HOST`, and `AVENOR_BIND_SESSION`.
- It prints one `{"data": ...}` line when it starts, and another whenever the bound run set changes.
- The value has the shape `{"runs": {"running": n, "blocked": n, "unavailable": n}, "nested_total": n, "unread": n, "errors": n}`.

With an Avenor build that lacks the command, each attempt fails. The row shows `restarting` with `last_error`, and the footer leaves the Avenor segments out.

## Feed manifests

Feed manifests are JSON, YAML (`.yaml`/`.yml`), or TOML (`.toml`) files loaded from `feeds.paths`, `$XDG_CONFIG_HOME/poo/feeds/` (unless disabled), `POO_FEEDS_PATH`, and `--feeds-path`.

A feed manifest may also come from a command. `feeds.commands` names one bare argv per entry. Each command prints a feed manifest in JSON when the session is built. The manifest is checked exactly as a file's is, and a failure names the command. See [Manifests Reference](/reference/manifests#commands-as-manifest-sources).

```json
{
  "version": 1,
  "feeds": {
    "inbox": {
      "description": "Messages from the team queue.",
      "command": ["my-cli", "inbox"],
      "env": {
        "QUEUE_URL": "env:QUEUE_URL",
        "SESSION_ID": "session:id",
        "QUEUE_MODE": "batch"
      },
      "restart": true,
      "on_idle": "wake",
      "max_pending": 32
    }
  }
}
```

Key fields:

- `version`: must be `1`.
- Feed name: matches `^[a-z0-9][a-z0-9_-]*$` and must be unique across all loaded feed manifests and MCP resource feeds.
- `command`: required argv array.
- `description`: rendered in the jobs prompt so the model knows what each feed provides.
- `env`: added on top of the CLI registry's benign environment variables (never inheriting variables scrubbed by `tools.env.scrub`). Each value takes one of these forms:
  - A literal.
  - `env:NAME`, required from the scrubbed host environment.
  - `env?:NAME`, optional and omitted when absent from the scrubbed host environment.
  - `session:id`, the session's native ID, preserved across resumes.
  - `scope:NAME`, for optional feeds.
  Unresolved required references fail the attempt before the command starts.
- `max_pending`: caps undelivered queued inputs for the feed (default `16`). Past the cap, the oldest undelivered input is dropped unread.

See the [Manifests Reference](/reference/manifests#feed-manifests) for the complete schema and validation rules.

## Restart policy

Set `"restart": true` to restart a command feed after its process exits or hits a protocol failure:

- Backoff starts at **1s** and doubles on each consecutive exit or failure, capped at **60s**.
- An attempt that stays up for **60s or longer** resets the backoff timer.
- Stopping a feed or closing the session cancels any pending restart.
- **Exception:** if a [command filter](#command-filter-external-script) fails, the feed is **suspended** and does not restart regardless of `restart`.

## Idle wake behavior

`on_idle` controls whether a feed input can start a new run when the session is idle:

| `on_idle` | Behavior when session is idle |
|---|---|
| `wake` | Starts a new run to handle the incoming feed message. |
| `hold` | Queues the message until a run is already active. |
| *(omitted)* | Inherits `jobs.on_idle` for always-on feeds; defaults to `hold` for `optional: true` feeds. |

Whenever a run starts (from a `wake` feed, a background job, or client input), it drains all queued inputs — including held ones.

To guard against runaway autonomous loops, set `jobs.max_unattended_wakes` in settings to cap consecutive woken runs with no client input in between (`0` disables the cap).

## Managing feeds

Use `feeds` to manage model feeds. A session with only always-on feeds and no ad-hoc feeds omits `subscribe`. View feeds alone do not enable the tool.

| Action | Example | Result |
| --- | --- | --- |
| `list` (default) | `{}` | Shows active instances, optional sources and scope fields. It also shows whether you can supply a Bash source. |
| `inspect` | `{"action":"inspect","id":"feed:inbox"}` | Shows status, stop conditions and the last error, if any. |
| `subscribe` | `{"action":"subscribe","feed":"timer","scope":{"schedule":"5m"}}` | Starts an instance or returns the matching subscription. |
| `yield` | `{"action":"yield"}` | Waits for the next feed input, job result, or user message. |
| `cancel` | `{"action":"cancel","id":"feed:inbox"}` | Stops that instance. |

Listing and inspecting feeds never consume pending inputs. You can repeat either action while a bounded job runs.
The [`jobs`](/capabilities/tools-and-jobs#jobs) tool also lists, inspects and cancels feeds. Pass the same ID as `job` there, not `id`.

### Optional feeds

A feed marked `"optional": true` does not start when the session opens. The model starts instances on demand with `feeds` with `action: "subscribe"`.

Optional feeds can declare a `scope` — string fields (with optional regex `pattern`s) that the model supplies when subscribing and that bind into `env` via `scope:<field>`:

```json
{
  "version": 1,
  "feeds": {
    "git-feedback": {
      "description": "Review-feedback events for one GitHub pull request or issue.",
      "command": ["sh", "-c", "exec git-feedback feed \"$GIT_FEEDBACK_URL\" --include-self --debounce 2s"],
      "optional": true,
      "scope": {
        "url": {"type": "string", "pattern": "^https://github\\.com/[^/]+/[^/]+/(pull|issues)/[0-9]+$"}
      },
      "env": {
        "GIT_FEEDBACK_URL": "scope:url",
        "HOME": "env:HOME",
        "PATH": "env:PATH"
      },
      "on_idle": "wake",
      "restart": true
    }
  }
}
```

poo passes command arguments literally. The feed binds the scoped URL as an environment reference.
A shell wrapper expands it into the positional argument the CLI requires. A complete example with setup steps lives in
`_examples/git-feedback/`.

How subscriptions work:

- **Starting an instance:** the model calls `feeds` with `{"action": "subscribe", "feed": "git-feedback", "scope": {"url": "https://github.com/org/repo/pull/7"}}`. Scope values are validated against the manifest schema; missing fields, unknown fields, or pattern mismatches are returned as tool refusals.
- **Origin and job ID:** scoped instances are identified as `feed:<name>[<field>=<value>]` with fields sorted by name and values query-escaped (e.g., `feed:git-feedback[url=https%3A%2F%2Fgithub.com%2Forg%2Frepo%2Fpull%2F7]`). Unscoped optional feeds use `feed:<name>`. An instance with an end condition carries it after the scope, separated by `;` (see [End conditions](#end-conditions)).
- **Idempotency:** subscribing to the same feed, scope and end condition reaches the existing instance instead of starting a duplicate. If the instance was stopped or suspended, `feeds` with `action: "subscribe"` starts it again.
- **Instance cap:** [`feeds.max_instances`](/reference/settings#feeds) defaults to **32** per session when omitted or set to `0`. Running, restarting, and suspended instances count toward the limit, except for view feeds. At the limit, stop an instance with `feeds` before starting another.
- **Inspecting:** Copy the full ID from `feeds`, including any scope and end condition. For example, `{"action":"inspect","id":"feed:inbox"}` shows the name, status, scope, any stop conditions and the last error, if any. For ad-hoc feeds, delivery and wake counts cover the whole session. You can inspect a feed repeatedly without stopping it.
- **Stopping:** Pass `{"action":"cancel","id":"feed:inbox"}` to `feeds` to stop that instance.
- **Reload behavior:** when a session reloads, always-on feeds start automatically. **Durable** sessions also restore active optional subscriptions from the session log; **logged** sessions do not (the model must call `feeds` with `action: "subscribe"` again). A restored instance with `once` starts over with its first input still to come. An instance with `until_job` is not restored, because a running job does not survive a reload.

### End conditions

`feeds` with `action: "subscribe"` takes two optional arguments that make an instance stop by itself:

```json
{"action": "subscribe", "feed": "timer", "scope": {"schedule": "5m"}, "until_job": "j3"}
```

- **`until_job`** names a running job, such as `j3`. The instance stops when that job ends, and the job's own result is the last wake. The id must name a job the session is running: an unknown id, a job that already ended, and a feed's origin (`feed:…`) are refused.
- **`once`** stops the instance after its first input is queued for delivery. That input still arrives; a record the filter drops is not an input, so it does not count.

A call may set both, and the instance then stops on whichever comes first. The end condition is part of the instance's identity, spelled in the label's brackets after the scope, separated by `;`: `timer[schedule=5m;once;until_job=j3]`, `feed:inbox[once]`. The same feed, scope and end condition reaches the existing instance; a different end condition is a different instance and counts toward the instance cap.

As with the `jobs` cancel action, the session records `feed.unsubscribed` before the instance stops. Queued messages remain available. A tick that arrived before the job ended is delivered beside the job's result.

### Ad-hoc feeds

When the operator sets `feeds.ad_hoc.enabled: true`, `feeds` with `action: "subscribe"` also accepts an agent-supplied Bash command or saved Bash script:

```json
{"action": "subscribe", "command": "tail -n0 -F build.log | jq --unbuffered -Rcn 'inputs | select(startswith(\"ERROR\")) | {text: .}'"}
{"action": "subscribe", "saved": "watch_build", "args": ["build.log"], "once": true}
```

- **One source.** Supply exactly one of `feed`, `command` or `saved`. `saved` resolves a Bash definition saved with the `scripts` tool, with the same `args` and `input` as a Bash call. `codemode` is excluded.
- **Protocol.** Each stdout line is one feed record, the same JSON object a command feed writes. Stderr is diagnostic and goes to the session log.
- **Authority.** Ad-hoc sources are off by default. They require the `bash` tool and the same permission check, executor, sandbox and environment as a Bash call. A prompt is refused.
- **Lifetime.** An ad-hoc instance runs until cancellation, an end condition or session close. It never restarts or resumes. `once` defaults to `false`. A positive `feeds.ad_hoc.lifetime_s` caps one instance's lifetime; there is no built-in ceiling.
- **Budgets.** `feeds.ad_hoc.max_deliveries` (default `256`) and `feeds.ad_hoc.max_wakes` (default `0`, unlimited) bound deliveries and idle wakes across all ad-hoc sources in a session. When a configured budget is reached, the source stops and queues one notice. The session's `jobs.max_unattended_wakes` still bounds unattended wakes.
- **Diagnosis.** `feed.ended` carries a `reason`: `expired`, `cancelled`, `command_failed`, `start_failed`, `malformed_output`, `cutoff`, `wake_limit` or `failed`.

### Wait with `yield`

Call `feeds` with `action: "yield"` alone to wait for the next feed input, job result, or user message without requesting another turn. The call stays visible in the session log and transcript.

The run stays open in the `waiting` state until a feed input, a job result, or a steer or interrupt message arrives. A follow-up message does not end the wait.

Something must be able to wake the run. It can be a model-facing feed that is running or restarting, or a bounded job the run started. A result not yet delivered also counts, as does a queued steer or interrupt message. Otherwise the call refuses, so end the turn instead. When the last of these disappears during a wait, the run receives a notice and continues.

A wait on a feed alone does not survive a crash. The resumed run makes its next request at once. For a timed wake or recurring check-in, subscribe the [`timer` feed](#timer-feed-timer).

### Timer feed (`timer`)

The core supplies an optional `timer` feed. It is not declared in a manifest: every session offers it, and the model starts an instance with `feeds` with `action: "subscribe"`.

```json
{"action": "subscribe", "feed": "timer", "scope": {"schedule": "*/5 * * * *"}}
```

The required `schedule` scope takes one of two forms:

- A five-field cron expression: `minute hour day-of-month month day-of-week`.
- A Go duration of at least one second, such as `5m` or `1h30m`.

Cron fields are numeric. Each accepts `*`, a number, a list, a range, and a step: `*/5`, `1,3,5`, `9-17`, and `9-17/2`. Day of week is 0–6 with 0 for Sunday; 7 also means Sunday. When both day-of-month and day-of-week are restricted, either one matches. Cron uses the host's local time.

Each tick delivers one input:

```xml
<feed name="timer[schedule=5m]">timer fired at 2026-12-01T12:05:00Z (schedule: 5m)</feed>
```

A check-in timer adds an end condition, so it stops when the work it watches is done instead of firing forever:

```json
{"action": "subscribe", "feed": "timer", "scope": {"schedule": "10m"}, "once": true, "until_job": "j3"}
```

That instance wakes the model once in ten minutes, unless `j3` ends first. If the job ends first, the timer stops by itself and the job's own result is the wake. A recurring schedule without `once` or `until_job` stays for recurring work.

The timer uses `on_idle: wake`, which starts a run when the session is idle. It keeps at most one pending tick. If the session is busy, it wakes once when the session becomes free rather than once for every missed tick. It does not restart after an error. Use the `jobs` cancel action to stop it. A durable session restores an instance that has no `until_job`.

The name `timer` is reserved. A feed manifest or MCP resource feed that uses it is refused when the session is built.

The timer only wakes the model. It does not run a check or a command. To wake only when a condition holds, use a command feed whose script checks the condition before it prints. Or use a feed whose [command filter](#command-filter-external-script) drops the records that do not match.

## Filtering before delivery

A feed's `filter` block screens records before they enter the session queue. A manifest may configure either a **question filter** or a **command filter**, never both.

### Question filter (decision model)

A question filter asks the session's [decision model](/capabilities/decision-model) a predicate question about each message:

```json
"filter": {
  "question": "Does this event report a failed required check or an unclear status?",
  "min_no_probability": 0.95,
  "data": ["author", "body"]
}
```

- Phrase `question` so **true** means deliver. `min_no_probability` must be `> 0.5` and `<= 1`.
- The decider sees the feed name, sender, and text. It never sees conversation history or images.
- `filter.data` lists the top-level keys to include in the nested `data` object. Missing keys are omitted. An omitted or empty list sends no `data` to the decider.
- [`feeds.filter.max_bytes`](/reference/settings#feeds) caps the whole JSON state at **16 KiB** by default. Oversized state is shortened and marked `truncated: true` before asking. This limit does not change the delivered message or its `data`.
- The filter drops a message only when `P(false)` times the [answer's reliability](/capabilities/decision-model#_2-feed-record-filtering) meets `min_no_probability`. Dropped messages never enter the queue or wake an idle session.
- **Fails open:** messages pass through unfiltered when screening cannot run. This includes sessions with no decision model (warns once), failed calls, or calls exceeding the **1.5s** budget. Image-only messages also pass through.

**Runtime question override:** `feeds` with `action: "subscribe"` accepts an optional `prompt` to set or replace a feed instance's question without restarting it. It also accepts an optional `min_no_probability`, defaulting to the manifest's threshold or `0.6`. With a nonempty `prompt`, `data` replaces the manifest's list. Omit it or pass `[]` to send no `data`. An empty `prompt` restores the manifest's question and list. A command filter or a session without a decision model cannot accept a nonempty `prompt`.

After a durable reload, a restored runtime prompt keeps its question, threshold, and data list, so a durable session screens with what it subscribed with.

### Command filter (external script)

A command filter runs an external command once per source record, transforming or dropping it before delivery:

```json
"filter": {
  "command": ["/path/to/excerpt", "--max", "2000"]
}
```

- The source JSON record is written to the filter's stdin.
- The filter writes a stream of JSON record objects to stdout (compact or pretty-printed). Empty stdout drops the record; multiple objects fan one source record out into multiple inputs.
- Input and output records accept `text`, `from`, `image`, and an optional `data` object. To preserve the source `data`, write it back in the output record.
- Runs under the same executor, working directory, and environment as the feed command.
- Caps: **1 MiB** per record on input and output, and at most **4 MiB** and **256 records** per filter invocation.
- **Fails closed:** a nonzero exit, invalid JSON output, or exceeding any cap fails the attempt and **suspends** the feed (ignoring `restart`). `poo` writes filter diagnostics to a log file beside the session and wakes the session with a fault report (`<feed fault="..." log="...">`). Optional feeds can be restarted with `feeds` with `action: "subscribe"`; always-on and MCP resource feeds remain suspended until session close or resume.

To keep delivering when classification fails, have the filter write the
original record and exit zero. Drop the record only when the classifier
confirms that the entire batch can be ignored. See the
[built-in `git-feedback filter` example](https://github.com/sdougbrown/git-feedback/blob/main/examples/poo/README.md#filter-marked-comments-without-a-decision-model)
for a runnable example. This does not recover from a filter that fails to
launch or writes invalid output.

## Profile feed declarations and `feeds.defaults`

- **`feeds.defaults`** (default `true`): controls whether `$XDG_CONFIG_HOME/poo/feeds/` loads automatically alongside `feeds.paths`. A profile's `feeds_defaults` overrides `feeds.defaults` and is inherited from its `base` profile. See [Manifests Reference](/reference/manifests#defaults-and-profile-interaction).
- **`profiles.<name>.feeds_commands`**: the commands whose output is this profile's feed manifests. An omitted key inherits the base chain's list, then `feeds.commands`; `[]` runs none; a list replaces the inherited one whole. Commands decide what loads, the way `feeds.paths` does.
- **`profiles.<name>.feeds`**: declares feed names that a profile expects to be present as model feeds (inherited and merged from `base`). This checks for **presence** only. `feeds.paths`, `feeds.commands`, and defaults still decide what loads. A model-targeted manifest feed or an MCP resource feed satisfies the name. A loaded state/view feed does not answer it. If a declared feed has no loaded model feed, `poo` emits a warning rather than failing the build. See [Profiles & Prompts](/configuration/profiles-and-prompts).

## `poo daemon`

`poo daemon` hosts a long-lived, feed-driven session without reading stdin. It is designed to run under a supervisor (`systemd`, `launchd`, a container entrypoint, or a background terminal) and keep a session alive across restarts.

```sh
poo daemon --session ops-inbox --working-dir /srv/app
```

Key behaviors:

- **Durable by default:** unless `--session-mode` or `session.mode` is set, `poo daemon` selects `durable` mode so runs, pending inputs, and optional feed subscriptions survive crashes. See [Sessions & Durability](/operations/sessions-and-durability).
- **Lease-backed ownership:** the daemon acquires the session's lease (or takes it over if the previous owner died). If another owner takes over the lease while the daemon is running, `poo daemon` exits immediately with code `1` rather than writing into another owner's session.
- **No wire client:** permission asks cannot prompt an interactive user; the asker chain is `[decide]` (active only when a decision model is configured).
- **Clean shutdown:** `SIGINT` or `SIGTERM` stops feeds, flushes session records, releases the lease, and exits `0`.

### Flags

In addition to shared and endpoint flags (`--settings`, `--profile`, `--feeds-path`, `--mcp-path`, `--cli-registry-path`, etc.):

| Flag | Default | Description |
|---|---|---|
| `--session <id>` | generated ID | Session ID to load (taking over a dead owner's lease) or create if it does not exist. |
| `--auto-resume` | `true` | Resume an unsettled pending run on load. Overrides `session.durable.auto_resume`. |
| `--working-dir <dir>` | current dir | Working directory for the session's tools and feeds. |

### Lifecycle stderr

`poo daemon` logs one lifecycle fact per line to stderr:

```text
poo daemon: started
poo daemon: session ops-inbox
poo daemon: 1 feed(s)
poo daemon: idle
```

When taking over a session with an unsettled run:

```text
poo daemon: started
poo daemon: session ops-inbox
poo daemon: 1 feed(s)
poo daemon: the session was taken over: a run was left unsettled
poo daemon: resumed run_01J...
```

On shutdown or lease loss:

- `poo daemon: shutdown` (on `SIGINT` / `SIGTERM`)
- `poo daemon: the lease was lost: a takeover owner now holds the session`

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Clean shutdown after `SIGINT` or `SIGTERM`. |
| `1` | Operational failure: store open/create/resume error, failed pending-run resume, broken session, or lost lease. |
| `2` | Usage or configuration error: invalid flags, bad working directory, invalid settings, or invalid session ID. |

See [Limits & Exit Codes](/operations/limits-and-exit-codes) for exit codes across all `poo` subcommands.

## End-to-end example

This example wires an Avenor inbox feed and CLI delegation tools into a durable daemon session that wakes whenever a child agent sends a question.

**1. Feed manifest** (what `avenor manifest feed --bind-host=poo` prints):

```json
{
  "version": 1,
  "feeds": {
    "avenor-inbox": {
      "description": "Receive Avenor messages",
      "command": ["avenor", "feed", "broker"],
      "env": {
        "AVENOR_BIND_HOST": "poo",
        "AVENOR_BIND_SESSION": "session:id"
      },
      "on_idle": "wake",
      "restart": true
    }
  }
}
```

**2. Settings (`settings.yaml`):**

```yaml
feeds:
  defaults: false
  commands:
    - [avenor, manifest, feed, --bind-host=poo]

cli_registry:
  defaults: false
  commands:
    - [avenor, manifest, cli-registry, --bind-host=poo, --delegation]

jobs:
  max_unattended_wakes: 10

session:
  mode: durable
  durable:
    lease_ttl_s: 30
```

**3. Start the daemon:**

```sh
poo daemon --settings settings.yaml --session avenor-coordinator
```

`poo daemon` prints its startup lines to stderr, starts `avenor feed broker` with `AVENOR_BIND_SESSION=avenor-coordinator`, and waits idle:

```text
poo daemon: started
poo daemon: session avenor-coordinator
poo daemon: 1 feed(s)
poo daemon: idle
```

When `avenor feed broker` prints a JSON line to stdout, `poo` wakes the idle session and delivers `<feed name="avenor-inbox" ...>` to the model. The model can then reply via its registered tools. If the daemon is stopped with `SIGTERM` and started again with `--session avenor-coordinator`, it reattaches to the same session ID, restarts `avenor-inbox`, and resumes any unsettled run.
