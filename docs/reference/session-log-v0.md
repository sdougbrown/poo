# Session log v0

A poo session log is an append-only JSONL file: one JSON object per line,
in the order the records were produced. This document is the contract a
consumer parses.

A session log holds one session. Creation is exclusive. If the file exists, the run fails before sending a request rather than appending a second session.

## Where a session's log lives

A logged session's log is `<dir>/<session_id>.jsonl`, and its lock is
`<dir>/<session_id>.lock`. An exclusive `flock` is held until the session closes and refuses a second process while the session is live. The kernel releases it if the holder dies. The lock file is never deleted, and a
lock file with no log beside it is a harmless leftover.

The store builds the log in a temporary file and renames it into place. An interrupted build leaves only the temporary file. Pruning removes it once it ages out.

On load, an accepted session truncates any incomplete final record. Bytes after the last newline do not form a record. A load refused for a closed log happens before truncation, so the log and any incomplete tail stay unchanged. Recovery appends records for unfinished work in the current recovery generation. Each outstanding tool call gets an `interrupted` result and its message. Each unanswered ask gets a denied `permission.answered`. An unsettled run gets `run.settled` with reason `interrupted`. A waiting run preserved by a clean `session.hibernated` record is not settled until its restore. A run before a `session.reopened` record is abandoned history, not recovered. Unfinished jobs and feed attempts get `job.ended` and `feed.ended` respectively, with outcome `interrupted`. If a `message` names an input in `input_id` but lacks a subsequent `input.delivered`, recovery adds that record. Inputs that never reached the model get `input.dropped` with reason `interrupted`. The recovery
appends only what is missing, so loading a session twice writes nothing
twice.

A delivery write that outlives the finalization's wait is a stalled
store. Finalization gives the message and its fate separate record budgets before deciding. A delivery within both budgets is not a stall. The wait cannot exceed two budgets. A stall breaks the session. The store failure becomes the run's reason unless cancellation wins. The records that land determine the input's fate on load under the two rules above.

The finalization and the close each attempt a bounded flush. If the stall persists at the bound, close reports `ErrCloseStalled`. A load applies those rules only to stored records. It cannot recover records the store never wrote or flushed.

The first record is always `session.created`, and it carries
`"format": "poo-session-v0"`. A consumer that does not recognise the format
should stop rather than guess.

## Common fields

Every record carries these three fields, from the same envelope:

| Field | Type | Meaning |
|---|---|---|
| `record` | string | The record's name, e.g. `"tool.call"`. |
| `seq` | integer | The session-monotonic sequence number. The first record is 1. Two complete records never share a sequence number. A write that fails without a complete record consumes no sequence number. Its partial bytes are discarded, so complete records keep dense consecutive numbers. |
| `ts` | string | The record's timestamp, RFC 3339 with nanosecond precision, in UTC. |

The record's own fields follow the envelope.

A record that someone produced also carries an `origin`:

| Field | Type | Meaning |
|---|---|---|
| `origin` | string | Who produced the record: `"user"`, `"model"`, `"tool"`, `"system"`, `"job"`, `"steer"`, `"interrupt"`, `"follow_up"`, `"compaction"`, `"notice"`, `"feed:<name>"`, `"feed:<name>[<field>=<value>]"` or `"hook:<name>"`. **Absent** on the records that no one produced: the session's own header, a run's boundaries, the usage accounting. |

## Record names

| Name | Written when |
|---|---|
| `session.created` | Once, first, when the session starts. |
| `run.started` | Once per run, when the run begins. |
| `system_prompt` | Once per run whose prompt differs from the previous one, with the whole prompt. |
| `message` | Once per message that enters the model's history. |
| `tool.call` | Once per tool call the model makes, before it runs. A call a running tool made through the nested seam is recorded here too, with the parent call's handle in `parent`. |
| `tool.result` | Once per tool call, after it runs. |
| `usage` | Once per provider request. |
| `provider.attempt` | Once per attempt of a request that failed. |
| `input.queued` | Once per input the session accepts. |
| `input.delivered` | Once per input that reaches the model. It follows the `message` that delivers the input, and that message names the input in `input_id`. |
| `input.dropped` | Once per input that never reaches the model. |
| `input.held` | Once per round of job results that were held instead of delivered. |
| `job.started` | Once per background job, when it is accepted. |
| `job.ended` | Once per background job, when it finishes or detaches. |
| `feed.started` | Once per attempt of a feed, when the attempt starts. |
| `feed.ended` | Once per attempt of a feed, when the attempt ends. |
| `tool.started` | Once per side-effecting tool call, when the call starts. |
| `run.resumed` | Once per run that resumes after a crash. |
| `run.waiting` | Once when a run enters the waiting state with a timed yield deadline. |
| `turn.hook` | Once per turn hook, at its start and at its end. |
| `feed.subscribed` | Once per feed instance, when it subscribes, and again when a call changes the prompt it screens its records with. |
| `script.saved` | Once per saved script definition revision. |
| `script.removed` | Once per removed script name. |
| `codemode.store` | Once per successful codemode run that changed the store. |
| `feed.unsubscribed` | Once per feed instance, when it unsubscribes. |
| `observer.dropped` | Once a second at most, per observer whose buffer could not take the events. |
| `turn.interrupted` | Once per turn an interrupt cut short. |
| `compaction` | Once per compaction a compactor produced. |
| `session.models_changed` | Once per model switch, between the runs. |
| `session.named` | Once per name set or cleared. The latest record wins. |
| `session.hibernated` | Once per hibernation, when an idle hosted session unloads with its absolute wake deadlines. The latest lifecycle record wins. |
| `session.restored` | Once per restore, when a hibernated session is restored and activates again. The latest lifecycle record wins. |
| `session.closed` | Once per close, when a kill closes a hibernated session to automated and ordinary revival. The latest lifecycle record wins. |
| `session.reopened` | Once per explicit reopen of a closed session. The latest lifecycle record wins. |
| `model.output_limit` | Once per learned output cap, when an endpoint rejects a request's `max_tokens`. |
| `decision` | Once per decision call, failures included. |
| `permission.asked` | Once per permission ask, when the run starts waiting for an answer. |
| `permission.answered` | Once per permission ask, when the answer arrives. |
| `run.settled` | Once per run, when the run ends. |

The fields of the records grow over time. Consumers must tolerate unknown fields. The current core writes the fields below, but later versions may add more.

## `session.created`

The first record of a log.

| Field | Type | Meaning |
|---|---|---|
| `format` | string | The record vocabulary. Always `"poo-session-v0"`. |
| `session_id` | string | The session's identifier. |
| `mode` | string | The persistence mode. `"logged"` for a `poo run`. |
| `created_at` | string | RFC 3339, UTC. |
| `working_dir` | string | The absolute directory the run works in. |
| `profile` | string | The profile the session was built from. Absent when the log was written before the field existed. |
| `roles` | object | The models the session talked to. See below. |
| `model` | object | The model the session talks to. See below. |
| `tools` | array of objects | The tools linked into the session, in call order. |
| `settings_hash` | string | The hash of the settings the session was built with. Absent when the log was written before the field existed. |
| `context_limit` | integer | The model's context window, in tokens. |
| `tools_mode` | string | How the run asks for tool calls: `"native"`, `"text"` or `"auto"`. |
| `reasoning_effort` | string | The `reasoning_effort` the run sends. Absent when it sends none. |
| `lineage` | object | The session this one was forked from, and the last record the fork copied. Absent on a session that was not forked. See below. |
| `build` | object | The binary that produced the session. |

