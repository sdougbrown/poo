# AGENTS.md

`poo` is a modular Go agent harness: a headless CLI + interactive REPL and an embeddable Go library.

**Core philosophy:** Many JS-written harnesses promote a *self-improving* agent. `poo` promotes an *engineered* agent—compile-time composition, explicit FSM states, closed settle reasons, transparent history, and verifiable contracts.

## Start Here (Do Not Blindly Grep `core/`)

`core/` holds `package core` (~65 `.go` files). Before grepping source files, read:

- `docs/public/llms.txt` — one-line map of every documentation page.
- `docs/reference/settings.md` — every `settings.yaml` key, its type, and its default.
- `docs/reference/cli.md` — every CLI command, subcommand, and flag.
- `docs/configuration/reasoning-and-sampling.md` — custom model reasoning (`mode`, `param`, `reasoning_levels`), sampling, and transport quirks.

## Feature & Package Map

| Subsystem | Source of Truth | Docs Page |
|---|---|---|
| Core loop, FSM, hooks, message model | `core/` (`state.go`, `execute.go`, `modelinfo.go`) | `docs/extending/architecture.md` |
| Settings schema, discovery & validation | `config/settings.go`, `config/schema/settings.umpire.json`, `config/checks.go` | `docs/reference/settings.md`, `docs/configuration/settings-discovery.md` |
| Models catalog, probing & `models.yaml` | `provider/catalog/`, `config/modelsfile.go` | `docs/configuration/models-and-catalog.md`, `docs/reference/models-file.md` |
| Providers, embeddings & auth (`codex`, `opencode`, `ollama-cloud`, `typesafe`) | `provider/*`, `provider/embed/`, `cmd/poo/login.go`, `cmd/poo/auth*.go` | `docs/configuration/providers-and-auth.md`, `docs/reference/wire-api-mapping.md` |
| CLI commands, flags, front door & daemon | `cmd/poo/app.go`, `cmd/poo/flags.go`, `cmd/poo/daemon.go` | `docs/reference/cli.md`, `docs/operations/limits-and-exit-codes.md` |
| Interactive UI (`tui`, `repl`, `viewhost`) | `ui/tui/`, `ui/repl/`, `ui/viewhost/` | `docs/getting-started/repl.md` |
| Profiles, system prompts & skills | `config/profile/*`, `core/prompt/`, `ext/skill/`, `core/systemprompt.go` | `docs/configuration/profiles-and-prompts.md`, `docs/capabilities/skills.md` |
| Feeds & `poo daemon` | `ext/feed/`, `core/feed.go`, `cmd/poo/daemon.go`, `core/subscribe_feed.md` | `docs/capabilities/feeds-and-daemon.md`, `docs/reference/manifests.md` |
| Context compaction (`mine`, `pointer`, `summary`, `handoff`, `native`) | `ext/compact/*`, `core/compaction*.go` | `docs/capabilities/compaction.md` |
| Decision model (`roles.decider`) | `core/decide/`, `safety/perm/decide/`, `core/decider.go` | `docs/capabilities/decision-model.md` |
| CLI registry & non-CLI script tools | `ext/cli/`, `tool/cliregistry/` | `docs/capabilities/cli-registry.md`, `docs/reference/manifests.md` |
| MCP servers & resource feeds | `ext/mcp/`, `ext/mcp/manifest/`, `tool/callmcp/` | `docs/capabilities/mcp-servers.md`, `docs/reference/manifests.md` |
| Codemode (QuickJS WASM & Starlark) | `ext/codemode/*`, `tool/codemode/` | `docs/capabilities/codemode.md` |
| Built-in tools & background jobs | `tool/*`, `core/jobs.md` | `docs/capabilities/tools-and-jobs.md` |
| Permissions, hooks, doom loop & bwrap sandbox | `safety/perm/`, `safety/protect/`, `safety/exec/bwrap/`, `safety/hook/` | `docs/operations/permissions-and-safety.md`, `docs/operations/sandbox.md` |
| Sessions, durability, SQLite & log v0 | `session/`, `session/sqlite/` | `docs/operations/sessions-and-durability.md`, `docs/reference/session-log-v0.md` |
| Wire protocol, server, client & conformance | `server/`, `client/`, `wire/`, `wire/protocol/`, `wire/conformance/`, `pootest/` | `docs/extending/custom-binary.md`, `docs/extending/wire-protocol.md`, `docs/extending/conformance-and-testing.md` |
| Evals & Harbor Terminal-Bench adapter | `evals/harness/`, `evals/`, `evals/harbor/`, `cmd/poo-eval/` | `docs/reference/evals.md` |

