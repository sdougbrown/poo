---
title: Decision Hooks
description: Declare hook policies that match tool calls, gather probe evidence, ask the decision model typed questions, and return a typed decision or a policy fallback.
---

# Decision Hooks

A **decision hook** is a policy file, not code. It names one of `poo`'s [hook points](/extending/architecture#hook-points), the calls it matches, the evidence it gathers, and a small graph of typed questions. The [decision model](/capabilities/decision-model) answers those questions. Each answer then picks a terminal decision the core carries out.

Hooks never become a second lifecycle owner. A hook returns a typed decision or an error, and the existing owners do the rest. The core records the paired tool result, the finalizer settles the run, and the job owner closes a background job's completion signal.

## A complete `settings.yaml`

```yaml
# settings.yaml
version: 1

roles:
  chat: opencode-go/glm-5.3
  decider: typesafe/jev-latest

hooks:
  pre-push-gofmt:
    point: before_tool
    match:
      tool: bash
      command_contains: ["git push", "git commit"]
    max_fires_per_run: 3
    firing_timeout_ms: 8000
    on_uncertain: fail_open
    on_error: fail_open
    context:
      turns: 8
      include_tool_call: true
      include_working_dir: true
      probes:
        - name: unformatted_files
          command: ["gofmt", "-l", "."]
          timeout_ms: 3000
        - name: go_mod
          tool:
            name: read
            args: { path: "go.mod", limit: 30 }
    entry: is_pushing_go_code
    steps:
      is_pushing_go_code:
        timeout_ms: 1500
        question:
          kind: predicate
          instructions: "Is the pending bash command committing or pushing Go changes while unformatted_files is non-empty?"
          true: "committing or pushing while unformatted Go files exist"
          false: "safe to proceed"
        branches:
          "true":
            min_probability: 0.75
            next: classify_fix
          "false":
            min_probability: 0.5
            action: { kind: allow }
      classify_fix:
        timeout_ms: 1500
        question:
          kind: choice
          instructions: "Which instruction should be given to the agent?"
          choices:
            - { value: run_gofmt, description: "Tell the agent to run gofmt first" }
            - { value: allow_anyway, description: "False positive; allow the command" }
        branches:
          run_gofmt:
            min_probability: 0.70
            action:
              kind: deny
              message: "Unformatted Go files were detected. Run `gofmt -w .` before committing or pushing."
          allow_anyway:
            min_probability: 0.5
            action: { kind: allow }

profiles:
  strict-go:
    base: code
    hooks: [pre-push-gofmt]
  relaxed-go:
    base: strict-go
    hooks_disabled: [pre-push-gofmt]
```

Hooks declare inline under `hooks`, or in separate files named by `hooks_files`. A [profile](/configuration/profiles-and-prompts) turns hooks on: `hooks` selects names, and `hooks_disabled` drops names inherited from the base chain. Profiles with active hooks require `roles.decider`; if the role is unset, the build fails and names `roles.decider`. Command probes also require a linked executor matching `tools.bash.executor`.

## Points and their decisions

| `point` | Allowed `match` fields | Terminal `action.kind` | `fail_open` (default) | `fail_closed` | `fail_run` |
|---|---|---|---|---|---|
| `before_run` | `trigger` (`prompt`, `job`, `feed`, `limit_reset`) | `pass`, `append` (message) | `StartDecision{}` | refused | run fails |
| `before_tool` | `tool`, `class`, `command_prefix`, `command_contains` | `allow`, `deny` (message), `short_circuit` (message) | `Allow()` | `Deny(fail_closed_message)` | run fails |
| `after_tool` | `tool`, `class`, `command_prefix`, `command_contains`, `is_error` | `keep`, `annotate` (message), `replace` (message), `redact` | `Keep()` | refused | run fails, or the job fails |
| `after_turn` | `min_turn`, `interrupted` | `pass`, `append` (message), `stop` (message) | `TurnDecision{}` | `StopTurn(fail_closed_message)` | run fails |
| `before_settle` | `reason` (`end_turn`, `output_truncated`, `refusal`), `min_turn` | `accept`, `continue` (message), `stop` (message) | `Accept()` | `StopSettle(fail_closed_message)` | run fails |

A point refuses a matcher field or a decision it does not own. `before_run` and `after_tool` have no blocking decision, so `fail_closed` there is a spec error, not a silent `fail_open`.

