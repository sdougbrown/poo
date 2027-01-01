---
title: Architecture
description: Package layout, stdlib-only core dependency boundary, session FSM states, hook points, and provider-neutral message model.
---

# Architecture

Poo is a modular Go agent harness designed as a library first. The core package owns the agent loop, tool registry, hook points, event stream, and session lifecycle. Everything else—tools, executors, providers, persistence stores, and the wire server—is an opt-in package wired at compile time. What a binary does not link cannot be reached at runtime.

## Package layout

Packages are grouped by subsystem:

### Core and contracts

| Package | Role |
|---|---|
| `poo/core` | Core agent loop FSM, tool registry, hooks, event stream, and session lifecycle |
| `poo/core/prompt` | System prompt vocabulary: named sections, variants, and template environment |
| `poo/core/decide` | Decision-model contract: questions, answers, `Decider`, and recording wrapper |
| `poo/safety/exec` | Executor contract (`Executor`, `Command`, `Process`), registry, and env scrubbing |
| `poo/safety/hook` | Declarative decision hooks: the spec check, the probe runner, and the runner that adapts a hook to the five points |
| `poo/safety/protect` | Protected-path matcher shared by tools and permission policy |
| `poo/pootest` | Exported test helpers: scripted transport, in-memory sink, stub decider, scripted compactor |
| `poo/workspace/{protocol,remote,host}` | Remote workspace protocol, authenticated client dialer, and workspace host behind the `WorkspaceDialer` composition seam |

### Tools and execution

| Package | Role |
|---|---|
| `poo/tool/*` | Opt-in tools: `read`, `edit`, `write`, `grep`, `bash`, `cliregistry`, `callmcp`, `codemode`, `fetch`, `finish` |
| `poo/safety/exec/bwrap` | Linux bubblewrap sandboxing executor |
| `poo/ext/codemode/*` | Opt-in codemode engines (`quickjs`, `starlark`) |
| `poo/config/profile/*` | Named tool profiles (`code`, `search`, etc.) with default prompt and permission posture |

### Providers, permissions, and persistence

| Package | Role |
|---|---|
| `poo/provider/*` | Provider seam, model catalog (`provider/catalog`), embeddings (`provider/embed`), and wire transports (OpenAI, Anthropic, etc.) |
| `poo/safety/perm` | Permission engine: tool call policy, doom-loop detection, and asker chain |
| `poo/safety/perm/decide` | Permission asker backed by a decision model |
| `poo/session` | Session persistence seam: store, versioned codec, history projection, and locking |
| `poo/session/sqlite` | Opt-in SQLite session store |

### Extensions and integrations

| Package | Role |
|---|---|
| `poo/ext/cli` | CLI registry catalog and manifest loader |
| `poo/ext/compact/*` | Context compaction strategies (`mine`, `pointer`, `summary`, `handoff`, `native`) |
| `poo/ext/feed` | Feed manifest loader, environment builder, and stdout record runner |
| `poo/ext/lsp` | LSP client and manifest loader |
| `poo/ext/mcp` | MCP client: server lifecycle, tool dispatch, resource feeds, and relaunch loop |
| `poo/ext/mcp/manifest` | `mcp.json` manifest loader, launch templates, and resource feed declarations |
| `poo/ext/skill` | Skill directory discovery and `SKILL.md` frontmatter loader |

### Server, wire, UI, and CLI

| Package | Role |
|---|---|
| `poo/wire/protocol` | Public JSON-RPC 2.0 wire contract: method names, error codes, and request/result DTOs |
| `poo/wire` | JSON-RPC 2.0 server over stdio |
| `poo/wire/conformance` | Black-box protocol conformance suite and exported fake provider endpoint |
| `poo/client` | Shared wire-protocol client connection, state, and intents |
| `poo/ui/*` | Interactive frontends (`ui/tui`, `ui/repl`, `ui/viewhost`) |
| `poo/server` | `wire.Factory` implementation bridging `config` and `wire` |
| `poo/config` | Opt-in settings loading, schema validation, and runtime assembly |
| `poo/cmd/poo` | Reference headless CLI and `poo serve` binary |

## Stdlib-only core rule

The core package (`poo/core`) depends only on the Go standard library plus `poo/core/prompt`, `poo/core/decide`, and `poo/internal/scopeschema`—each of which imports only the standard library. Several contract packages are also strictly standard-library-only so clients and extensions can depend on them without pulling in the rest of the module:

- `poo/wire/protocol`
- `poo/core/prompt` and `poo/core/prompt/agentsmd`
- `poo/core/decide`
- `poo/safety/exec`
- `poo/safety/protect`
- `poo/internal/caps`
- `poo/internal/scopeschema`
- `poo/ext/mcp/wire`

`internal/depcheck` enforces these boundaries during `go test`. It inspects each checked package's non-test dependency closure via `go list -e -deps -json`. The test suite fails if any package imports an unapproved internal or third-party dependency. For example, only `poo/ext/mcp` may import the MCP Go SDK. A binary that omits an MCP launcher never links that SDK.