## Architecture Invariants

- **Stdlib-only core:** `poo/core`, `poo/core/prompt`, `poo/core/decide`, and `poo/wire/protocol` import only the Go standard library. `internal/depcheck` enforces this in `go test`.
- **Compile-time composition:** Opt-in packages wire in at compile time via `server.New`. Do not introduce runtime plugin loading or global registries that leak unlinked tools.
- **Transparent history:** Compaction writes a visible replacement and keeps the session store intact. Never rewrite stored history silently.
- **Verification commands:**
  ```sh
  mise exec -- go vet ./...
  mise exec -- go test -race ./...
  ```

## Updating Documentation When Features Land

Keep `docs/` in sync in the same PR that changes user-facing behavior:

1. **Settings changes (`config/settings.go`):** Update `docs/reference/settings.md` and the relevant guide in `docs/configuration/`, `docs/capabilities/`, or `docs/operations/`.
2. **CLI flags or subcommands (`cmd/poo/app.go`, `flags.go`):** Update `docs/reference/cli.md` and `docs/operations/limits-and-exit-codes.md` (if exit codes or limits changed).
3. **Manifests (`ext/feed/`, `ext/cli/`, `ext/mcp/manifest/`):** Update `docs/reference/manifests.md` and the matching capability guide.
4. **New pages:** Add YAML frontmatter (`title`, `description`), register the page in both `docs/.vitepress/config.mts` (sidebar) and `docs/scripts/generate-llms.mjs` (section list), and link it from `README.md` if it is a top-level entry point.
5. **Self-link `poo`-specific terms:** On first mention in a page, link concepts specific to `poo` (such as roles, profiles, feeds, compaction, decider, and settle reasons) to their defining section (for example `/configuration/models-and-catalog#roles-and-required-operations`).
6. **Keep `README.md` concise:** `README.md` is a ~120-line front door and map, not a feature dump. Put detailed docs in `docs/`.
7. **Tighten prose with `writetighter`:** Before pushing doc edits, run `writetighter lint` (and `writetighter revise` when configured) on changed markdown files:
   - `--kind reference` for `docs/reference/*`
   - `--kind description` for guides and `README.md`
   - `--kind agent-instruction` for `AGENTS.md`
   Resolve all enforced findings (such as the 25-word sentence limit).
8. **Rebuild & regenerate `llms.txt`:** Run `npm --prefix docs run docs:build`. This regenerates `docs/public/llms.txt` and `docs/public/llms-full.txt` and fails on dead internal links. Commit the updated `llms.txt` and `llms-full.txt` alongside your doc changes.

## Testing

A rerun does not fix a flaky CI failure. Reproduce it, name the flaky test, and harden it in place: deterministic ordering, no sleeps, pinned time and ports. A known flake gets one rerun attempt; if it fails again, file the failure for hardening.

## Pull requests

Keep a PR in draft through umpire-bot's review rounds. Mark it ready for
review only at the done bar: a clean round (FAIR/HOME RUN/SAFE) with zero
findings, MERGEABLE/CLEAN. Draft CI runs only the fast-fail jobs; marking a
PR ready triggers the full tier.

## Review scope

A PR fixes the defect it was opened for; review rounds do not enlarge it. When a reviewer or bot flags cleanup or refactoring beyond the reported defect, park it in a follow-up issue rather than expanding the PR. If a round grows the PR materially beyond the shape first reviewed, the operator decides on the expansion; the review loop does not.

## Codemode scripts

Codemode scripts run in a sandboxed QuickJS engine: no Node globals (`process`, `require`, `Buffer`), no network or timer APIs. Do not read `process.env.HOME` in a codemode script; use a literal path or another in-scope helper.