`deny` hands the model a message beside the call's error result. `short_circuit` answers the call without running it, and its message is the result text. `redact` replaces the result text with the session's redaction notice. `append` at `after_turn`, and `continue` at `before_settle`, write a user message and send the run back to the model.

## Call matching

- An empty matcher fires on every activity at its point.
- `tool` and `class` are mutually exclusive. `class` is `read_only` or `side_effecting`.
- `command_prefix` and `command_contains` require a `tool`, and never appear together.
- `command_contains` matches if any listed substring appears in the command.
- The command is the tool's primary argument, compared as text with leading whitespace trimmed. A compound command matches its first part only, so `cd repo && git push` does not match `command_prefix: git`.
- A `command_prefix` uses the [permission rules](/operations/permissions-and-safety) grammar. Plain commands compare lexically, while absolute http(s) URLs compare in canonical form against the prefix's host or subdomains. One operator-written prefix therefore selects the same calls in a hook and in a rule. `command_contains` compares as written, never canonicalized.
- A command matcher on a tool with no primary argument fails the build, because every call would be unmatched.

An unmatched call costs nothing: no probes run and no decision-model call is made. Once the firing cap is reached, matching calls skip the decision model. They take the point's neutral decision instead (see [Caps and budgets](#caps-and-budgets)).

## Evidence and probes

`context.turns` adds the last N conversation turns, and `include_working_dir` adds the directory the session works in. Probes add facts kept apart from the conversation, keyed by name in the evidence.

`include_tool_call` adds the call the hook judges: its tool, class, summary, and arguments. The summary and arguments are the ones a permission ask shows, the same view the permission decider gets. They are not the model's own description of the call. The summary is clipped to 512 characters. An argument object past 8192 bytes keeps both ends of each long string value, with the middle elided. At `after_tool` the result is in the evidence whatever `include_tool_call` says, and its text is clipped to `poo.EvidenceOutputCap` (512).

| Probe | Reports |
|---|---|
| `command: [...]` | The exit status, plus the head of the command's combined output. |
| `tool: {name, args}` | The read-only tool's text, which the core caps at 8192 characters; the evidence carries it whole. Every cut is made on a rune boundary, so the text is valid UTF-8. |

Each probe runs either a command or a tool, never both, and a hook runs at most four probes sequentially. Probes default to a 3000-millisecond timeout when `timeout_ms` is omitted.

Tool probes accept `read`, `grep`, or `history`, and the session must offer the named tool. Disabled tools and background-only tools fail the build because hooks wait synchronously for each probe. Command probes run on the executor named by `tools.bash.executor`, inside the session's working directory with the session's scrubbed environment.

Probes should exit promptly on SIGTERM. The executor sends SIGTERM first, then waits a kill grace period (2 seconds for `local` and `bwrap`) before sending SIGKILL. Ignoring SIGTERM can cause a probe to overrun the hook's deadline.

### Probe trust model

A probe runs in the run's path, so its reach matches the session's. With the `local` executor a probe command is **not sandboxed**: it runs in `poo`'s own process space and reaches whatever `poo` reaches. Point `tools.bash.executor` at `bwrap` when a probe must be confined (see [the sandbox](/operations/sandbox)). Probes are operator-written policy rather than model output, so their argv carries the same trust level as the settings file.

The [permission engine](/operations/permissions-and-safety) does not see probes. Because probes skip permission asks, `deny` rules and `ask_outside_working_dir` apply only to model calls. Tool probes remain bounded by tool restrictions such as `restrict_to_working_dir` and `tools.protected_paths`. Confine command probes with the executor rather than permission rules.

A **nonzero exit code is evidence, not an error**. Tools like `gofmt -l` report findings with status 1, so hooks pass exit codes to the decision model instead of treating them as failures. A probe fails only when it cannot start, times out, is stopped, or calls a tool that returns an error; those failures follow `on_error`.

Evidence is bounded to 8192 bytes per command probe and 32768 bytes for the full payload. To fit within the limit, `poo` drops the oldest turns first, then halves the longest probe output. If the payload still exceeds the limit, the hook triggers `on_error`.

## Questions and confidence