`roles` holds the session's effective roles:

| Field | Type | Meaning |
|---|---|---|
| `chat` | object | The chat model. Absent when the session had none. |
| `decider` | object | The decision model. Absent when the session had none. |

A role holds model info: its `name`, its `model_id`, its `endpoint`,
its `api`, its `ops`, its `context_limit` and its `input_limit`. A session loaded by another binary keeps its original roles. Current settings do not override them.

`context_limit` is the whole window the prompt and the answer share, and
`input_limit` is the largest prompt the endpoint accepts, absent when it
takes its whole window. The prompt is bounded by the smaller of the two,
so a consumer that measures a prompt reads both.

`lineage` holds:

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session the fork was cut from. |
| `seq` | integer | The last record the fork copied: every record up to it is the source's, with its own sequence number and timestamp. |

`model` holds:

| Field | Type | Meaning |
|---|---|---|
| `id` | string | The provider's model identifier. |
| `endpoint` | string | The endpoint, without credentials. Absent when empty. Renamed from `base_url` before v1; older logs carry `base_url`. |
| `max_output` | integer | The model's output-token limit. Absent when unknown. |

The `endpoint` never carries credentials. The log omits userinfo from URLs that include a username and password.

A fork copies the source's lifecycle records normalized. A copied `session.hibernated` or `session.closed` record becomes a schedule-free `session.restored` record with the same sequence number, timestamp and `at`. A copied timer `feed.subscribed` record becomes a `feed.unsubscribed` record with the same sequence number, timestamp and origin, so the source's timer is historical in the child. A copied `session.reopened` record stays a recovery-generation boundary. When the original accepted prefix's latest lifecycle record is `session.closed`, its undelivered feed inputs and ended job results become `input.dropped` records after the copied records, at the next dense sequence numbers with the cut's timestamp, so the child keeps the killed generation's results as history and neither a load nor a restore queues them. Any other accepted prefix keeps its undelivered results live, so a load and a restore still queue them; results recorded later in the child recover normally in both cases. The source session itself is never changed.

Each entry of `tools` holds:

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The tool's identifier. |
| `class` | string | The tool's side-effect class: `"read_only"` or `"side_effecting"`. |
| `background` | string | The tool's background mode: `"allowed"` or `"always"`. Absent when the tool never runs in the background. |
| `idempotent` | boolean | `true` when the tool declares that it can run twice safely. Recovery uses this flag for calls without a recorded `class`. Absent when the tool makes no declaration. |

`build` holds:

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The binary's name. |
| `version` | string | The binary's version. |

## `run.started`

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run's identifier: a ULID (26 characters of Crockford base32, the time first). |
| `prompt_hash` | string | The hex SHA-256 of the prompt text. |
| `started_at` | string | RFC 3339, UTC. |
| `model_id` | string | The model the run talks to. |
| `max_turns` | integer | The turn limit. `0` means the run is unlimited. |
| `tools_mode` | string | How the run asks for tool calls. |
| `reasoning_effort` | string | The `reasoning_effort` the run sends. Absent when it sends none. |
| `trigger` | string | What started the run: `"prompt"`, `"job"`, `"feed"` or `"limit_reset"`. Absent on a log written before the field existed. |
| `jobs` | array of objects | The job results that started a job run. Absent on a prompt run. |
| `feeds` | array of strings | The feed instances whose inputs started the run, by label (`feed.started` names the form), in queue order. Absent when no feed's input started the run. A wake that carried both a job's result and a feed's input has the trigger `"job"` and names the feeds too. |

A `jobs` entry holds:

| Field | Type | Meaning |
|---|---|---|
| `job` | string | The job's identifier, e.g. `"j3"`. |
| `handle` | string | The handle of the tool call the job came from, e.g. `"r1"`. The call returned at once with a `started` outcome, and the job carries that call's handle. |
| `tool` | string | The tool the job ran. |
| `text` | string | The job's result, as the model reads it. |
| `outcome` | string | The job's outcome. |

## `message`

One message in the model's history. The messages in the log are the same
list the model sees: nothing is trimmed, rewritten or summarised.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the message belongs to. |
| `turn` | integer | The turn the message belongs to. `0` for the run's input. |
| `origin` | string | Who produced the message: `"user"`, `"model"`, `"tool"`, `"system"`, `"job"`, `"steer"`, `"interrupt"`, `"follow_up"`, `"compaction"`, `"notice"`, `"feed:<name>"`, `"feed:<name>[<field>=<value>]"` or `"hook:<name>"`. |
| `role` | string | The message's role: `"system"`, `"user"`, `"assistant"` or `"tool"`. |
| `content` | array of objects | The message's content blocks. |
| `attachments` | array of objects | The files the message carries, each holding `modality`, `media_type`, `size` and `hash`, so a reader of the log never hashes the bytes again. Absent when the message carries none. |
| `message_id` | string | The message's session-monotonic id, e.g. `"m7"`. Absent when the message has none. |
| `input_id` | string | The input delivered by this message. Absent on other messages and older logs. |
| `partial` | boolean | `true` when the message was cut short. Absent when it was not. |
| `cause` | string | Why the message was cut short: `"interrupt"` or `"provider_error"`. Absent unless the message is partial. |
| `delivery_note` | object | How much of the previous reply the user had seen. Absent when the message carries none. |
| `data` | object | The optional object a feed delivered beside the message's text. |

A partial message is the text a cut-short response carried. The
assistant's own tool calls in a partial response did not run, and the
calls that did not run are recorded as `skipped`.

`delivery_note` holds:

| Field | Type | Meaning |
|---|---|---|
| `message_id` | string | The assistant message the user had seen part of. |
| `upto_chars` | integer | How many characters of that message the user had seen, in code points over its text blocks. |
| `text` | string | The rendered note. It is prefixed to the text of the message, followed by a blank line, so the message's `content` holds it too. Empty when the whole reply was presented. |

The note is part of the record, so a replay shows exactly what the user
saw. The assistant message itself is never trimmed: the note is the
record.

Each content block holds:

| Field | Type | Meaning |
|---|---|---|
| `kind` | string | `"text"`, `"thinking"`, `"tool_call"`, `"tool_result"`, `"image"` or `"provider"`. |
| `text` | string | The block's text. Absent when empty. |
| `tool_call_id` | string | The provider's id for the call. Set on `tool_call` and `tool_result` blocks. |
| `name` | string | The tool's name. Set on `tool_call` and `tool_result` blocks. |
| `arguments` | object or string | A `tool_call` block's arguments. A JSON object when the model sent valid JSON, and a JSON string holding the raw text when it did not. |
| `is_error` | boolean | `true` when a `tool_result` reports a failure. Absent when false. |
| `media_type` | string | An attachment block's media type, e.g. `"image/png"`. |
| `data` | string | An attachment block's bytes, base64-encoded. |
| `provider` | object | The block's opaque provider companion. Absent when the block has none. |