See [Build Your Own Binary](/extending/custom-binary#the-closure-gate) for how custom binaries enforce their own dependency exclusions.

## Session FSM

A session moves through a closed set of explicit states (`core.State`). Consumers add behavior through hooks rather than introducing new states.

| State | Meaning |
|---|---|
| `idle` | The session has no active run. |
| `requesting` | The run is requesting a response from the provider. |
| `streaming` | The provider's response stream is arriving. |
| `executing` | The run is executing tool calls requested by the model. |
| `compacting` | The run is compacting the conversation view before the next request. |
| `waiting` | The run is open while waiting on background jobs it started. |
| `settling` | The run is finalizing and recording its settle outcome. |
| `settled` | The run has completed; a new prompt transitions back to `requesting`. |

All state changes pass through a single transition function checked against the legal transition table (`core.IsLegal`):

| From | Allowed next states |
|---|---|
| `idle` | `requesting` |
| `requesting` | `streaming`, `executing`, `compacting`, `requesting`, `waiting`, `settling` |
| `streaming` | `executing`, `requesting`, `compacting`, `waiting`, `settling` |
| `executing` | `executing`, `requesting`, `compacting`, `waiting`, `settling` |
| `compacting` | `requesting`, `waiting`, `settling` |
| `waiting` | `requesting`, `compacting`, `settling` |
| `settling` | `settled` |
| `settled` | `requesting` |

Once a run enters `settling` or `settled`, background work from the ending run cannot move it backwards; only a subsequent run moves `settled` back to `requesting`.

## Hook points

Hooks extend the session lifecycle without altering the FSM. Every hook receives a `core.HookContext` carrying the session ID, run ID, turn number, read-only `HistoryView`, `ContextBudget`, and optional `Decider`. Hooks may append to history through their return decisions, never mutate prior messages in place. The context also carries `WorkingDir`, the directory the session's tools work in, and `ReadOnlyTools`, a bounded probe over the `read`, `grep` and `history` tools.

| Option / Interface | When it runs | Decisions / Effect |
|---|---|---|
| `WithSessionStart` (`SessionStartHook`) | Once when the session is built, before the first run | Append messages, edit system prompt sections (`StartDecision`) |
| `WithBeforeRun` (`BeforeRunHook`) | At the start of every run, before the first provider request | Append messages, edit system prompt sections (`StartDecision`) |
| `WithPolicy` (`PolicyHook`) | Before all other `BeforeTool` hooks; reserved for the permission engine | `Allow()` or `Deny(detail)` only; exempt from hook deadline |
| `WithBeforeTool` (`BeforeToolHook`) | After argument preparation and policy check, before tool execution | `Allow()`, `Deny(detail)`, or `ShortCircuit(ToolResult)` |
| `WithAfterTool` (`AfterToolHook`) | After a tool call finishes, before the model sees the result | `Keep()`, `Annotate(text)`, `Replace(ToolResult)`, or `Redact(ToolResult)` |
| `WithAfterTurn` (`AfterTurnHook`) | At the end of every turn, including interrupted turns | `AppendMessages(...)` or `StopTurn(detail)` |
| `WithBeforeSettle` (`BeforeSettleHook`) | When the model stops on its own | `Accept()`, `Continue(Message)`, or `StopSettle(detail)` |
| `WithStopCondition` (`StopCondition`) | At every turn end after the tool batch finishes | Ends the run when matched |
| `WithObserver` (`Observer`) | On every session event, in order | Read-only observation; never settles a run |
| `WithSessionAttach` (`AttachFunc`) | Once during live session construction (including resume), before feeds or runs | Attach session-owned subsystems (such as MCP servers) and return a close function |

Hooks that are safe to re-run after a crash mid-hook on durable sessions may implement `core.IdempotentHook`. Hooks that do not implement it are never re-executed on recovery.

`WithObserver` is not a hook: an observer sees the session's events, and nothing it returns changes a run. While the session is open it receives every event once and in order. The close gives it two seconds to finish the backlog it was handed. The close then gives up on the observer: the events it has not taken stay in the [session log](/reference/session-log-v0). No `Observe` call starts after the close that stopped the bus returns, and a call already running when the budget ran out may still be running. A second `Close` that runs while the first is still stopping the bus returns at once.

`HookContext.WorkingDir` is the directory the session's tools work in, which a session may choose for itself. `HookContext.ReadOnlyTools` runs a bounded probe over the session's own `read`, `grep` and `history` tools: the probe starts no tracked call, writes no record, and raises no permission ask. A declarative [decision hook](/capabilities/decision-hooks) receives both fields, and the `safety/hook/` package runs it at one of these points.

## Provider-neutral message model

The core maintains a single provider-neutral message representation for all supported wire APIs. It carries text, tool calls, tool results, reasoning or thinking blocks, opaque provider blocks, and image attachments. Transports translate this model to and from Chat Completions, OpenAI Responses, and Anthropic Messages without leaking provider-specific types into the core.

For the exact round-trip mapping across all three APIs, see [Wire API Mapping](/reference/wire-api-mapping).