A step asks one `predicate`, `choice`, or `score` question, and its `branches` map answer keys to a next step or a terminal action. A `predicate` answers `true` and `false`, a `choice` answers its choice values' text, and a `score` answers `"0"` through `"N-1"`. A step may name its own `timeout_ms`; otherwise its ask runs under the hook's firing timeout.

YAML reads an unquoted `true:` or `false:` as a boolean key, and an unquoted integer key such as `0:` as a number. The loader keeps each as the text it is spelled with. Predicate question descriptions (`true:` and `false:`) and score branch keys (`0:` through `N-1:`) are accepted unquoted, in inline settings and in `hooks_files`. Two keys that spell the same text, such as `True:` and `"true":`, are refused. The normalization applies to every settings YAML file, not only hooks.

The runner scores each answer key as `P(key)` times the reliability the answer carries, and takes the best one. The reliability is the transport's label mass when it reports one, which is how much of the distribution sat on the labels, and the endpoint's confidence otherwise. A tie, a best key no branch covers, or a score under the branch's `min_probability` is *uncertain*, and `on_uncertain` answers it. A reliability outside `[0, 1]`, a missing answer, or an invalid distribution is an *error*, and `on_error` answers it. `min_probability` sits above zero and at most one.

## Fail-open by default

Omitted policies default to `fail_open`, so an unanswered hook changes nothing. Silence from the decision model, probe failures, malformed answers, and oversized evidence all use this default.

| Policy | What the run does |
|---|---|
| `fail_open` | Takes the point's neutral decision and carries on. |
| `fail_closed` | Takes the point's blocking decision, worded by `fail_closed_message`. |
| `fail_run` | Fails the run with `hook_error` (exit code 22) through the core's finalizer. |

`fail_closed_message` is required when either policy is `fail_closed`, and refused otherwise. A `fail_run` error on a background job's late `after_tool` completion fails the job, not a run, because no run owns that call. An interrupted activity drops the hook's decision and is not a hook error.

## Caps and budgets

`max_fires_per_run` limits how many hook decisions take effect in one run, tracked in memory by the session's runner. Matching calls are judged until the cap is reached. Further matching calls skip the decision model and take the point's neutral decision. For example, a `deny` hook stops blocking after N denials so the model can retry.

Only decisions that change behavior count against the cap: neutral answers cost nothing, while `fail_closed` blocks count. Under concurrency, all in-flight calls are judged, and any call losing the race for the last slot takes the neutral decision. Late background completions count against their job rather than a settled run, and resumed sessions start with fresh counters.

| Bound | Value |
|---|---|
| Steps per hook | 8 |
| Probes per hook | 4 |
| Command probe output | 8192 bytes |
| Call arguments | 8192 bytes |
| Evidence | 32768 bytes |
| Probe `timeout_ms` | 3000 by default |
| `firing_timeout_ms` | 10000 by default |

The runner clamps a hook's budget under the session's hook timeout (`HookTimeout`, 30 seconds by default). It keeps the hook's own answer 2 seconds ahead of that deadline, and floors the budget at 500 milliseconds.

## A `before_settle` example

```yaml
# hooks/settle.yaml
hooks:
  keep-going:
    point: before_settle
    match:
      reason: end_turn
      min_turn: 2
    max_fires_per_run: 1
    on_uncertain: fail_open
    on_error: fail_open
    context:
      turns: 6
    entry: is_work_unfinished
    steps:
      is_work_unfinished:
        question:
          kind: predicate
          instructions: "Did the last turn leave a task the session was asked to finish?"
          true: "the task is unfinished"
          false: "the task is done"
        branches:
          "true":
            min_probability: 0.8
            action:
              kind: continue
              message: "The task is unfinished. Continue with the next step."
          "false":
            min_probability: 0.6
            action: { kind: accept }
```

Each `continue` spends one slot of `limits.max_continuations`; exhausting that budget settles the run with `hook_continue_limit` (exit code 12). Keep `max_fires_per_run` small on `before_settle` hooks.

## Where a hook is visible

Every question carries the ID `hook:<name>:<step>`, tying each decision record back to the hook and step that asked it. Messages injected by a hook carry the origin `hook:<name>` in the [session log](/reference/session-log-v0), separating hook guidance from model output.

Hooks without command probes report themselves as idempotent, allowing durable sessions to re-run them safely after a crash. Hooks with command probes are skipped during crash recovery because arbitrary operator commands may not be safe to repeat.