A `tool_result` block's `text` is the model-facing text of the result.

A `provider` block holds:

| Field | Type | Meaning |
|---|---|---|
| `api` | string | The wire API the payload belongs to: `"chat_completions"`, `"responses"` or `"anthropic_messages"`. |
| `type` | string | The provider's own name for the payload, e.g. `"thinking_signature"`, `"reasoning"`, `"redacted_thinking"` or `"compaction"`. |
| `data` | any | The payload, verbatim. The core never interprets it. |
| `required` | boolean | `true` when a request cannot be made without the payload. Absent when false. |

A `thinking` block can also carry a `provider` field. This keeps an Anthropic thinking block's text and signature together, as they appear on the wire.

## `system_prompt`

The prompt a run rendered, whole. A prompt that differs from the previous
one is written; an unchanged one is not. A restored session uses the recorded prompt. It does not render the sections again.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the prompt belongs to. |
| `variant` | string | The variant the prompt rendered in. Absent when it rendered in the default one. |
| `text` | string | The whole rendered prompt. |
| `hash` | string | The hex SHA-256 of the text. |

## `tool.call`

A tool call the model made. The record is written before the tool runs, so
a log shows what the model asked for even when the tool never finished.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the call belongs to. |
| `turn` | integer | The turn the call belongs to. |
| `handle` | string | The call's handle within the turn, e.g. `"r1"`. |
| `tool` | string | The tool the model called. |
| `class` | string | Optional. The call's effective class: `"read_only"` or `"side_effecting"`. Recovery uses the tool's class from the session header if absent. |
| `summary` | string | The call's human-facing summary, as the `tool.call` event shows it. A bash call shows the model's `description`, or the command when it supplied none. **Absent** when the tool has no summary, and on a log written before the field existed. |
| `arguments` | object or string | The full arguments, in the same shape as a `tool_call` content block. The reserved `background` argument is kept here, even though the core removes it before the tool sees it. |
| `mode` | string | How the call ran: `"sync"` in the turn, `"job"` in the background, or `"nested"` from inside another call. Absent when the log was written before the field existed. |
| `parent` | string | The handle of the call that made this one, for a call a running tool made through the nested seam. The model-made call a script ran under, so a reader can walk the calls one script made. **Absent** on a call the model made. A nested call that never ran carries the parent and no `mode`, like any other call that did not run. |
| `script` | object | The saved script definition the call resolved, when it used one: `name`, `engine`, `revision` and `sha256` of the resolved source. Absent for inline calls. |

A nested call's result never becomes a `message`. The model never saw the call, so the log records the result outside the model's history. It goes back to
the tool that made the call instead, after the same before-tool and
after-tool hooks a model-made call goes through. Recovery also excludes calls with a `parent` from history when closing nested calls after a torn tail.

Nested calls use a fixed cap of 1,048,576 characters (`poo.NestedOutputCapChars`) instead of the session's context-relative caps. Their output never reaches the model directly. The tool that
made the call reads the whole result. The record's `text` and the
`tool.result` event's `text` are held to the session's observation cap,
with the rest counted in `elided_chars`. A cut `text` ends with a line
that says how many more characters went to the calling tool. A hook's
replaced original is cut the same way.

The record's `structured` payload is kept whole, so a tool whose
payload holds its output has that output in the log once. Bash's
capture always fits under the nested cap. `call_cli`'s stdout and
stderr share the cap, so two streams that pass it together are kept
as their heads and tails. A tool with no payload, such as read or
grep, has only the cut text.

## `tool.result`

The outcome of a tool call.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the result belongs to. |
| `turn` | integer | The turn the result belongs to. |
| `handle` | string | The call's handle within the turn. |
| `tool` | string | The tool that ran. |
| `class` | string | Optional. The call's effective class: `"read_only"` or `"side_effecting"`. Stores sync side-effecting results and use the header's class if absent. |
| `outcome` | string | `"ok"`, `"error"`, `"denied"`, `"skipped"`, `"cancelled"`, `"interrupted"` or `"started"`. |
| `text` | string | The model-facing text of the result. A nested call's text is held to the session's observation cap. |
| `elided_chars` | integer | The characters a nested call's `text` left out. Absent when the text is whole. |
| `structured` | any | The tool's side-channel payload. Absent when the tool has none. |
| `script_deps` | array of objects | Nested saved scripts in first-use order, once per revision: `name`, `engine`, `revision` and `sha256`. Absent for redacted results or no dependencies. |
| `original` | object | The result the tool produced, when a hook replaced it. Absent when no hook replaced it, and absent for a redacted result: the original of a redacted result never reaches the log. |
| `redacted` | boolean | `true` when a hook redacted the result. Absent when it did not. |
| `redacted_by` | string | The name of the hook that redacted the result. Absent unless the result was redacted. |
| `hooks` | array of objects | The after-tool hooks' decisions, in the order the hooks ran. Absent when no hook acted. A redacted chain's decisions carry no `text`. |

`original` holds:

| Field | Type | Meaning |
|---|---|---|
| `text` | string | The model-facing text of the result the tool produced. |
| `structured` | any | The tool's side-channel payload. Absent when the tool had none. |
| `is_error` | boolean | `true` when the result reported a failure. Absent when it did not. |

A `hooks` entry holds:

| Field | Type | Meaning |
|---|---|---|
| `hook` | string | The name of the hook that decided. |
| `action` | string | What the hook did: `"keep"`, `"annotate"`, `"replace"` or `"redact"`. |
| `text` | string | The text the hook added or substituted. Absent when the chain was redacted, and absent when the hook kept the result. |

An `error` outcome is recoverable: the model saw the text and the run
continued. A Bash timeout yields `error` so the model cannot mistake partial output for a completed command.

The `started` outcome belongs to a background job: the call returned at
once and its result arrives later as a message. The `denied`, `skipped`,
`cancelled` and `interrupted` outcomes arrive with the later stages that
produce them.

Only a load writes `interrupted`. It tells the model the call stopped with an unknown outcome. The message carries the result text and answers the model's call. After a reload, the model still sees a matching answer.

## `input.queued`

An input the session accepted. The record is written before the call
that accepted the input returns, so an accepted input is never lost: its
fate is in the records.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `run_id` | string | The run the input belongs to. Absent when the session had no run. |
| `input_id` | string | The input's identifier: a ULID. |
| `mode` | string | How the input is delivered: `"steer"`, `"interrupt"`, `"follow_up"` or `"feed"`. |
| `text` | string | The message text. |
| `attachments` | array of objects | The files the input carries, each holding `modality`, `media_type` and `data` (base64), so a held input survives a restart with what it carried. Absent when the input carries none. A feed's input and a client message that carries an image both write it this way. |
| `delivery_note` | object | How much of the previous reply the user had seen. Absent when the input carries none. Its `text` is empty when the reply was still streaming at acceptance; the delivered message carries the note rendered at delivery. |
| `data` | object | The optional object a feed delivered beside the text. The log keeps it so a held input retains its structure after a restart. |
| `on_idle` | string | What a feed's input does when the session is idle: `"wake"` or `"hold"`. A restored input acts on it. Absent for a client's input, and when the session's own policy applies. |
| `queued_at` | string | RFC 3339, UTC. |

