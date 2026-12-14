# Spike: the Claude Agent provider shape in poo

A throwaway exploration of the provider shape OpenCode ships as
`claude-agent`: drive the Claude Code CLI as a subprocess, let the CLI own
the model call and the agent loop, and keep poo as the harness above it.
Nothing here is merged behavior; every design decision is annotated in the
package docs.

## What is here

- **`provider/clidriver`** — the generic "CLI provider" seam. Owns only what
  every scripted CLI agent shares: process lifecycle, env, stdin writer,
  stdout ndjson reader, stderr capture, wait, cancel. Knows no protocol, so
  conformance tests can prove the lifecycle against any scripted fake.
- **`provider/claudeagent`** — the Claude Code adapter. Speaks the CLI's
  stream-json protocol subset, implements `core.ChatTransport`, and maps
  CLI events to poo's stream items. `testdata/fakeclaude` is a scripted
  CLI double (session files, launch records, hang and error modes).
- **`core/model.go`** — `APICLIAgent` ("cli_agent") joins the wire APIs.
  The API name is the generic seam; the claude adapter is the only
  backend that ships and serves every cli_agent model, and a second
  backend is a new case in the dispatch.
- **`config/build.go`** — the `Runtime.Transport` dispatch case. The
  endpoint's URL field carries the **executable's path** — point it at a
  test binary and the seam runs without a real CLI — with
  `POO_CLAUDE_PATH` as the claude backend's environment override and
  `claude` on PATH as the fallback.
- **`internal/depcheck/depcheck.go`** — the server closure allowlist grows
  the two new packages.

## What the tests prove

`go test -race ./provider/clidriver/ ./provider/claudeagent/ ./config/`:

- The driver's lifecycle: a scripted turn comes back as one transcript, a
  cancelled process reports its kill, a CLI that ends without a result is
  visible, a missing executable fails to start.
- The adapter: deltas, usage (with cache reads), finish reasons, the
  resume of the CLI conversation across two requests, delegated tool calls
  surfacing as annotations but never as poo tool calls, error results,
  refused forks — and, end to end, a `core.Session` run through the
  transport that settles `end_turn` with the CLI's answer in the log.
- The build seam: settings that name a `cli_agent` model whose endpoint
  carries the fake's path resolve through the catalog, compose the
  transport through `Runtime.Transport`, and run the same session — the
  seam works against a test binary with no real CLI and no login.

## The design conclusions the spike sharpens

1. **History ownership is the cost.** The CLI is stateful and poo's
   transports are stateless; the transport bridges that by keying a CLI
   session per poo session and resuming it, sending only new messages
   rendered as one user turn. poo's store becomes a mirror. Any real
   version lives or dies on this seam.
2. **Compaction is outsourced, and recovery is taught.** poo's compaction
   strategies cannot take part: the compaction seam needs a fork — a
   byte-identical replayable request — which the CLI has no shape for,
   and a summary poo produced would have nowhere to go, since the CLI's
   conversation cannot be rewritten. So the CLI's auto compaction stays
   on and decides when, and a standing system paragraph teaches the model
   to recover summarized detail from the session store through the
   history tools its MCP servers serve — the pointer strategy's contract
   without its fork plumbing. The store's record must be worth reading:
   the transport passes `--replay-user-messages`, so the CLI's tool
   results echo back and ride into the transcript as annotations. The
   missing piece is reachability — `history` is a poo built-in the CLI
   cannot see — and the path is a `poo history` CLI subcommand wrapped
   by a cli-registry manifest, served through `cli-registry-mcp` by
   `--mcp-config`. The manifest's binding is `env:POO_SESSION_ID`, not
   the registry's `session:id`: the MCP server process is the CLI's, not
   poo's, so the session travels in the environment the transport
   already stamps (one more variable beside the entrypoint label).
3. **Delegated tool calls are observable but not governed.** They surface
   as thinking-kind annotations in poo's transcript, but they execute
   through the CLI's own MCP config (`--mcp-config`; the cli-registry
   stdio MCP server is the intended filler) — poo's sandbox and permission
   rules do not gate them.
4. **Turn delivery is at-least-once, on a result.** The sent-message
   count advances only when the CLI's result event arrives, so a CLI that
   consumes a turn and dies before its result sees the turn again on the
   next request. Which semantics a real version owes — at-most-once, with
   a lost-turn risk, or at-least-once, with a duplicate risk — is an open
   question the spike does not settle.

## Remaining gaps

Gaps a real version owes, roughly in the order they would bite:

1. **The protocol is verified against the fake only.** Every test runs the
   scripted double; the real CLI's event shapes, its handling of repeated
   `--append-system-prompt` flags, `--setting-sources ""` and the
   `--replay-user-messages` echo shape have never run. One live smoke
   session is the cheapest de-risking step.
2. **No version floor and no probe.** The stream-json protocol moves with
   CLI releases; OpenCode pins a minimum version and probes the model
   list. The spike does neither, and its error taxonomy (finish reasons
   mapped from result subtypes) is one release away from drifting.
3. **A process per turn.** Every request spawns a fresh CLI and resumes
   by session id, where OpenCode holds a long-lived process. The cost is
   CLI startup on every turn, and any warm state the CLI keeps dies with
   the process.
4. **No discovery.** Models are declared by hand in settings; the CLI
   could name the models and efforts it serves (OpenCode probes them into
   `claude-agent/opus#high`-style variants).
5. **Settings never grew the fields.** Effort, max turns, the MCP config
   path (currently `POO_CLAUDE_MCP_CONFIG`), and the entrypoint label are
   Options with no settings home; the endpoint-path and environment
   stopgaps carry them.
6. **Accounting is partial.** The transport reads the result's token
   counts and cache reads, and drops `total_cost_usd`, `num_turns`, and
   cache-write counts.
7. **The environment is the caller's.** The CLI and its tools inherit the
   full parent environment; a minimal environment naming only what the
   backend needs is the security follow-up.
8. **Untested edges.** Context cancellation mid-stream at the transport
   level, Windows, and assistant-side non-text blocks (they ride silently
   out of the turn renderer where a user-side one errors) have no tests.

## Try it against the real CLI

```sh
go run ./cmd/poo ... # not wired end-to-end; the transport is reachable
                     # from tests and from Runtime.Transport today
```

The transport is real `core.ChatTransport`; wiring a catalog entry and
settings fields for it is deliberately left out of the spike.

## Billing note

The transport sets `CLAUDE_CODE_ENTRYPOINT=poo` for the same reason
OpenCode sets its own name: the SDK/CLI default `sdk-*` label is metered
against a subscription's 5-hour window ~1.8–2.9x faster than named
surfaces (anthropics/claude-code#97074, open). Unverified for an arbitrary
name — measure before trusting a subscription login for heavy work.
