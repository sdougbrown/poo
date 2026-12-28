---
title: Wire Protocol
description: JSON-RPC 2.0 over stdio, Unix sockets, or WebSockets, including session and run methods, server notifications, and permission asks.
---

# Wire Protocol

`poo serve` sends JSON-RPC 2.0 over stdin and stdout, one JSON object per line (NDJSON).
`poo server` uses the same framing over a Unix socket.
The public contract lives in `poo/wire/protocol`.
A [custom binary](/extending/custom-binary#serving-websocket-clients) can also serve one JSON-RPC message per WebSocket text message.

## WebSocket authentication

Use `wss://` outside a trusted local connection.
For a credential-based endpoint, send `Authorization: Bearer <token>` on the HTTP upgrade request.
The token cannot contain spaces or commas.
Rejected credentials return HTTP 401 with a JSON-RPC error whose `data.code` is `unauthenticated`.

If the endpoint permits in-band authentication, a browser can open the socket without that header.
Its first text message must be a `poo/authenticate` request with an ID:

```json
{"jsonrpc":"2.0","id":1,"method":"poo/authenticate","params":{"scheme":"token","credentials":"your-token"}}
```

The deployment chooses which schemes and credentials it accepts.
A successful reply has `result: {}`. A rejected request gets `data.code: "unauthenticated"` and the socket closes.
Wait for authentication to succeed before sending `poo/initialize`.

An [endpoint that authenticates the HTTP request itself](/extending/custom-binary#serving-websocket-clients) checks peer identity before the upgrade.
The endpoint ignores the `Authorization` header and does not accept `poo/authenticate`.
If it rejects the request, it returns HTTP 403 with the same JSON-RPC error and no `WWW-Authenticate` header.
Browser origin checks still apply. After the upgrade, send `poo/initialize` directly.

After a disconnect, authenticate and initialize again before calling `session/attach`.

## Handshake (`poo/initialize`)

After any transport authentication, `poo/initialize` must be the first wire request.
Calling any other wire method before the handshake succeeds returns `-32002` (`data.code: "not_initialized"`).

The client sends its supported `protocol_versions` (currently `[1]`), name, version, and `capabilities`:

```json
{"jsonrpc":"2.0","id":1,"method":"poo/initialize","params":{"protocol_versions":[1],"client":{"name":"my-client","version":"0.1.0","capabilities":{"permission_answers":true}}}}
```

If no protocol version is shared, the server returns `-32001` (`protocol_version_unsupported`). On success, the server returns the negotiated version, `build` metadata, `capabilities` (`decider`, `compaction`, `persistence`, `jobs`, `feeds`, `fork`, `history_origin`, and `attach` when the binary serves a shared hub), `profiles`, `default_profile`, and `roles`.

::: info Client capability: `permission_answers`
Only a client that declares `capabilities.permission_answers: true` receives `permission/ask` requests from the server. Clients that omit it are never asked—every ask falls back immediately, and `session/create` / `session/load` report a warning.
:::

::: info Client capability: `live_state`
When both the binary and the client declare `capabilities.live_state: true`, the server announces `capabilities.live_state: true` in the handshake result and serves `session/live_state` snapshots. The same client receives `session/live_state_changed` invalidations, reads `opening` on `session/create` and `session/load`, reads `history_before_seq` on `session/load`, and receives `ask_id` on permission history items. A client that omits the capability reads the exact traffic of a server without it, including the handshake result and `method_not_found` for `session/live_state`.
:::

::: info Client capability: `view`
A client declares `capabilities.view: {"version": 1, "slots": [...]}` to ask for the [view surface](#view-surface). The server announces `capabilities.view: {"version": 1}` when the binary links a view host and the client negotiated `live_state` too. A client that declares `view` without `live_state` is not refused; the server announces no `view`.
:::

## Strict parameter decoding

Every method decodes its `params` object strictly via `protocol.DecodeParams`:

- Omitting an optional field selects its default.
- Passing an explicit `null` for `params` or any field returns `-32602` with `data.code: "invalid_params"`.
- Passing an unrecognized field at any nesting depth returns `-32602` with `data.code: "unknown_field"`.

## Session methods

| Method | Purpose | Key behavior |
|---|---|---|
| `session/create` | Create a new session | Requires `working_dir`. Optional `name` is the session's name, recorded as its first `session.named` record. Optional `mode` must be in the handshake's `capabilities.persistence`. Response is queued before the event observer attaches, so no event arrives before the client learns `session_id`. Returns `lease_lost` if the store lease is lost before activation begins. The result lists the [skills invocable by name](/capabilities/skills#invoking-a-skill-by-name) in `skills`, as `name` and `description` pairs. The list includes hidden skills and is absent when the session offers none. `session/load` lists them the same way. |
| `session/load` | Open a recorded session | Requires `session_id`. The result carries the session's `name` when it has one. Recovers torn tails, reports `recovered_tail`, `interrupted_runs`, `warnings`, and any `pending_run` on durable sessions. Returns `lease_lost` if the store lease is lost before activation begins. For a client that negotiated `live_state`, the result also carries `opening` and `history_before_seq`. |
| `session/fork` | Branch a session into a new one | Announced as `capabilities.fork`; a binary without it answers `method_not_found`. Requires `session_id`. Optional `at_seq` is the record the cut falls at, defaulting to the last settled turn, and optional `session_dir` is where the source's records live. A cut inside a run, or at a pending ask, is refused with `fork_cut`. The source is read without taking its lock, so a live session forks. The new session lives beside the source, keeps the source's records up to the cut, and records the source and the cut as its `lineage`. The result is the load's, with `lineage` in it. |
| `session/resume_run` | Continue a durable session's pending run | Starts the pending run asynchronously and returns `{"run_id": "..."}`. Returns `no_pending_run` or `busy` when not applicable. |
| `session/get` | Inspect current session state | Returns FSM `state`, the session's `name` when it has one, `run_id`, active `jobs`, rendered `prompt` state, `reasoning`, `broken`, `pending_run`, `awaiting` status, and `lineage` for a session that was forked. |
| `session/list` | Page stored and live sessions | `limit` (default 50, capped at 500) and `before` page newest id first. Optional `live_only` restricts results to sessions hosted in this hub. Each row carries `session_id`, `name`, `working_dir`, `mode`, `created_at`, `last_activity`, and `open`. When available from the store listing, `last_run_id`, `last_reason`, and `last_settled_at` (RFC 3339 UTC) describe the last run to settle. Live-only rows without a store listing omit these fields. A later rename or a new run does not replace them. Hub-hosted rows also include `live`, `attachments`, `running`, `active_jobs`, and `active_feeds`. `has_more` indicates another page follows. On a hub without a `SessionLister`, it still serves live openings; a non-hub binary without a lister returns `method_not_found`. |
| `session/rename` | Set or clear a session's name | `session_id` and `name`. An empty name clears it. The name is at most 120 characters, with no control character. Allowed while a run is active, because the name is not part of the model's context; the `session.named` record and the `session.renamed` event are the result. |
| `session/configure` | Update session settings between runs | Refused with `busy` while a run is active. Steps apply in order (prompt, chat model, decider, reasoning), and a failing step keeps the earlier ones. |
| `session/compact` | Compact an idle session on demand | Synchronous call requiring `session_id`, with optional `instructions` and `strategy`. Refuses `busy`, `session_closed`, `compaction_unavailable`, or `compaction_failed`. Emits `compaction.started` and `compaction.ended`. Writes the compaction record and updates live state. Returns `compacted`, `strategy`, `form`, `replaced_turns`, `before_tokens`, `after_tokens`, and `replacement` (omitted for `native`). Returns `compacted: false` with `reason` when nothing is compactable. |
| `session/focus` | Read or set the repository the session works in | `dir` resolves to the repository root that holds it, and pins the focus there. `clear` drops the pin. Neither reads only. The session's `working_dir` never changes. |
| `session/history` | Page recorded session history | Requires `session_id`. Optional parameters: `before_seq`, `limit` (capped at `poo.MaxHistoryLimit`), and [`include_thinking`](#assistant-message-history). Pages backwards; returns `items` oldest-first and `has_more`. Permission items carry `ask_id` only for a client that negotiated `live_state`. A nested tool item names its parent call's handle in `parent`. An item that carries files lists them in `attachments` as `{modality, media_type, size, hash}` metadata, never their bytes. |
| `session/tool_input` | Read one tool call's full recorded input | Requires `session_id`, `run_id`, and `handle`. Returns `{"arguments":"..."}` without a preview cap, including nested calls. Missing identifiers return `invalid_params`; unknown sessions return `session_not_found`, closing sessions return `session_closed`. An unknown run returns `run_not_found`; a missing handle within that run returns `tool_call_not_found`. A response exceeding half the output queue’s byte limit returns `internal_error`, never a truncated success. No capability negotiation is required. |
| `session/feed_input` | Read one feed input's full recorded text | Requires `session_id` and `input_id`. Returns `{"text":"..."}` without a preview cap. Missing identifiers return `invalid_params`; unknown sessions return `session_not_found`, closing sessions return `session_closed`. An unknown input returns `feed_input_not_found`. A response exceeding half the output queue’s byte limit returns `internal_error`, never a truncated success. No capability negotiation is required. |
| `session/live_state` | Read a session's live state | Requires `session_id`. Returns `{opening, state}`, the state fitted to the response line's byte budget. Answers `session_closed` while closing, `session_not_found` after removal, and `live_state_too_large` when even the minimal form does not fit. A client that did not negotiate `live_state` is answered `method_not_found`. |
| `session/close` | Close a session and release locks | Settles the active run, stops feeds/jobs/MCP servers, releases the store, and returns `{}` on success or `store_error` on failure. Optional `if_idle: true` closes only when idle with at most one attachment, otherwise returning `session_busy` with live counts. A hub close retires the session for every attached connection. |
| `session/attach` | Attach to a live session | Requires `session_id`, optional `after_seq`. Replays the opening's retained events after `after_seq` as `event` notifications, then returns `{session_id, opening, replayed}` and streams live events. `session_id` names a session another connection opened: the opening is reused, and hints and snapshots keep their numbers. |
| `session/detach` | End this connection's attachment | Requires `session_id`. The session keeps running; the connection stops receiving its events. Answers `not_attached` when the connection holds no attachment. Both are methods only a hub-serving binary has: a private-hub server answers them `method_not_found`. |

### Assistant message history

An assistant message's `text` contains only the visible reply. Set `include_thinking: true` on each `session/history` request to receive recorded reasoning in `thinking` on the same item.
Render `thinking` before `text`, as separate content. A thinking-only message keeps its `seq` and omits `text`.

Older servers reject `include_thinking` with `unknown_field`. Retry without the parameter; those servers combine reasoning and reply in `text`.

### Live sessions and guarded close

Set `ListParams.live_only` to `true` on `session/list` to list only sessions this hub hosts, including ephemeral sessions.

In a `SessionRow`, `open` means any process holds a store lock or lease, or the session is live and ephemeral. Only `live` indicates that this hub hosts the session. The hub reports attached connections (`attachments`), whether a run is active (`running`), and counts of active jobs (`active_jobs`) and feeds (`active_feeds`). Rows omit false or zero values for these five local fields.

Set `CloseParams.if_idle` to `true` on `session/close` to leave the session open if another connection is attached or a run, job, or feed is active. The `session_busy` error data includes `attachments`, `running`, `active_jobs`, and `active_feeds`, even when zero or false. `attachments` includes the caller if attached. Omit `if_idle` for an unconditional close.

## Observer stream

With observation enabled for any [profile](/configuration/profiles-and-prompts#visibility-by-profile), `poo serve` opens a Unix socket in a private directory.
Other processes running as the same user can read it.

Look for `observe/*/wire.sock` under the [configuration directory](/configuration/settings-discovery), one socket per process.
On shutdown, poo removes the socket. After a crash, skip paths that refuse connections.
If the socket cannot be created, poo logs the failure and disables observation for that process; sessions still run without an observer socket.

Connecting subscribes to the whole process. You receive one JSON-RPC notification per line, starting with all visible sessions:

```json
{"jsonrpc":"2.0","method":"observe/update","params":{"sessions":[{"session_id":"example","working_dir":"/work","model":"chat","admission":"open","pending_permissions":0}]}}
```

Replace the previous list on every update. It omits sessions that are hidden or closed.
Each row includes `name` when set and `run_id` and `phase` while a run exists.

`pending_permissions` gives the number of unanswered asks. You receive no messages, tool arguments or permission details.
Rows come from [live state](#live-state), so a short run can finish between snapshots.

After 30 seconds without an update, the server sends `observe/heartbeat` and repeats it every 30 seconds while quiet:

```json
{"jsonrpc":"2.0","method":"observe/heartbeat","params":{}}
```

An update replaces the roster. A heartbeat keeps it intact, even when a session waits for a feed, tool or permission.
Never expire a session based on inactivity.

On disconnect or two minutes without either notification, discard only that connection's roster.
Reconnect for a fresh snapshot. Expiry affects the dashboard alone; sessions and background work continue.

Disconnect to unsubscribe. The socket accepts no requests, including `poo/initialize`. If you send data, the server closes the connection.

In Go, pass the connected socket to `client.NewObserver(conn)` and keep calling `Next()` for each replacement list.
`Next()` consumes heartbeats internally and returns a timeout error after two minutes of silence.
The [Go client](/extending/go-client) needs no attachment, history or view.

## Sessions that outlive the connection

A binary can serve its sessions from a hub shared across connections.
Then a session's lifetime is the process's, not one connection's: the
connection that opened it holds an attachment. A dropped connection ends
only its attachment, and another can pick the session up with
`session/attach`. The handshake announces `capabilities.attach` when it
does. Without `attach`, sessions close with the connection, as in `poo serve`.

The hub performs no per-connection authorization: every connection is
granted full read access to, and partial control over, every session the
hub holds. Spawn connections only at the trust level of a session's
opener.

`session/attach {session_id, after_seq}` replays the opening's retained
events after `after_seq` as `event` notifications, in sequence order,
then answers with `{session_id, opening, replayed}` and streams live
events. The opening is the one the session's create or load registered.
Reattaching preserves earlier hints and snapshots. A `live_state` client keeps its
revision tracking.

The hub bounds each session's replay buffer by event count and bytes.
`session/load` on a live session replays the retained tail.
`session/attach` and `run/inspect` return `attach_reset` for a cursor
below the buffer's floor.

A replay and its response must fit together in the receiving connection's
output queue. Otherwise `session/attach` or `session/load` returns
`attach_reset` without sending a partial replay or adding an attachment.
For clients that negotiated `live_state`, either refusal can include
`error.data.recovery`. If the extra data does not fit in the output queue,
the server sends the refusal without it. Other clients always receive the
original `attach_reset` without recovery data.

| Field | Use |
| --- | --- |
| `opening` | Match this opening against the live state and attach results. |
| `history_before_seq` | Start paging `session/history` with this exclusive `before_seq`. |
| `after_seq` | Pass this wire event cursor to `session/attach` after rebuilding. |
| `retained_after_seq` | Cursors below this value had expired when replay was refused. |
| `cause` | `cursor_expired` means the cursor fell behind retention. `replay_overflow` means the replay and response did not fit together. |

Page history below the cutoff, then pull `session/live_state`. Retry attach
from `after_seq`. Buffer the replay until the attach result confirms the
opening. If the opening changes or the retry returns another reset, discard
the incomplete rebuild and start again.

The history and replay cutoffs use separate sequence numbers. The history
cutoff bounds records; the replay cursor starts after the wire tail observed
at refusal. These are not an atomic checkpoint. Reconcile any overlapping
state by its logical identity. A cursor may expire or its replay may outgrow
the output queue before the client retries.

A permission ask reaches every attachment that negotiated
`permission_answers`, and the first valid answer wins. The connection whose
answer won reads the decision in the ask's own result. The others receive a `permission/resolved` notification carrying `session_id`,
`ask_id`, `decision` (`allow`, `deny`, `fallback`, or `defer`) and
`answered_by`, so their prompts retire. A `defer` retires the prompt without an answer. The run was cancelled or the ask's budget was cut. A client that
attaches while an ask is pending
receives the ask on attach, after the replay. A client that did not
negotiate `permission_answers` is never asked, and its absence never
stalls the ask.

## Run, job, and catalog methods

| Method | Purpose | Key behavior |
|---|---|---|
| `run/prompt` | Start a new run | Requires `session_id` and `text` (optional `attachments` and `delivered` metadata). See [image attachments](#image-attachments) for formats and limits. Returns `{"run_id": "..."}` immediately; watch progress via `event` notifications or `run/inspect`. A session accepts a new prompt as soon as the previous run's `run.settled` is emitted. By then the run's outcome is recorded and the session is idle. A store failure breaks the session instead, and the prompt is refused. `busy` means another run is still active. The run's `input.dropped` notifications follow its `run.settled`, before the next run's `run.started`. |
| `run/message` | Send input to an active run | Requires `session_id` and `text`, with the same optional `attachments` as `run/prompt`. `mode` is `"steer"` (default), `"interrupt"`, or `"follow_up"`. Returns `{"input_id": "..."}`. An input that reaches the model is reported by `input.delivered`, which precedes the run's own `run.settled`. |
| `session/event_attachments` | Page attachment metadata | Requires the retained event's `session_id`, `seq`, and `input_id`. Start with `offset` omitted or zero. Pass `next_offset` to fetch the next page. |
| `run/inspect` | Poll events and optionally wait for settle | Accepts `after_seq` and optional `wait: {"until": "settled", "run_id": "...", "timeout_ms": ...}` (default 30s). Returns `events`, `next_seq`, `has_more`, `state`, and `settled` or `timed_out: true`. |
| `run/cancel` | Cancel an active run | Requires `session_id` and `run_id`. Idempotent for already-settled runs; returns `run_not_found` for unknown IDs. |
| `run/background` | Move a live tool call to a background job | Requires `session_id`, `run_id`, and `handle`. Returns `{"job": "..."}` or `call_not_backgroundable`. |
| `job/cancel` | Stop a background job or feed | Requires `session_id` and `job` (e.g. `j1` or `feed:inbox`). Idempotent for unknown or finished jobs. |
| `models/list` | Return the effective model catalog | Accepts optional `refresh: true`. Returns `{"models": [...]}`. |
| `settings/get` | Return effective merged settings | Returns the post-override settings object. |

### Input submissions

When the server advertises `capabilities.input_submissions`, send a fresh `submission_id` with `run/prompt` or `run/message`. Use a nonblank string of at most 128 bytes. Keep it separate from the JSON-RPC request ID.

The server matches the method, text, mode, delivery note, and attachment sources in order, including any media types. An omitted mode is equivalent to `steer`.

If the ID and input match, the server returns the retained outcome without another admission or attachment lookup. Different input under a retained ID returns `submission_conflict`.

After losing a reply, reattach and look for the exact `submission_id` in replay.

- For prompts, `run.started` confirms admission and carries the `run_id`.
- For messages, `input.queued` confirms admission and carries the `input_id`. The `input.delivered` event also includes the submission ID.

Admission does not mean the model answered or even reached the input.

Call `session/submission` with `session_id` and `submission_id` when replay does not establish the outcome:

| `status` | Other fields | Client action |
|---|---|---|
| `accepted` | `run_id` for a prompt or `input_id` for a message | Use the original ID. Do not resend. |
| `refused` | `error_code` | Report the rejection. Use a fresh ID for corrected input. |
| `unknown` | None | Keep the send marked uncertain. Do not automatically resend, even with the same ID. |

`unknown` can mean the server never received the request, admission is still pending, or the server no longer remembers the outcome. Unrelated activity and silence prove neither acceptance nor rejection. Recheck after reconnecting or let the user decide whether to risk a duplicate.

The server keeps the last 256 recorded outcomes in memory per session opening. Once it evicts an outcome, a request using that ID can be admitted again.

Reconnecting to a shared hub preserves the window. Reopening the session or restarting the server clears it.

Empty text and invalid modes produce retained refusals. A transient failure, such as `not_running`, does not reserve the ID. A `busy` reply to an overlapping retry does not tell you whether the original attempt was accepted.

Set `wire.Options.OnSubmissionAccepted` to consume blobs after admission. The callback receives the session and submission IDs, the run or input ID, and the blob IDs in request order.

The callback runs once on admission, not on retries in the retained window. Resolution alone does not authorize consumption.

### Image attachments

`run/prompt` and `run/message` accept an ordered `attachments` array. Give each image exactly one source:

- `{"media_type":"image/png","data":"<base64>"}` sends the bytes inline as one base64 string.
- `{"blob_id":"photo-42"}` names an image the embedding binary can read. Use this form only when `poo/initialize` returns `capabilities.attachment_refs: true`.

You can mix these forms across items. `blob_id` must be a nonblank string. The wire treats it as an opaque ID, never as a path or URL. Both forms accept an optional `media_type` that must match the bytes. Each image must be PNG, JPEG, GIF or WebP.

A bad source, failed lookup, wrong type or oversized image rejects the whole input with `invalid_params`. A binary without a resolver rejects references with `unsupported_attachment`. A model without image input rejects either form with the same code.

One prompt or message accepts up to 10,000 images totaling at most 5 MiB of decoded bytes. Each occurrence counts, including repeated references. The same limits apply to inline, referenced and mixed inputs. Exceeding either limit returns `invalid_params`.

The output queue does not limit input admission. Size the queue for notifications too: one metadata entry per image can make a single event exceed `QueueBytes`. A transport failure after acceptance can prevent the client from receiving the input ID.

`run/message` targets the run active before lookup. A missing run returns `not_running`. A failed lookup returns `invalid_params` even if the run settled during lookup. After a successful lookup, admission returns `not_running` if the original run has settled. The message never moves to a later run.

Set `wire.Options.ResolveAttachments` to enable references. The resolver receives the session ID and all `blob_id` values in order, including repeats, once per input with references. Authorize every ID for that session, bound the batch and return one immutable byte slice per ID or fail the batch. The client never sees resolver errors.

Set `wire.Bounds.LookupSlots` to limit concurrent resolver calls per connection across all its sessions. Zero or a negative value selects `wire.DefaultAttachmentLookups` (three). Each batch uses one slot, regardless of the number of images. When all slots are in use, further requests with references get `busy` instead of waiting.

Honor context cancellation and set your own shorter I/O deadlines. The server cancels lookups when the connection ends and discards late results.

Keep lookups read-only. Resolution does not imply acceptance, and retrying a request can submit another input. Durable sessions record the image bytes, so a queued message can resume after the blob expires. History and input events show metadata, not IDs or bytes.

## Live state

A session's live state says where the session is: its admission, the run, the asks, jobs, feeds, model, context, usage, and the last compaction. It is not the transcript. The events say what happened, and the live state says what the session is doing now. Each field's owner publishes it when the change commits, so one logical operation steps the revision once.

`session/live_state` returns a snapshot with its `rev`. The snapshot deep-copies its feed values, so a client may keep it. The state is fitted to the response line's budget. The full state comes back when it fits. Otherwise the server sends a summary with a count per collection. When that does not fit either, it sends the minimal form: session id, admission, run and revision. Every fitted form carries `truncated: true`.

A client that negotiated `live_state` pulls state; it never receives it. The server pushes `session/live_state_changed` with the session id, the opening and the latest revision. The hint carries no data. It is coalesced to one per session opening, replaced in place by a newer revision, and evicted before any reliable line. An evicted hint is queued again once the output queue drains, so a hint never fails reliable traffic.

Client rule: track the highest `rev` you hold, pull when a hint exceeds it, and keep one pull in flight. Pull again when a hint newer than the response arrives meanwhile. Discard any response or hint whose `opening` is not the current opening for that session.

### Openings and the history boundary

Each registration of a session id on the wire is an opening with its own number. A reload of the same session is a new opening. Its hints and snapshot carry its number. The close of the old opening removes only its own registration.

`session/load` reports `history_before_seq` for a client that negotiated `live_state`: one past the last record the load recovered. A client pages `session/history` below it, and takes this opening's events from sequence 1. No record is then paged from the wrong opening. A durable continuation replays a recorded call under its recorded handle. A re-ask reuses the recorded ask id. A client therefore reconciles tool calls by `(run_id, handle)` and asks by `ask_id`, treating a repeat as the same logical row.

## View surface

The view surface lets a binary's view host render chrome, intents, a keymap, a palette and forms for a client. It is opt-in: a client that did not negotiate it receives no `view/update` and sends the same traffic as before.

A view is scoped to one session on one connection. Every `view/*` method resolves its session first and answers `session_not_found` or `session_closed` the way session methods do.

| Method | Params | Result |
|---|---|---|
| `view/open` | `session_id`, `width`, `height` | A `ViewSnapshot`: `view` (generation), `rev`, `theme`, `keymap`, `palette`, `intents`, `availability`, `slots`, `state`, `diagnostics` |
| `view/resize` | `session_id`, `width`, `height` | `{rev}` |
| `view/intent` | `session_id`, `intent`, `args?` | The routed method's result |
| `view/form` | `session_id`, `form` | A `FormSnapshot`: `form`, `schema`, `values`, `fields`, `conditions`, `derived` |
| `view/form_submit` | `session_id`, `form`, `values` | The routed method's result |
| `view/close` | `session_id` | `{}` |

A binary without a view host answers every `view/*` method with `method_not_found`. A client that did not negotiate `view` is answered `view_not_negotiated`. The host's own refusals are `view_not_open`, `unknown_intent`, `intent_unavailable`, `protected_intent`, `view_args_invalid`, `unknown_form` and `form_invalid`.

### View updates (`view/update`)

The server pushes `view/update` with `session_id`, `view`, `rev` and `full`, plus any of `slots`, `removed_slots`, `availability`, `intents`, `theme`, `keymap`, `palette`, `state` and `diagnostics`.

- A full update replaces everything the client holds for the view.
- A partial update patches it. Slots and availability entries replace by key, and `removed_slots` lists slots that are now empty.
- Every other collection replaces wholesale when present. An absent one is unchanged, and an empty one is sent explicitly to clear it.
- Generations rise per session. A client drops an older generation's updates, and applies an update only when its `rev` exceeds the last one applied.

A segment's `fg` and `bg` are a theme token name, a 0–255 index, or `"#rrggbb"`. A client refuses any other color value.

### Delivery

`view/update` lines share the output queue's hint class with `session/live_state_changed`. The rules match the hint's, so a view line never fails reliable traffic:

- Each session opening holds at most one queued view line, beside its live-state hint. A newer update replaces the queued line in place.
- The replacing line carries both updates, coalesced the way a client applies them, so a partial never drops the one it replaced.
- A reliable line that would overflow the queue evicts the oldest hint or view line first. A view line with no room is refused.
- An evicted or refused view line is reported to the host. Once the writer frees space, the host resends that session one full update.

### Embed a view host

`wire.Options.View` builds the connection's `wire.ViewHost` from a `wire.ViewConn`. With it nil, the server links no view surface.

The server tells the host about each session it registers, by create or load, before the client reads the answer. A `view/open` sent immediately after that answer therefore finds the session known. The host then hears the session's events, every successful `session/configure` on the connection, and `SessionClosed` once per session. `CloseAll` follows when the connection ends.

The host reaches the server through its `ViewConn`:

- `Dispatch` runs a method through the server's own dispatch. It refuses `poo/initialize`, `session/create`, `session/load` and the `view/*` methods.
- `SendView` queues an update and reports `SendQueued`, `SendCongested` or `SendClosed`. It never fails the connection.
- `OnDrain` registers the callback that names each session to resend once the queue drains.

### The stock view host

`poo serve` links the `viewhost` package whenever its factory publishes `live_state`. The host renders each session from that session's live state, plus a git status of its working directory and the connection's `models/list` catalog. The `state` it sends is that assembled client state.

- **Chrome:** `footer.left` shows the directory, the branch with its worktree markers, and the chat model with its reasoning level. The directory and the branch are the repository the session's `focus` names, which is its own directory until the session works in another repository. `footer.right` shows a job chip, the token usage, the cache rate, and the context fill. The job chip takes the `warn` tone while a feed restarts or has faulted. An estimated context count is marked `~` and set in italics.
- **Footer placement:** the client places the two footer slots itself. The left slot sits at the left edge and the right slot at the right edge; a footer slot's `align` does not position it.
- **Narrow terminals:** whole footer segments drop by priority, lowest first. The model is the last segment to go.
- **Intents:** availability comes from the base intent table over `client.Conditions`. The host leaves `ask.allow` and `ask.deny` to the client and refuses them with `protected_intent`. Each intent decodes its own arguments strictly. The host builds the routed params from the view's session and current run, so an extra field is refused with `view_args_invalid`.
- **Git:** while a view is open, the host runs `git status --porcelain=v2 --branch` every 4 seconds and after each turn and run ends. It uses the settings' executor and the environment a tool's child gets, with a 2-second timeout.
- **Plugins:** [UI plugins](/capabilities/ui-plugins) render slots in place of the built-in chrome, and add intents, key bindings, palette entries, and theme tokens.
- **Delivery:** updates are coalesced to one per 33 ms per view. A slot over 16 KiB is left empty and named in `diagnostics`. An update over 256 KiB carries the state's fitted summary form and a diagnostic.

## Server notifications and requests

### Catalog updates (`models/changed`)

When background discovery changes the catalog, the server sends `models/changed` with empty params (`{}`). Call `models/list` without `refresh` to read the new catalog without starting another probe. If a list request is still in flight, read again after it finishes. This notification applies to the connection, not a session.

### Event notifications (`event`)

The server pushes every session event as a JSON-RPC notification with `method: "event"`. `protocol.Event` marshals as a flat JSON object containing `session_id`, session-monotonic `seq`, `type`, `at`, and the event's own fields:

```json
{"jsonrpc":"2.0","method":"event","params":{"session_id":"01J...","seq":4,"type":"message.delta","at":"2026-01-01T00:00:00Z","run_id":"r1","text":"hello"}}
```

Event types cover the full lifecycle:

- **Runs & turns**: `run.started`, `run.settling`, `run.settled`, `turn.started`, `turn.ended`, `turn.interrupted`, `message.delta`, `provider.retry`
- **Inputs**: `input.queued`, `input.delivered`, `input.dropped`, `input.held`
- **Tools & permissions**: tool call/result events and permission ask/decision events
- **Jobs & feeds**: `job.started`, `job.ended`, `feed.started`, `feed.ended`

When an `input.queued` or `input.delivered` attachment list exceeds the wire budget, `attachment_count` replaces `attachments`. The event still carries its `input_id` and `seq`. Call `session/event_attachments` with the event's identifiers to recover the metadata in order. Pages never include file bytes. The last page omits `next_offset`.

Fetch pages while the event is retained. The server returns `event_not_found` if the sequence no longer identifies that input.

A `tool.call` event carries the call's `arguments` as the same capped text its `session/history` item holds, so a live client and a replay draw the call alike. A nested call's event names its parent call's handle in `parent`.

A feed's `input.delivered` event carries a capped preview of its rendered `<feed>` text in `text`. `elided_chars` counts the characters the preview cut. Other inputs omit both. Clients request the full recorded text only on demand through `session/feed_input`, identifying the input by `(session_id, input_id)`.

When the preview omits input, both the event and the history item report the count in `elided_chars`. Clients request full recorded arguments only on demand through `session/tool_input`, identifying the call by `(session_id, run_id, handle)`. Its `arguments` is a string containing the recorded JSON, including the JSON-string wrapper used for malformed tool input. The method reads active and reloaded sessions alike. History, events, and live-state previews remain bounded; fetching full input does not widen them.

Clients should ignore unknown event types for forward compatibility within protocol version 1.

Event notifications for a session can stop at `session/close`. The close
gives the session's observer a bounded time to send what it has not
delivered. An observer that is still sending when that time ends is
abandoned. The events it had not handed over are never sent, and a final
`run.settled` can be one of them.

If a run is already settling, `session/close` waits up to
`wire.Bounds.SettleWait` for its commit, including recording `run.settled`,
before fencing writes. A failed commit, an expired wait, or an error
releasing the store returns `store_error` instead of `{}`.

A pending `run/inspect` can still report the run's committed outcome if
its settle notification was never delivered. If no outcome is available
when the session closes, the wait returns `session_closed`. New calls to
`run/inspect` after the close returns receive `session_not_found`.

### Server-initiated requests

The server assigns each request an opaque string `id`, unique on that connection. The client echoes it in the response without parsing it. The logical identity lives in `params`, not in the transport ID.

### Permission asks (`permission/ask`)

A permission ask is a server-initiated request. Its logical identity is the pair `(session_id, ask_id)`:

```json
{"jsonrpc":"2.0","id":"srv-1","method":"permission/ask","params":{"session_id":"01J...","run_id":"r1","ask_id":"a1","tool":"bash","summary":"rm -rf build","class":"side_effecting","reason":"policy"}}
```

If the tool names an action, `permission/ask`, `permission.asked`, and the live ask include `action`. This is the prepared action, such as `clear` for a `cache` tool, not the client's decision.

For doom-loop asks, `reason` is `"doom_loop"` and `repeat_count` includes `exact` and `near` counts. The client responds with the request's `id` and a `protocol.AskResult`:

```json
{"jsonrpc":"2.0","id":"srv-1","result":{"decision":"allow"}}
```

`decision` must be `"allow"` or `"deny"`. An optional `message` string on a denial is shown to the model in the tool result and recorded in the session log.

RPC errors and invalid results do not answer the ask. If no valid answer arrives, the ask follows its normal cancellation or timeout path.

On a hub, each attachment that negotiated `permission_answers` receives the ask with an ID allocated on its own connection.
The first valid answer wins. Clients retire prompts on `permission/resolved` by matching both `session_id` and `ask_id`.

### Extension methods and notifications

A custom binary may link a [`wire.Extension`](/extending/custom-binary#wire-extension), which serves methods outside this contract and announces capability keys of its own. The traffic a client reads is unchanged in kind:

- The handshake's `capabilities` object carries the extension's keys beside the contract's. A client ignores a key it does not know. A key the contract already has is refused: the handshake answers `internal_error` rather than shadow the contract's key.
- A request for one of the extension's methods is answered like a built-in method. It dispatches off the reader goroutine, and its result or failure is the extension's. A method the extension does not serve, or any method when the binary links no extension, is answered `method_not_found`.
- An extension's result fields are spread into a method's result object. Each belongs under a capability the extension announced, so a client ignores the ones it does not know. A field whose key the result already holds is refused, and the method answers `internal_error`.
- An extension sends notifications under its own method names and may send `event` notifications of its own types. The server numbers those events with the same counter the session's own events use, so `seq` stays unique and increasing across both. An event the extension numbered above the counter's next is refused. This prevents counter overflow. A client ignores an event type it does not know. A type the wire reads for a run's outcome (`run.settling`, `run.settled`) is refused, so an extension cannot settle a run.

The extension cannot shadow a method the protocol serves or sends. `wire.Serve` refuses a built-in method, a `view/*` method, and a notification or request the server sends on its own.

## Published JSON Schema and fixtures

The wire contract includes a [JSON Schema](/schema/poo-protocol-v1.schema.json) generated from the Go types in `wire/protocol`. The checked-in schema lives at `docs/public/schema/poo-protocol-v1.schema.json`.

The root `oneOf` references named message definitions under `$defs`, such as `RunPromptRequest`, `EventNotification`, and `Response`. The method name distinguishes individual requests and notifications. Requests, including the server's permission ask, carry an `id`; notifications do not. Responses carry an `id` but no method name.

The schema closes each object to unknown properties. A validator pinned to an older copy rejects fields a later server adds. Validate against the schema that ships with the server, and treat unknown fields as additive.

Event variants such as `RunStartedEvent` also sit directly under `$defs`. They come from `protocol.EventPayloads` and are distinguished by `type`. The `$defs.methods` table comes from `protocol.Methods`: clients can look up a method's params schema and, for requests, its result schema.

- The generator lives at `cmd/poo-schema` (`go run ./cmd/poo-schema`). A protocol type that changes without the schema being regenerated fails `internal/genschema`'s drift test, which runs in CI.
- Next to the schema, the file `docs/public/schema/fixtures/conformance.ndjson` holds the recorded NDJSON of a conformance run. It includes the handshake, session, prompts, events, asks and closes, one JSON object per line. A client in any language tests its decoding against lines a real server produced. Re-record with `POO_RECORD_FIXTURES=<path> go test ./cmd/poo -run '^TestTheBinarySpeaksTheProtocol$'`. Remove the file first and run only one suite to avoid overwriting coverage.
- The conformance suite decodes every event it receives through the payload struct its type names. A payload outside the contract fails the run.

## `poo/wire/protocol` package

`poo/wire/protocol` imports only the Go standard library so external Go clients can depend on the wire contract without importing `poo` or any of its runtime packages. It exports:

- Envelope types: `Request`, `Response`, `Notification`, `Error`, `ErrorData`
- Method constants (`MethodInitialize`, `MethodSessionCreate`, `MethodSessionAttach`, `MethodSessionDetach`, `MethodRunPrompt`, `MethodPermissionAsk`, `MethodPermissionResolved`, `MethodEvent`, etc.), the method table (`Methods`) naming each method's params and result types, and the event payload registry (`EventPayloads`)
- Parameter and result DTOs for every method, including `LiveState` and its `Fit` method, plus `Event` with symmetric flat `MarshalJSON`/`UnmarshalJSON` and one payload struct per event type (`RunStarted`, `ToolCall`, `MessageDelta`, …)
- View surface types: `ViewSnapshot`, `ViewUpdate` and its `Coalesce` method, `Slot`, `Segment`, `Color`, `Theme`, `KeyBinding`, `PaletteEntry` and `FormSnapshot`
- JSON-RPC error codes (`-32700` to `-32603`, `-32000` `CodeServerError`, `-32001` `CodeVersionUnsupported`, `-32002` `CodeNotInitialized`)
- Machine-readable `ErrorData.Code` constants (`session_not_found`, `session_locked`, `lease_lost`, `busy`, `compaction_unavailable`, `compaction_failed`, `invalid_settings`, `unknown_model`, `unknown_profile`, `unknown_field`, `unsupported_attachment`, `live_state_too_large`, `attach_reset`, `not_attached`, `view_not_negotiated`, etc.)—clients should branch on `error.data.code` rather than parsing `error.message`

When embedding `wire.Serve`, configure transport backpressure and teardown limits via `wire.Bounds`. Defaults are 10,000 queued messages, 16 MiB queue bytes, 10s write stall, 5s drain, and 10s close settle wait. The hub's per-session replay buffer shares the queue's budgets: 10,000 events and 16 MiB of event bytes. These limits bound memory use per session.

## `poo/client` package

Use the [`client` package](/extending/go-client) to send requests and route answers, events, permission asks, and optional live-state updates. It imports only this contract and the standard library.

When embedding `wire.Serve`, configure transport backpressure and teardown limits via `wire.Bounds`. Defaults are 10,000 queued messages, 16 MiB queue bytes, 10s write stall, 5s drain, and 10s close settle wait.