## `input.delivered`

An input that reached the model.

The input's `message` commits delivery. Once that record lands, the input has reached the model. Refusing this subsequent record does not undo delivery. The load
writes the missing record from the message.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `run_id` | string | The run the input was delivered to. |
| `input_id` | string | The input's identifier: a ULID. |
| `mode` | string | How the input was delivered: `"steer"`, `"interrupt"`, `"follow_up"`, `"job"` for a background job's result, or `"feed"` for a feed's input. |
| `delivered_at` | string | RFC 3339, UTC. |

## `input.dropped`

An input that never reached the model. The reason is the run's final
settle reason, `backlog` when the feed's backlog cap dropped the input
with no run involved, or `interrupted` when a fork records a killed
generation's undelivered result as history.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `run_id` | string | The run the input belonged to. Absent when the session had no run. |
| `input_id` | string | The input's identifier: a ULID. |
| `mode` | string | How the input was accepted. |
| `reason` | string | Why the input was dropped. |
| `dropped_at` | string | RFC 3339, UTC. |

## `input.held`

Job results that were held instead of delivered. A held result waits
for the next run, or for the next load: it is never lost.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `run_id` | string | The run the results were held for. Absent when the session had no run. |
| `jobs` | array of strings | The jobs whose results were held, or the feeds whose inputs were held. A feed's entry is its origin, e.g. `"feed:inbox"`. |
| `reason` | string | Why they were held: `"on_idle"`, `"wake_limit"` or `"session_closed"`. |
| `held_at` | string | RFC 3339, UTC. |

## `job.started`

A background job was accepted and started. The record is the
acceptance: the job, the call it came from, the run that started it and
the tool it runs.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `job` | string | The job's identifier, e.g. `"j3"`. |
| `handle` | string | The handle of the tool call the job came from, e.g. `"r1"`. The call returned at once with a `"started"` outcome. |
| `tool` | string | The name of the tool the job runs. |
| `run_id` | string | The run that started the job. |
| `started_at` | string | RFC 3339, UTC. |

## `job.ended`

A job finished or the session released a service. The record preserves held results across crashes. For `cause: "detached"`, the process continues outside the session. The `jobs` call returns the detachment receipt instead of queuing a job result.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `job` | string | The job's identifier, e.g. `"j3"`. |
| `handle` | string | The handle of the tool call the job came from. |
| `tool` | string | The name of the tool the job ran. |
| `run_id` | string | The run that started the job. |
| `outcome` | string | How the job ended: `"ok"`, `"error"`, `"cancelled"` or `"interrupted"`. |
| `cause` | string | Why the job ended, when something else ended it. Optional: `"session_closed"` or `"detached"`. |
| `timed_out` | boolean | `true` when the job hit the jobs timeout. Absent when it did not. |
| `fatal` | boolean | `true` when the job failed with a fatal error. A run that receives the result settles `tool_fatal`. Absent when the job did not. |
| `input_id` | string | The id the queued result is delivered under. Empty for detached services. |
| `script_deps` | array of objects | Nested saved script revisions the job used, as in `tool.result`. Absent for redacted results or no dependencies. |
| `text` | string | The result the model reads. |
| `attachments` | array of objects | The files the result carries, each holding `modality`, `media_type` and `data` (base64), so a held result survives a restart with what it carried. Absent when the result carries none. An earlier build wrote this field as `images`, holding only `media_type` and `data`; a reader takes those as images. |
| `ended_at` | string | RFC 3339, UTC. |

## `feed.started`

One attempt of a feed started. A feed is a long-lived source that pushes
messages into a session, and the session owns its lifecycle: this record
names the attempt.

One instance's attempts never overlap, so the attempt's end is the next
`feed.ended` of the same origin. The `origin` is the instance's: the feed's
own `"feed:<name>"`, or `"feed:<name>[<field>=<value>]"` for an instance the
model started with `feeds` and `action: "subscribe"`.

On durable continuation, when `feeds` offers `subscribe`, restore replays pending `subscribe_feed` calls as `feeds` with `action: "subscribe"`. The recorded header and original calls stay unchanged.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `feed` | string | The feed's name, e.g. `"inbox"`. The `origin` names the instance. |
| `attempt` | integer | The attempt's number within the session and the instance, counting from 1. A loaded session continues past the recorded attempt numbers. A fresh subscription to an optional feed starts again at attempt 1. |
| `started_at` | string | RFC 3339, UTC. |

## `feed.ended`

One attempt of a feed ended. The record ends the attempt permanently. The record and event report failure, not a model message. A loaded session starts the feed's
next attempt under the next number, and a subscription's instance does not
start again on its own.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `feed` | string | The feed's name. |
| `attempt` | integer | The attempt's number within the session. |
| `outcome` | string | How the attempt ended: `"exited"`, `"failed"`, `"cancelled"`, `"suspended"`, `"session_closed"`, `"interrupted"`, `"expired"` or `"cutoff"`. |
| `error` | string | The runner's error, when it returned one. Absent when it did not. |
| `restart_in_ms` | integer | How long the session waits before the next attempt, in whole milliseconds, rounded up. Absent when no restart is scheduled. |
| `reason` | string | For an ad-hoc feed, why it stopped: `expired`, `cancelled`, `command_failed`, `start_failed`, `malformed_output`, `cutoff`, `wake_limit` or `failed`. Absent for configured feeds. |
| `ended_at` | string | RFC 3339, UTC. |

`exited` means the runner returned without an error, and `failed` means
it returned an error or panicked. `cancelled` means the `jobs` cancel action stopped
the attempt, and `session_closed` means the session closed under it, or
its store broke. `interrupted` is written by a load, never by a live
session: the process stopped during the attempt.

`suspended` means the filter failed closed. A nonzero exit or invalid output ends the attempt without a restart, regardless of policy. The `error`
names the fault.

`expired` means an ad-hoc feed stopped at its lifetime cap or wake budget. `cutoff` means the session's delivery budget stopped it.

A suspension wakes the session with a `feed` input of its own, and that
input is the report of how the feed went down. Its text is a `<feed>` element with `name`, `fault` and `log` attributes. `fault` names the code. `log` points to the attempt's filter diagnostics beside the session file. Those diagnostics never ride the
input. One suspension is one wake: a further fault that arrives before the
report is delivered joins it, and the report counts it.

## `tool.started`

The core writes `tool.started` before a side-effecting call can change anything. A read-only call writes none.

Recovery can replay a call marked `side_effecting` only if the log has no start record for it. Older calls without `class` use the session header's class and idempotence flag.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the call belongs to. |
| `turn` | integer | The turn the call belongs to. |
| `handle` | string | The call's handle within the turn, e.g. `"r1"`. |
| `call_id` | string | The provider's id of the call. The id the call answers, so a reader pairs the start with the call and the result by it. |
| `tool` | string | The name of the tool the call names. |

## `run.resumed`

A run resumed after a crash. The record names the phase the run stopped
in, so a reader of the log sees where the run picked up.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run that resumed. |
| `resumption_attempt` | integer | The resumption's number, counting from 1. |
| `from_phase` | string | The phase the run was in when it stopped: one of the session's states, e.g. `"executing"`. |
| `turn` | integer | The turn the run was in when it stopped. |
| `planned` | boolean | `true` when the resumption is a planned wake of a hibernated run, not a crash resumption. **Absent** for a crash resumption. |

## `run.waiting`

A run entered the waiting state with a wall-clock wake deadline from a timed `YieldResult` (custom embedder tools or earlier logs). A durable session restores the remaining deadline across a crash.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run that is waiting. |
| `turn` | integer | The turn that entered waiting. |
| `deadline` | string | The RFC 3339 (nano) UTC wall-clock time the wait expires. |
| `duration` | string | Optional positive Go duration label for the timeout wake message. |

## `turn.hook`

A turn hook's start or end. Each hook records its start and end. A crash can leave a start without an end. An end can report interruption.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the hook belongs to. |
| `turn` | integer | The turn the hook runs in. |
| `phase` | string | The hook phase: `"after_turn"`, `"before_settle"`, or `"recover_repetition"`. |
| `status` | string | The record's status: `"started"`, `"ended"`, or `"skipped"` for a hook a resumed turn left out because it is not safe to run twice. |
| `hook_index` | integer | The hook's position in the chain, counting from 0. |
| `reason` | string | The settle reason a `before_settle` hook runs for. Absent on `after_turn` records and on logs written before the field. |
| `interrupted` | boolean | `true` when the hook's turn was ended by an interrupt. Set on the hook's records along the interrupted path, so a crash between them keeps the fact on the started record. Absent when it was not. |

## `feed.subscribed`

A feed instance subscribed. The record precedes execution. It identifies the instance and supplies the scope and prompt a durable session needs to restore it. An instance whose `until_job` is set is not taken on
again: a running job does not survive a reload. A call that sets a prompt on a running instance writes
the record again, so the last one is the subscription the session would
repeat.

| Field | Type | Meaning |
|---|---|---|
| `feed` | string | The feed's name, e.g. `"inbox"`. |
| `instance` | string | The instance's identifier. |
| `scope` | string | The instance's scope. |
| `prompt` | string | The prompt the instance was started with. Absent when the instance was started without one. |
| `min_no_probability` | number | The drop threshold the prompt named. Absent when it named none, and the manifest's or the default applies. |
| `data` | array of string | The top-level keys of a record's data object the question is asked with. Absent when the prompt named none. |
| `once` | boolean | `true` when the instance stops after its first input. Absent when the instance keeps running. |
| `until_job` | string | The job whose end stops the instance. Absent when nothing but a stop ends it. |

## `feed.unsubscribed`

A feed instance unsubscribed. The record marks an unsubscribe. Durable sessions skip that instance on restore.

| Field | Type | Meaning |
|---|---|---|
| `feed` | string | The feed's name, e.g. `"inbox"`. |
| `instance` | string | The instance's identifier. |

## `session.hibernated`

A hosted session unloaded after staying idle with nothing to lose. The record carries the absolute wake deadlines a host restores it at. A restore arms the recorded instants and does not recompute them. A log whose latest lifecycle record is `session.hibernated` is dormant: a host may wake it.

| Field | Type | Meaning |
|---|---|---|
| `at` | string | RFC 3339, UTC: when the session hibernated. |
| `wakes` | array of objects | The absolute wake deadlines the session kept. **Absent** when it has none. |

Each `wakes` entry holds:

| Field | Type | Meaning |
|---|---|---|
| `kind` | string | What the deadline waits for: `"wait"` for a run's timed wait, or `"timer"` for a built-in timer instance. |
| `instance` | string | The timer instance's identifier. **Absent** for a `"wait"` deadline. |
| `at` | string | RFC 3339 with nanosecond precision, UTC: the exact instant the wake is due. |
| `schedule` | string | The timer instance's schedule. **Absent** for a `"wait"` deadline. |

## `session.restored`

A hibernated session was restored and activated again. The record follows `session.hibernated` and makes the session active with no wake schedule.

| Field | Type | Meaning |
|---|---|---|
| `at` | string | RFC 3339, UTC: when the session was restored. |

## `session.closed`

Closes a session to automated and ordinary revival until an explicit reopen. A kill ends a hibernated session: it cancels the wake schedule and closes the log. An ordinary load of a log whose latest lifecycle record is `session.closed` is refused with `session_closed` before truncation, recovery or auto-resume. A fork of a closed session is allowed: the copied lifecycle records normalize to `session.restored`, and the source stays closed.

| Field | Type | Meaning |
|---|---|---|
| `at` | string | RFC 3339, UTC: when the session closed. |
| `source` | string | What closed it: `"kill"` for an operator kill. **Absent** when the closer names none. |

## `session.reopened`

Explicitly reopens a closed session. An authorized reopen writes the record under the store's authority and makes the session active again. The record starts a new recovery generation: killed work from before it is history, not work to resume. Reopening an already active session loads it without another record.

| Field | Type | Meaning |
|---|---|---|
| `at` | string | RFC 3339, UTC: when the session reopened. |

## Workspace records

`workspace.saved` stores `name`, `path`, and optional `description` and `preset` names. `workspace.removed` stores the name. The last record for each name wins. Preset values stay in profile settings.

## `script.saved`

A named script was saved or replaced in the session. The record carries the definition revision and the full source at that revision, including superseded and removed revisions. A session log shared outside the session shares that executable source; `sha256` identifies each revision. A saved definition survives compaction and restore when the session retains its history; ephemeral sessions keep it in memory.

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The script's name. |
| `engine` | string | The executing tool: `"bash"` or `"codemode"`. |
| `description` | string | Optional one-line usage hint for this revision. |
| `source` | string | The definition's source code. |
| `sha256` | string | The hex SHA-256 of `source`. |
| `revision` | integer | The revision number, counting from 1 per name. |

## `script.removed`

A named script was removed. The name keeps its revision count, so a later save continues numbering.

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The removed script's name. |
| `revision` | integer | The revision that was current when it was removed. |

## `codemode.store`

One successful codemode run changed the session's codemode value store. A failed run writes no record. Records replay in log order: `delete` removes keys, then `set` writes JSON values. A resumed session sees the restored store.

| Field | Type | Meaning |
|---|---|---|
| `set` | object | JSON values stored by the run, by key. |
| `delete` | array of strings | Keys removed by the run. |

## `observer.dropped`

An observer's buffer could not take the events the bus published. While
the session is open the events are not lost: the observer reads them from
the session's own event log when it resumes. It still receives every
event once and in order.

`count` says how many buffer misses the observer had since the last
record. It is not the number of events the observer has left to read: a
missed event is counted once and then read from the log. A miss that
lands after the record is written is counted in the next record. The
number of events a [close](/extending/architecture#hook-points) left
undelivered is not in the record either. The close logs it in the warning
it writes for the abandoned observer.

The record is written at most once a second per observer, possibly while
the observer is still stalled. A slow observer then does not flood the
log. It is never delivered to an observer: the diagnostics must not cause
more of them. Records written by earlier versions counted events the
observer lost. The record type and its fields are the same, so a reader
cannot tell the two apart by shape.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `observer` | string | The observer whose buffer could not take the events. |
| `count` | integer | Buffer misses since the last record. The observer reads them from the event log. |
| `dropped_at` | string | RFC 3339, UTC. |

## `turn.interrupted`

A turn an interrupt cut short. The record follows the turn's end: a
client reads it as a note on the turn that just closed.

| Field | Type | Meaning |
|---|---|---|
| `session_id` | string | The session's identifier. |
| `run_id` | string | The run the turn belongs to. |
| `turn` | integer | The turn that was interrupted. |
| `input_ids` | array of strings | The inputs whose messages aborted the turn. |
| `interrupted_at` | string | RFC 3339, UTC. |

## `compaction`

What a compactor did. The store keeps every original record, and the
compaction record says what the model's view was replaced with.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the compaction belongs to. |
| `strategy` | string | The strategy that produced the compaction. |
| `compaction` | object | The compaction itself. Its shape is the strategy's form: `replace`, `rewrite`, `window` or `end`. |

## `usage`

The token accounting of one provider request. Each request whose stream started records the time to first token, even if the endpoint reports no token counts.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the request belongs to. |
| `turn` | integer | The turn the request belongs to. |
| `request` | integer | The request's number within the run, starting at 1. `0` for a request a compaction made, which is not one of the run's turns. |
| `input_tokens` | integer | The prompt tokens the endpoint reported. `0` when it reported none. |
| `output_tokens` | integer | The completion tokens the endpoint reported. `0` when it reported none. |
| `cache_read_tokens` | integer | The prompt tokens served from the provider's cache. **Absent** when the endpoint does not report it. |
| `ttft_ms` | number | The time to the first streamed token, in milliseconds. Measured by the transport, not reported by the endpoint. |
| `origin` | string | Absent for the run's own turn. `compaction` when a compaction strategy made the request: a fork that wrote a handoff, or the request that wrote a summary. |
| `sent` | object | What the request body carried, without its content. **Absent** for a compaction's request and for a CLI-agent transport, which renders no body. |

The `sent` object holds `items` (the number of history items), `bytes`, `hash` (the first 12 hex digits of the body's SHA-256) and `tail`. `tail` describes the last five items, oldest first. Each has `bytes` and `hash`, plus `type`, `role` and `phase` when the wire item has them.

The time to the first token is the time to the first *token*: a non-empty
text delta, a thinking delta or a tool call. A chunk that only announces
the assistant's role carries no token, so it does not start the clock.

Each provider request whose stream started gets a `usage` record. Even a stream that fails midway consumes tokens, and the record accounts for them. That includes the requests a compaction made, which carry the
compaction's origin so their share of the spend stays its own. A request
that failed before the endpoint's stream started has no usage record: no
token was spent on it. An endpoint that reports no usage produces no record here. The charge is an estimate, but the log preserves only what the endpoint reported.

## `provider.attempt`

One attempt of a provider request that failed. Every attempt is written,
the last one included, so a reader of the log sees what the request tried
and what each attempt failed with.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the request belongs to. |
| `turn` | integer | The turn the request belongs to. |
| `request` | integer | The request's number within the run, starting at 1. Every attempt record belongs to a turn's request. |
| `attempt` | integer | The attempt's number, counting from 1. |
| `error` | string | The failure's message. |
| `kind` | string | The provider error kind, when the failure is one. **Absent** when it is not. |
| `delay_ms` | integer | How long the transport waited before the next attempt. **Absent** when no retry followed. |

## `session.models_changed`

The session switched models. The switch happens between the runs, so a
reader of the log knows which model answered which turn.

| Field | Type | Meaning |
|---|---|---|
| `from` | string | The name of the model the session talked to. |
| `to` | string | The name of the model the session talks to now. |
| `warnings` | array of strings | What the caller should know about the switch. **Absent** when there was nothing to say. |
| `omitted` | array of objects | The provider blocks that are left out of the requests from now on, because they belong to another API. Each object holds `api`, `type` and `count`. **Absent** when nothing was left out. |

The history is never truncated by a switch. A view that does not fit the
new window is a warning, and the next run settles `context_exhausted`
unless a compaction restores room.

## `session.named`

The session's name was set or cleared. The latest record wins, and an empty
`name` clears it, so a reader folds the records in order and keeps the last
name it read. The record survives reload and compaction: it is a record of
the log, not of the model's view.

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The session's name, empty when it was cleared. |
| `named_at` | string | RFC 3339 time the name was set, in UTC. |

A rename is allowed while a run is active: the name is not part of the
model's context.

## `model.output_limit`

The session learned a model's output cap from an endpoint that rejected a
request whose `max_tokens` was above it. The session keeps the cap for the
requests that follow, and the record says why the value dropped.

| Field | Type | Meaning |
|---|---|---|
| `model_id` | string | The identifier of the model the endpoint rejected. |
| `previous` | integer | The `max_tokens` the rejected request asked for. |
| `limit` | integer | The `max_tokens` the endpoint accepts, which the session asks for from now on. |

A restored session applies the last record for the model it talks to,
unless that model declares its own limit.

## `decision`

One decision call. The record is written whatever the outcome was, so a
reader of the log sees the calls that could not be answered too.

| Field | Type | Meaning |
|---|---|---|
| `origin` | string | Who asked the questions. |
| `questions` | array of objects | The questions that were asked. Each holds `id`, `instructions`, and `kind` (`"predicate"`, `"choice"` or `"score"`) with that kind's own fields: `true`/`false`, `choices` (`value` and `description`), or `levels` (`label` and `description`). |
| `state_hash` | string | The hex SHA-256 of the state payload the questions were asked about. |
| `answers` | array of objects | The answers, when the call succeeded. Each holds `id` and `probabilities` (keyed `true`/`false`, by choice value, or by level index), and `choice`, `score`, `confidence` or `label_mass` when the endpoint reported them. **Absent** when it did not. |
| `outcome` | string | `"ok"`, `"deferred"` or `"invalid"`. |
| `error` | string | The failure, when the call did not succeed. **Absent** when it did. |
| `latency_ms` | number | How long the call took, in milliseconds. |
| `requests` | integer | The number of wire requests the call made. **Absent** when the decider did not report one. |
| `at` | string | RFC 3339, UTC. |

## `permission.asked`

The ask a run is waiting on. The record is written when the run starts
waiting, before any asker has answered.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run that is waiting. |
| `ask_id` | string | The ask's logical identifier within the session, not the wire request's ID. |
| `tool` | string | The name of the tool the model called. |
| `action` | string | The action the tool reports after preparing the call. **Absent** when the tool names no action. |
| `summary` | string | What the call does, as the permission ask shows it. A bash call shows the command, never the model's `description`. **Absent** when the tool has no summary. |
| `class` | string | The call's effective class: `"read_only"` or `"side_effecting"`. **Absent** when the tool names none. |
| `reason` | string | Why the call is being asked about: `"policy"` or `"doom_loop"`. **Absent** when there is none. |
| `repeat_count` | object | The doom loop's counts, for a doom-loop ask: `exact` and `near`. **Absent** for a policy ask. |
| `script` | object | The saved script definition the call resolved, when the call used one: `name`, `engine`, `revision` and `sha256`. |
| `deadline` | string | The wall-clock time, RFC 3339 with nanosecond precision, when the ask expires. **Absent** when the ask has no deadline, and on a log written before the field existed. |
| `fallback` | string | The decision an expired ask resolves to: `"allow"` or `"deny"`. It is the request's effective fallback, so an ask that names none resolves to `"deny"`. **Absent** on a log written before the field existed. |

## `permission.answered`

The answer that resolved an ask. It follows its `permission.asked`, and it
is written whatever the decision was.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run the answer belongs to. |
| `ask_id` | string | The ask the answer resolves. **Absent** for a doom loop's deterministic action, which answers no ask. |
| `decision` | string | `"allow"` or `"deny"`. |
| `answered_by` | string | Who answered: an asker, the chain's fallback, the policy's own action, or `"cancelled"` for a run that ended. |
| `provenance` | string | How the ask was resolved: `"answered"`, `"timeout"`, `"default"`, `"no_asker"`, `"cancelled"` or `"interrupted"`. |
| `reason` | string | Why the call was being asked about. **Absent** when there is none. |
| `message` | string | The note the answer carried for the model. For a policy ask, the model saw the message in the refused call's result. For a doom-loop ask, the model sees the loop's refusal instead. The record keeps the message. **Absent** when the answer carried none. |
| `attempts` | array | Outcomes in asker chain order. **Absent** when no asker ran or an older version wrote the record. |

Each attempt has an `asker` name and an `outcome`: `allow`, `deny`, `defer`, `error`, `timeout`, `cancelled`, or `interrupted`.
A valid model answer also has `allow_probability`. A `defer` with this field means neither probability met its threshold.
An `error` does not include raw provider text. A `timeout` means the attempt or chain budget ran out.

## `run.settled`

The end of a run. The run's outcome is recorded and the session is idle
before the event goes out, so a client may prompt again at once. A store
failure breaks the session instead: the outcome may not exist, and a
prompt returns the broken-session error.

This record is the last record of a run only when the run dropped no
input. The `input.dropped` records of the inputs that never reached the
model follow it, and those records precede the next run's `run.started`.
They are the only records the run's end orders.

A background job the run started can outlive it: `detail.jobs_running`
lists the jobs still running when the run settled. Each one's `job.ended`
record follows this one, whenever the job ends, so it can land among a
later run's records. It carries the `run_id` of the run that started the
job, not the run that is going when it lands.

| Field | Type | Meaning |
|---|---|---|
| `run_id` | string | The run's identifier: a ULID (26 characters of Crockford base32, the time first). |
| `reason` | string | The settle reason. See below. |
| `detail` | object | Why the run settled. |
| `turns` | integer | The number of provider requests the run made. |
| `settled_at` | string | RFC 3339, UTC. |

`detail` holds:

| Field | Type | Meaning |
|---|---|---|
| `source` | string | The condition that settled the run. |
| `text` | string | The human-readable explanation. Absent when there is none. |
| `losing` | array of strings | Other candidates that lost the precedence order. Absent when there were none. |
| `provider` | object | Set when a provider request failed. |
| `handoff` | string | The note a compactor wrote when it refused to compact. Absent when the run did not settle that way. |
| `undelivered_input` | array of objects | The accepted inputs that never reached the model. Absent when there were none. |
| `jobs_running` | array of strings | The jobs that were still running when the run settled. Absent when there were none. |
| `result` | any | The payload of a valid `finish` call, when the run settled as finished. Absent otherwise. |
| `usage` | object | The run's token accounting: the sum of what its requests reported. Absent when no request reported usage. |

A `usage` entry holds:

| Field | Type | Meaning |
|---|---|---|
| `input_tokens` | integer | The prompt tokens the requests reported, in total. |
| `output_tokens` | integer | The completion tokens the requests reported, in total. |
| `cache_read_tokens` | integer | The prompt tokens the providers served from their caches, in total. Absent when no request reported one. |

A `undelivered_input` entry holds:

| Field | Type | Meaning |
|---|---|---|
| `input_id` | string | The input's identifier: a ULID. |
| `mode` | string | How the input was accepted: `"steer"`, `"interrupt"` or `"follow_up"`. |

`provider` holds:

| Field | Type | Meaning |
|---|---|---|
| `kind` | string | The failure class, e.g. `"context_length"` or `"server"`. |
| `status` | integer | The HTTP status. Absent when the failure was not a response. |
| `code` | string | The provider's own error code. Absent when it sent none. It also holds the kind a failure had before it was reclassified: an `interrupted_stream` keeps the kind it broke in here. |
| `retry_after_s` | integer | How long the endpoint asked the client to wait, in seconds. Absent when it said nothing. |

### Settle reasons

The reasons are a closed set, and the exit code is the process's exit
code. The precedence is the order of the table: a run collects a
candidate from every source, and the highest-precedence one wins at the
commit point.

| Precedence | Reason | Exit | Meaning |
|---|---|---|---|
| 1 | `cancelled` | 130 | The run was cancelled. |
| 2 | `store_error` | 23 | The session's store failed. The session becomes broken. |
| 3 | `hook_error` | 22 | An executable hook failed or missed its deadline. |
| 4 | `tool_fatal` | 21 | A tool failed with an error that means the environment is unusable. |
| 5 | `provider_limit` | 24 | The provider refused for quota or plan reasons. The session is not broken. |
| 5b | `provider_error` | 20 | A provider request failed and cannot be retried, or the retry budget was spent. |
| 6 | `context_exhausted` | 13 | The context window is full. |
| 7 | `hook_continue_limit` | 12 | The `BeforeSettle` hooks asked for more continuations than the run allows. |
| 8 | `max_turns` | 11 | The run hit its turn limit. |
| 8b | `budget_exhausted` | 14 | The run hit a token or time budget. |
| 8c | `invalid_turns` | 15 | The model reached the consecutive invalid-turn limit. It requested tool calls but sent none, or its calls did not parse. |
| 8d | `refusal` | 16 | The provider declined the request instead of answering it; the run did not produce an answer. |
| 9 | `finished` | 0 | The model called the `finish` tool with a valid result. |
| 9b | `stop_requested` | 0 | A hook or a stop condition asked the run to stop. |
| 10 | `output_truncated` | 10 | The provider stopped on the output-token limit. |
| 11 | `end_turn` | 0 | The model stopped on its own. |
| — | `interrupted` | — | The run's outcome is unknown: the process stopped while the run was going. It is never produced live; a load writes it for a run that never settled. |

`provider_limit` and `provider_error` share a precedence level, because
a single failed request produces only one of them.

A cancellation and a deadline are the same outcome: the run was stopped
before the model finished, and both settle `cancelled`.

`detail.source` names the condition. The values the core writes:

| Source | Meaning |
|---|---|
| `end_turn` | The model stopped on its own. |
| `refusal` | The provider declined the request instead of answering it. |
| `output_truncated:default` | The provider stopped on the output-token limit, and the request carried poo's default for the model's context window, because the model declares no `max_output`. The detail's text names the `max_tokens` the request carried and the setting that raises it. |
| `output_truncated:model` | The provider stopped on the output-token limit, and the request carried the model's own `max_output`. |
| `output_truncated:context` | The provider stopped on the output-token limit, and the request carried the room the context window had left, which was under the model's output limit. The detail's text gives the estimated prompt size and the window. |
| `output_truncated:endpoint` | The provider stopped on the endpoint's own output limit: the request body carried no `max_tokens`, because the endpoint takes none. |
| `max_turns` | The run hit its turn limit. |
| `max_run_tokens` | The run hit its token budget. |
| `max_duration` | The run hit its wall-clock budget. |
| `empty_turns` | The model reached the bound on consecutive turns with no tool call or answer text (empty tool-call turns or thinking-only stops). The detail's text says how many turns. A run that mixed unusable turn kinds is named for its last turn. |
| `unparsed_calls` | The model reached the bound on consecutive turns whose tool calls did not parse. The detail's text says how many turns. A run that mixed the two kinds of unusable turn is named for its last turn. |
| `truncated_turns` | The model reached the bound on consecutive turns whose response stopped on the output-token limit before a complete call arrived, with `limits.truncation_retries` retries already spent. The detail's text says how many turns. |
| `no_output_room` | The computed `max_tokens` was under 256, so the request was never sent. |
| `prompt_limit` | The estimate plus the reserve was over the endpoint's input cap, so the request was never sent. |
| `compaction_failed` | The compactor failed when the next request could not go out. |
| `provider:context_length` | The endpoint reported that the request was too long. It is recognised whatever status the endpoint sent it with, including a 5xx. With a compactor, the run compacts once and retries. This requires no partial answer and no pending interrupt. A handoff strategy forks the refused request, which fails, so the run settles with the refusal. Without those conditions the run settles as before. |
| `provider:<kind>` | The provider request failed with that kind. |
| `finish` | The model called the `finish` tool with a valid result. |
| `before_settle` | A `BeforeSettle` hook stopped the run, or the run asked for more continuations than it allows. |
| `after_turn:<name>` | An `AfterTurn` hook stopped the run. |
| `stop_condition` | A stop condition matched. |
| `cancel:context` | The run's context was cancelled. |
| `cancel:deadline` | The run's context deadline passed. |
| `cancel:client` | The client cancelled the run. |
| `cancel:close` | The session closed while the run was active. |
| `store` | The session's store refused a record. |

## Reading a log

A consumer reads the file line by line and decodes each line as a JSON
object. It keys off `record` and must tolerate unknown fields. Newer logs can add records and fields.

A log written by an earlier core is still readable. Fields added after the first version are optional. Older logs omit `message_id`, `input_id`, `delivery_note` and `trigger`. Treat absent values as unknown.

Older binaries reject a record name they do not know. The lifecycle records `session.hibernated`, `session.restored`, `session.closed` and `session.reopened` are written when a session hibernates, restores, closes or reopens. Hibernation is opt-in and off by default; an explicit reopen needs no hibernation setting.

The order of the records is the order of the events. A `tool.call` is
always followed by its `tool.result`. A `run.started` is normally followed
by a `run.settled` within its recovery generation. Two cases leave it
without one: a waiting run preserved by a clean `session.hibernated`
record, which settles only when its restore does, and a run abandoned by
an explicit `session.reopened` record, which stays historical. One feed
instance's attempts never overlap, so
a `feed.started` is followed by its `feed.ended` before that instance's
next `feed.started`. The core writes the settle record itself, so
a run that was cancelled, or whose provider failed, still ends with one.
Every record is written under a context of its own, bounded at 5 s, so a
cancelled run still records what it did. A `usage` record the store
refuses is dropped rather than ending the run. Only a store that refuses
the run's other records stops it before its `run.settled`.

## The tools' observations

A `tool.result` carries the tool's own text in `text`, and the tool's
side-channel payload in `structured`. The two tools the skeleton ships
have these shapes.

The bash tool's payload is the observation the model reads, as JSON:

| Field | Type | Meaning |
|---|---|---|
| `returncode` | integer or null | The command's exit status. Null when the process was killed, which is the case for a timeout. |
| `timed_out` | boolean | Whether the command hit its timeout. |
| `signal` | string | The name of the signal that terminated the process, such as `SIGKILL`. Absent when the process exited normally, timed out, or was cancelled. |
| `elapsed_s` | number | The command's wall time in seconds, rounded to 0.1 s. Present at 30 s or more when the command did not time out. |
| `output` | string | The output, when it fits under the observation cap. |
| `output_head` | string | The head of the output, when it was elided. |
| `output_tail` | string | The tail of the output, when it was elided. Past the capture limit it is a disjoint rolling suffix from the command's actual end. |
| `stderr` | string | The error output, when it fits under the observation cap. |
| `stderr_head` | string | The head of the error output, when it was elided. |
| `stderr_tail` | string | The tail of the error output, when it was elided. Past the capture limit it is a disjoint rolling suffix from the stream's actual end. |
| `elided_chars` | integer | The characters dropped from the middle. Absent when the output was not elided. |
| `stdin_incomplete` | boolean | True when the command exited before reading all supplied stdin. Absent otherwise. |
| `truncated` | boolean | True when the output passed the 1 MiB capture and the middle was dropped. Absent otherwise. |
| `output_file` | string | Path to a temporary file holding the complete raw stdout stream. Present when output was omitted or truncated. |
| `stderr_file` | string | Path to a temporary file holding the complete raw stderr stream. Present when error output was omitted or truncated. |
| `hint` | string | Guidance for timeouts, incomplete stdin, elided output, or the dropped end when `truncated` is set. Absent when none apply. |

The observation cap and `elided_chars` are counted in characters, not
bytes, and a cut never splits a rune. A byte that is not part of a valid
character counts as one character. The output is captured up to 1 MiB,
and a capture cut that lands in the middle of a character drops the
partial one. Bytes the command printed are otherwise kept as they are.

The read tool's payload is the range the model saw. Its text carries a
header naming the range, such as `[path · lines 1–2000 of 5312]`, and the
body below it. The header shows `· capped` if the output cap stopped the read. An offset beyond the file gives an empty range. A line is truncated at 2000 characters, counted in characters,
and a cut never splits a rune. A carriage return at the end of a line is
stripped, so a file with CRLF endings reads the same as one with LF
endings.
