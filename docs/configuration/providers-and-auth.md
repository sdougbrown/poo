---
title: Providers & Auth
description: Configure credential files, built-in providers (Codex, Ollama Cloud, DeepSeek, Baseten, OpenCode, TypeSafe, SubQ, Z.ai), the Claude Agent CLI provider, custom OpenAI-compatible and Anthropic Messages endpoints, and auth verification.
---

# Providers & Auth

`poo` separates **credentials** (OAuth tokens and API keys) from **endpoints** (URLs, wire APIs, and headers). Built-in providers activate automatically when a credential is available. Custom endpoints can speak OpenAI Chat Completions, OpenAI Responses, or Anthropic Messages. They can also drive a local agent CLI through `cli_agent`.

## Credential Files & Resolution

### File Formats

`poo` reads five credential store shapes and preserves the format it reads when writing back:

1. **`poo` versioned format (`auth.yaml`, default)** — YAML with a top-level `version: 1` and a `credentials` map. OAuth entries use the same field names as `pi`:
   ```yaml
   version: 1
   credentials:
     openai-codex:
       type: oauth
       access: ...
       refresh: ...
       expires: 1767225600000
       accountId: ...
   ```
   A JSON file in this same versioned shape is read as the same document and written as YAML on the first write.
2. **Legacy `auth.json` and `pi`'s `auth.json`** — Unversioned JSON keyed directly by provider ID. An existing `auth.json` in `poo`'s config directory is read in place so prior sign-ins are not lost; renaming it to `auth.yaml` moves `poo` with it. When `pi_auth_file` points at `pi`'s `auth.json`, `poo` preserves `pi`'s JSON shape so `pi` can keep reading it.
3. **Codex CLI `auth.json` (read-only)** — Owned and refreshed by the Codex CLI. `poo` reads the access token's `exp` claim and never writes to the file (requires `auth_readonly: true`).
4. **OpenCode `auth.json` (read-only)** — OpenCode 1.x's credential file, which OpenCode 2.x imports once and leaves behind. `poo` reads it and never writes it. OpenCode names an API key's kind `api` where `pi` names it `api_key`, and the ChatGPT-plan grant under `openai` is opencode's own word (pi stores its grant under `openai-codex`); a file carrying none of opencode's own words reads as `pi`'s, whose entry spelling it shares.
5. **OpenCode database (read-only)** — OpenCode 2.x keeps its credentials in the SQLite database beside its sessions (`~/.local/share/opencode/opencode.db`, following `XDG_DATA_HOME` and `OPENCODE_DB`). `poo` reads the row with the active mark, or the newest one when no row carries the mark, and never writes the database.

Both OpenCode stores are projected onto the provider IDs the other files use: the ChatGPT-plan OAuth grant OpenCode keeps under `openai` is read as the `openai-codex` credential, and OpenCode's console key (integration `opencode-go`) is read as the `opencode` credential. Every other entry keeps OpenCode's integration ID.

### Path Resolution & Platform Defaults

Configure the credential path in settings with either `auth_file` or `pi_auth_file` (setting both is rejected):

```yaml
# Keep credentials beside your settings file
auth_file: auth.yaml
```

Relative paths resolve against the settings file's directory. When using `auth_file`, pass the same `--settings` path to `poo login`, `poo auth status`, and `poo auth refresh`.

When neither `auth_file` nor `pi_auth_file` is set, `poo` resolves the credential file in this order:

1. **Beside a loaded models file** — If a `models_file` (or adjacent `models.yaml` / `models.json`) is loaded, `poo` looks beside it for `auth.yaml`, `auth.json`, or `pi`'s `auth.json` (beside `models.json`).
2. **Platform config directory**:
   - **macOS**: `~/Library/Application Support/poo/auth.yaml`. If absent, `poo` falls back to an existing `~/.config/poo/auth.yaml` without merging the two. If neither exists, `poo login` creates the native `Application Support` file.
   - **Linux & Windows**: `auth.yaml` in `poo`'s platform config directory (e.g. `~/.config/poo/auth.yaml` on Linux).

### Credential Precedence

For API-key endpoints, `poo` resolves keys in strict order:

1. **Environment variable** named by the endpoint's `api_key_env` (highest precedence).
2. **Credential file** key entry matching that provider's environment variable (for example, an endpoint declaring `api_key_env: OLLAMA_API_KEY` reads the `ollama-cloud` key stored via `poo login ollama-cloud`).
3. **Literal `api_key`** written in settings or a models file (lowest precedence).

### Read-Only Mode (`auth_readonly`)

Set `auth_readonly: true` when sharing a credential file managed by another tool:

```yaml
auth_file: ~/.codex/auth.json
auth_readonly: true
```

In read-only mode, `poo` never writes to the file: `poo login`, `poo auth import`, `poo auth refresh`, and token refreshes during sessions are all refused. If the access token expires, `poo` returns an error directing you to refresh with the owning tool.

A store poo never writes back — the Codex CLI's, or either OpenCode store — is refused a refresh even without `auth_readonly`: the refusal comes before any token is traded. The setting adds what the refusal cannot: poo uses the stored token until its real expiry instead of refusing it within the refresh leeway, and `poo login`, `poo auth import`, and `poo auth refresh` are refused outright.

```yaml
# Share OpenCode's credentials (run opencode to refresh when expired)
auth_file: ~/.local/share/opencode/opencode.db
auth_readonly: true
```

## Built-in Providers

Built-in provider definitions ship in `builtin-models.yaml` (override the embedded file with `POO_BUILTIN_MODELS=/path/to/file.yaml`). A built-in provider's models appear in the catalog once a credential for it is in reach. Models declared in `models_file` or settings `models` always win on name collisions. See [Models & Catalog](/configuration/models-and-catalog) for layering details.

| Provider | Sign-in command | Auth method / Env var | Wire API | Probed |
| :--- | :--- | :--- | :--- | :--- |
| `openai-codex` | `poo login codex` | OAuth (`chatgpt.com/backend-api`) | `responses` | No |
| `ollama-cloud` | `poo login ollama-cloud` | Key / `OLLAMA_API_KEY` | `chat_completions` (also `responses`, `anthropic_messages`) | Yes |
| `deepseek` | `poo login deepseek` | Key / `DEEPSEEK_API_KEY` | `chat_completions` | Yes |
| `baseten` | `poo login baseten` | Key / `BASETEN_API_KEY` | `chat_completions` | Yes |
| `opencode` / `opencode-go` | `poo login opencode` | Key / `OPENCODE_API_KEY` | `chat_completions` | Yes |
| `opencode-anthropic` / `opencode-go-anthropic` | `poo login opencode` | Key / `OPENCODE_API_KEY` | `anthropic_messages` | Yes |
| `typesafe` | `poo login typesafe` | Key / `TYPESAFE_API_KEY` | Decisions (`ops: [systemone]`) | No |
| `subq` | `poo login subq` | Key / `SUBQ_API_KEY` | `chat_completions`; Decisions (`ops: [systemone]`) | No |
| `subq-responses` | `poo login subq` | Key / `SUBQ_API_KEY` | `responses` | No |
| `zai` | `poo login zai` | Key / `ZAI_API_KEY` | `chat_completions` | Yes |
| `zai-responses` | `poo login zai` | Key / `ZAI_API_KEY` | `responses` | No |
| `zai-anthropic` | `poo login zai` | Key / `ZAI_API_KEY` | `anthropic_messages` | Yes |

::: tip Key input security
Key-based `poo login <provider>` flows prompt interactively (with hidden input) or read a single line from `stdin`. There is no `--key` flag, keeping secrets out of shell history and process lists.
:::

### OpenAI Codex (`openai-codex`)

`openai-codex` uses OAuth against `https://chatgpt.com/backend-api` with `api: responses` and `skip_probe: true`. `poo` pins the OAuth credential strictly to that endpoint and refuses to send it anywhere else. Codex models serve `chat` turns and cannot be assigned to `decider`.

```yaml
roles:
  chat: openai-codex/gpt-6.1-sol
```

**Sign in:**

```sh
poo login codex
```

`poo login codex` (or `poo login openai-codex`) opens your browser and listens on a loopback callback port (default timeout: 5 minutes, adjustable with `--wait <seconds>`). Pass `--force` to replace an existing credential without prompting.

For headless or remote machines, use `--no-browser`:

```sh
poo login codex --no-browser
```

Open the printed URL on a machine with a browser, then paste the full final redirect URL back into the terminal (including its `state` query parameter; a bare authorization code is rejected).

**Device sign-in (headless):**

`poo login codex-device` signs in without a browser on the same Codex provider and client. `poo` prints a code, the operator enters it at auth.openai.com/codex/device, and `poo` polls for the grant on a bounded wait. On a machine with no browser (an SSH session or no display), `poo login codex` defaults to the device sign-in. Typing `codex-device` (or `OpenAI Codex (device)`) uses it explicitly. `OpenAI Codex (legacy)` forces the browser sign-in.

**When Codex rejects a token early:**

Codex can return HTTP 401 with `token_expired` before the expiry recorded in the credential file. If the request has another attempt left, `poo` checks the file again under lock.

`poo` retries once with a new token for the same account, reusing another process’s replacement or refreshing the rejected token. It never trades a read-only credential or repeats a request after output starts.

If refresh fails or Codex rejects the replacement, run `poo login codex` for a credential you manage with `poo`. For a shared credential, refresh it with the tool that owns the file.

**Background token refresh (`poo auth refresh`):**

`poo auth refresh` checks the same credential file that sessions use and refreshes `openai-codex` when the access token has 5 minutes or less remaining. It prints nothing on success, exits non-zero on failure, and makes no model request.

```sh
poo auth refresh --settings /abs/path/to/settings.yaml --leeway 30m
```

- Use `--leeway <duration>` (e.g. `30m`) to refresh earlier.
- Use `--force` for manual one-off refreshes regardless of expiry.
- For idle or daemonized agents, run `poo auth refresh` from a `systemd` user timer or `launchd` job with an absolute `--settings` path. Schedule the timer more frequently than `--leeway`, and **do not** pass `--force` on a timer. If OpenAI revokes the refresh grant, you must run `poo login codex` again.

**Importing from `pi` (`poo auth import pi`):**

```sh
poo auth import pi [--from /path/to/auth.json] [--force]
```

Copies the `openai-codex` OAuth credential from `--from`, then `pi_auth_file`, then `~/.pi/agent/auth.json`, then OpenCode's stores in its data directory (`opencode.db`, then `auth.json`) into `poo`'s credential file without modifying the file read.

::: warning One-way door
OAuth refreshes rotate the refresh token, so only one tool can own a grant's refresh lifecycle. After `poo`'s first refresh, `pi`'s copy becomes stale; if `pi` refreshes first, `poo`'s copy stops working. Run one tool per grant, not both.
:::

**Sharing Codex CLI's credential:**

To reuse a sign-in owned by the Codex CLI without conflicting refreshes, point `auth_file` at `~/.codex/auth.json` and enable `auth_readonly: true`. Run the Codex CLI to refresh when expired.

**Sharing OpenCode's credentials:**

To reuse credentials owned by OpenCode, point `auth_file` at OpenCode's database (or 1.x's `auth.json`) and enable `auth_readonly: true`. OpenCode keeps its credentials alive; `poo` reads the ChatGPT-plan grant as `openai-codex` and the console key as `opencode`.

```yaml
auth_file: ~/.local/share/opencode/opencode.db
auth_readonly: true
```

### Ollama Cloud (`ollama-cloud`)

```sh
poo login ollama-cloud
```

Stores an API key for `https://ollama.com/v1` (also reachable via `OLLAMA_API_KEY`). `poo` probes the endpoint immediately after login so the live model list is ready for your first session, and refreshes it on `poo models` or `/models`. Reference models as `ollama-cloud/<id>`:

```yaml
roles:
  chat: ollama-cloud/glm-5.3
```

Models on the endpoint speak Chat Completions by default. A model whose show reports the `thinking` capability and no `enable_thinking` template is effort-controlled: the levels are `none`, `low`, `medium`, and `high`, and `off` sends the `none` word the endpoint acts on. Ollama also serves the stateless Responses API and the Anthropic Messages API at the same base URL. A model selects one with `api`:

```yaml
models:
  ollama-cloud/gemma4:31b:
    endpoint: ollama-cloud
    model_id: gemma4:31b
    api: responses # or anthropic_messages
roles:
  chat: ollama-cloud/gemma4:31b
```

### DeepSeek (`deepseek`)

```sh
poo login deepseek
```

Stores an API key for `https://api.deepseek.com/v1` (also reachable via `DEEPSEEK_API_KEY`). The endpoint is probed after login, and the record declares the two model ids the official API serves, with no declared limits: the live probe fills in the metadata the API advertises (context window, input modalities, effort levels, and the completion cap):

```yaml
roles:
  chat: deepseek/deepseek-flash
  # Or the pro model:
  # chat: deepseek/deepseek-v4-pro
```

The API reports its prompt-cache counts in its own words (`prompt_cache_hit_tokens` at the usage's top level), which the transport reads into the same cache-read accounting an OpenAI-shaped server fills through `prompt_tokens_details`. When the model list advertises effort levels, the probe records the model as effort-controlled and the levels are the ones the list named; when it advertises none, reasoning control stays unknown.

The model list carries no tool-calling flag, so the model takes the catalog's default for its role: a chat model is offered its tools as `auto` (see [Models & Catalog](/configuration/models-and-catalog#resolution-order)). The API answers a request that carries `tools` with the wire's own `tool_calls`.

A request that reaches the API without a `tools` array is not refused: the model writes the call it meant to make into the content, in its own serializer markup (`<｜｜DSML｜｜ invoke name="bash">`), and the run would otherwise settle on an answer that never acted. The catalog's `deepseek` family rule names the `leaked_tool_markup` quirk, which strips that markup and gives the model a note naming the lost call, so the next turn sends it again as a real tool call. The rule matches the model id rather than one endpoint's record, so every provider serving a DeepSeek model — `ollama-cloud`, `baseten` — and a model declared by hand in `models.yaml` inherit it.

### Baseten (`baseten`)

```sh
poo login baseten
```

Stores an API key for `https://inference.baseten.co/v1` (also reachable via `BASETEN_API_KEY`). The endpoint is probed after login, and the record names the five models the FrontierHarness leaderboard runs served, without fields. The probe reads the model metadata the gateway's list advertises — `context_length` and `max_completion_tokens` — and fills in the record; a field it cannot fill is declared by the operator:

```yaml
models:
  baseten-model:
    endpoint: baseten
    model_id: deepseek-ai/DeepSeek-V4.1-Flash-1017
    context_limit: 1048576
    tools_mode: native
    ops: [chat]
```

### OpenCode (`opencode`, `opencode-go`, and Anthropic Messages siblings)

```sh
poo login opencode
```

Stores a single OpenCode Console key (`OPENCODE_API_KEY`) shared across four built-in endpoints (your workspace plan determines which endpoints bill it):

- **Chat Completions**: `opencode` (`https://opencode.ai/inference/openai/v1`) and `opencode-go` (`https://opencode.ai/inference/go/openai/v1`)
- **Anthropic Messages**: `opencode-anthropic` (`https://opencode.ai/inference/anthropic/v1`) and `opencode-go-anthropic` (`https://opencode.ai/inference/go/anthropic/v1`), configured with `api: anthropic_messages`

```yaml
roles:
  chat: opencode-go/glm-5.3
  # Or use the Anthropic Messages sibling:
  # chat: opencode-go-anthropic/claude-haiku-5-5
```

All four endpoints probe the gateway's live model list and declare `session_header: x-opencode-session`, which causes `poo`'s transports to attach the session ID on every turn, fork, and compaction request. The Anthropic Messages transport handles content blocks, streamed tool call arguments, thinking blocks with preserved signatures, adaptive effort (`output_config.effort`), and token thinking budgets.

### TypeSafe (`typesafe`)

```sh
poo login typesafe
```

Stores a TypeSafe Console key (`TYPESAFE_API_KEY`) for `https://api.typesafe.ai/v1`. TypeSafe serves Jev decision models (`jev-latest`, `jev-preview`) that declare `ops: [systemone]` — they answer `decider` queries and cannot serve `chat` turns. See [Decision Model](/capabilities/decision-model).

```yaml
roles:
  chat: opencode-go/glm-5.3
  decider: typesafe/jev-latest
```

The built-in endpoint sets `instructions_per_question: true` (folding framing into each question because the API rejects request-level `instructions`) and `skip_probe: true` (its model list is not OpenAI-shaped). To add a newer Jev model before a binary release, declare it under `models` on the `typesafe` endpoint with `ops: [systemone]`.

### SubQ (`subq`, `subq-responses`)

```sh
poo login subq
```

`poo login subq` stores a SubQ Console key (`SUBQ_API_KEY`) for `https://api.subq.ai/v1`. One key reaches both endpoints, which are declared twice because the provider speaks two wire APIs:

- **`subq`** speaks Chat Completions and serves Savant's chat models (`subq-savant-1.4`, `subq-savant-latest`) and Snap's decision models (`subq-snap-1.1`, `subq-snap-1.2`, and the `latest` and `preview` aliases).
- **`subq-responses`** speaks the Responses API (in preview) with Savant's models. It is stateless: `poo` sends the whole history with `store: false`, so SubQ keeps no conversation on its side.

```yaml
roles:
  chat: subq/subq-savant-1.4
  # The same model over the Responses API:
  # chat: subq-responses/subq-savant-1.4
  decider: subq/subq-snap-1.2
```

Savant reasons before it answers. The model's reasoning setting maps to `reasoning_effort`, whose levels are `low`, `high`, and `max`; asking for `off` sends `low`, the quietest the API allows. The API fixes the temperature at `1`, so `poo` never sends one.

SubQ streams Savant's reasoning as an encrypted blob rather than text. On Chat Completions the `opaque_reasoning` quirk drops it: a blob is not the model's thinking, and the wire has no field to send it back. On Responses the reader keeps the encrypted reasoning item as a provider block and replays it.

Savant serializes its tool calls in wire markup of its own. When a call fails to serialize and reaches the `subq` endpoint as content, the `leaked_tool_markup` quirk strips the markup from the answer and gives the model a note naming the lost call, so the next turn sends it again; the run then settles on the call, not on an answer that never acted. The catalog's `subq-savant` family rule applies the quirk, so a custom Savant model declared in `models.yaml` inherits it. The quirk runs on the Chat Completions wire, which serves `subq-savant-latest`; the Responses wire has no text pipeline, so markup that leaks there reaches the transcript as it arrived.

Both endpoints declare `skip_probe: true`. The model list cannot say which models decide and which chat, so the record lists what SubQ serves and declares Snap's `systemone` op and window. Savant's fixed temperature and prompt cache have no models-file key, so the catalog's `subq-savant` family rule supplies them. To reach a model SubQ ships after this release, declare it under `models` on the `subq` endpoint with its `ops` and `context_limit`. Savant reads images on Chat Completions only, because the Responses API ignores image parts.

A literal `api_key` in settings resolves per endpoint name, so write it under both `subq` and `subq-responses` if you use one. `poo login subq` and `SUBQ_API_KEY` need neither.

SubQ's Conversations and Files APIs store history and documents on its side. `poo` keeps its own [session log](/operations/sessions-and-durability), so it uses neither.

### Z.ai (`zai`, `zai-responses`, `zai-anthropic`)

```sh
poo login zai
```

`poo login zai` stores a Z.ai API key (`ZAI_API_KEY`) for the GLM Coding Plan. One key reaches all three endpoints, which are declared three times because the plan serves each wire API at its own base:

- **`zai`** speaks Chat Completions at `https://api.z.ai/api/coding/paas/v4`. The probe reads the plan's model list with the key, so poo offers what the plan serves today: the record names three models and the probe adds the rest.
- **`zai-responses`** speaks the Responses API at `https://api.z.ai/api/v1`. It is stateless: `poo` sends the whole history with `store: false`, so Z.ai keeps no conversation on its side.
- **`zai-anthropic`** speaks the Messages API at `https://api.z.ai/api/anthropic/v1`, where the Messages transport completes the `/messages` join the same way it does for the OpenCode endpoints. Its probe reads the same list the `zai` probe reads.

```yaml
roles:
  chat: zai/glm-5.4
  # The same model over the Messages API:
  # chat: zai-anthropic/glm-5.4
```

The models serve chat turns and no decision questions. GLM-5.4 and GLM-5.3-Flash read images; GLM-5.3 is text-only. Every model the plan serves thinks before it answers, and the thinking depth is the request's effort parameter, whose levels are `low`, `high`, and `max`; asking for `off` sends `low`, the quietest the API allows. The temperature is free within the API's own `[0, 1]` range, so poo sends the sampling the settings ask for. The `glm` family rule carries what the lists cannot say, and it dresses every GLM the probes report — the models the record names and the ones it does not.

The `zai` and `zai-anthropic` endpoints are probed: the plan key reads the model list, so the list is the word on what the plan serves. A model the list reports joins the catalog even when no record names it; a model the record names but the list omits keeps its record. Discovery adds models and updates what the list reports about them; it does not remove one the plan retires — an operator's settings can point elsewhere, and a retired id stays until then. The `zai-responses` endpoint stays unprobed, because its list speaks a shape the probe does not read; its record carries the models.

A literal `api_key` in settings resolves per endpoint name, so write it under each `zai` endpoint you use. `poo login zai` and `ZAI_API_KEY` need neither.

### Claude Agent (`claude-agent`)

When Claude Code reports `OAuth session expired`, poo returns `auth_failed` with code `claude_oauth_expired`. Run `claude auth login` in another terminal, then retry your prompt in the same session.

`claude-agent` delegates model calls to the installed Claude Code CLI. It uses the login the CLI already holds: a Claude subscription, an API key, or a cloud provider configured for `claude`. poo stores no credential for it. The CLI is reached through the `cli_agent` wire API. poo remains the harness: tools run through poo's policy and executor, and poo's store owns the history and compaction.

```yaml
endpoints:
  claude-agent:
    command: claude

models:
  opus:
    endpoint: claude-agent
    model_id: opus
    api: cli_agent
    context_limit: 1000000
    inputs: [text, image]
    reasoning:
      mode: effort
    reasoning_levels: [low, medium, high, xhigh, max]

roles:
  chat: opus
```

- **CLI version:** Claude Code 2.1.248 or newer.
- **Isolation:** the transport runs the CLI with its built-in tools, project instructions, user settings, user hooks, plugins, skills, slash commands, session persistence, and auto-compaction disabled. Admin-managed policy settings and managed-plugin hooks still apply under `--safe-mode`. poo's system prompt replaces the CLI's default prompt, and poo's offered tools are exposed under their own names through an in-process MCP server named `poo`. On this transport the CLI adds its own identity and environment message alongside poo's prompt. Without a replacement prompt, the default persona becomes a harness opener that composes with the CLI's identity line and tells the model to follow poo's sections when the CLI environment conflicts with them. Custom personas and replaced prompts keep their own text, and the guidance leaves with poo's sections — including when a client replaces the prompt after the build.
- **Discovery:** with `skip_probe` false (the default), the CLI is asked for its models, their context windows and effort levels. `poo models` asks on demand. A session's build asks too when the cached answer has gone stale, so the first start resolves the role on its own. Discovered models are listed as `claude-agent/<id>`, read text and images, and default to native tool calling. Declare a model under `models` with `context_limit` on a `skip_probe` endpoint.
- **Compaction:** `Fork` is refused because the CLI cannot replay a forked request. `summary` works through its ask request; `mine` and `pointer` fall back from the refused fork to their ask pass. `handoff` and `native` do not run.
- **Request limits:** poo sends no `max_tokens`; the CLI and model choose their own output limit, and a response cut there settles `output_truncated` from the endpoint's limit.
- **Retries:** CLI failures map to poo's provider error classes, so retryable server, network, and rate-limit failures follow the model's retry budget and report their attempts.
- **Environment:** the CLI runs in the session's working directory with the scrubbed session environment plus its own isolation variables. `command` names the executable; `POO_CLAUDE_PATH` overrides it, and `claude` on `PATH` is the fallback.
- **Entrypoint label:** the transport sets `CLAUDE_CODE_ENTRYPOINT=poo` instead of the SDK's default `sdk-*` label. [anthropics/claude-code#97074](https://github.com/anthropics/claude-code/issues/97074) reports that headless `claude -p` (`sdk-cli`) consumes more of the subscription window per token than interactive `cli`. Whether the `poo` label receives the same metering is unverified; measure usage before relying on a subscription login for heavy work.

## Custom Endpoints

Declare custom OpenAI-compatible, OpenAI Responses, or Anthropic Messages servers under `endpoints` and `models` in settings (or in a [Models File](/reference/models-file)):

```yaml
endpoints:
  local-vllm:
    endpoint: http://localhost:8000/v1
    api_key_env: LOCAL_VLLM_KEY
  anthropic-gateway:
    endpoint: https://gateway.example.com/anthropic/v1
    api_key_env: GATEWAY_API_KEY
    session_header: x-session-id
    skip_probe: true
  responses-gateway:
    endpoint: https://gateway.example.com/openai/v1
    api_key_env: GATEWAY_API_KEY
    skip_probe: true

models:
  local-qwen:
    endpoint: local-vllm
    model_id: Qwen/Qwen3-32B
    api: chat_completions
  gateway-claude:
    endpoint: anthropic-gateway
    model_id: claude-sonnet-4-5
    api: anthropic_messages
  gateway-gpt:
    endpoint: responses-gateway
    model_id: gpt-6.1-sol
    api: responses

roles:
  chat: gateway-claude
```

### Endpoint Fields

| Field | Type | Description |
| :--- | :--- | :--- |
| `endpoint` | `string` | Base URL for the provider API (required for HTTP endpoints; omit for a command-backed endpoint). |
| `command` | `string` | Executable a command-backed endpoint runs, such as the `claude-agent` CLI. |
| `api_key_env` | `string` | Environment variable holding the API key (checked before credential files and `api_key`). |
| `api_key` | `string` | Literal API key fallback when `api_key_env` is unset. |
| `session_header` | `string` | HTTP header name carrying the session ID on turns, forks, and compactions. |
| `skip_probe` | `bool` | Skip `GET /models` discovery when the endpoint does not expose an OpenAI-compatible model list. |
| `instructions_per_question` | `bool` | Fold decider framing into each question instead of sending a request-level `instructions` field. |

### Wire APIs (`api`)

Each model (or endpoint in a models file) selects its wire transport with `api`:

- `chat_completions` (default when omitted) — OpenAI Chat Completions API.
- `anthropic_messages` — Anthropic Messages API (content blocks, streaming tools, thinking signatures, effort/budget controls).
- `responses` — OpenAI Responses API, stateless only. Any endpoint that serves `<base>/responses` with a bearer key can use it; the built-in `openai-codex` provider keeps its Codex-specific variant of the same API.
- `cli_agent` — a local agent CLI driven over its stream protocol. The `claude-agent` endpoint is the provider that ships; see [Claude Agent](#claude-agent-claude-agent).

By default, an `anthropic_messages` request marks a prompt-cache breakpoint on the system block, so the tool definitions and the system prompt cache together. It marks another on the newest message, so the conversation behind it caches. The endpoint reports cache reads and writes in each request's usage, and `poo` records the read count in the run's token accounting. A prefix below the model's minimum, or one that changes every turn, misses the cache without failing.

See [Wire API Mapping](/reference/wire-api-mapping) for exact request/response field mappings across transports.

## Verification Workflow

Run these two read-only checks before starting a session. Neither prints secrets nor trades tokens.

### Check Stored Credentials (`poo auth status`)

```sh
poo auth status [--settings /path/to/settings.yaml] [--json]
```

Reports the resolved file path, format (`poo`, `pi`, or Codex CLI), provider, OAuth client ID (if recorded), account ID, expiry timestamp, and state:

- `live` — Ready to use as-is (always `live` for API keys).
- `refresh needed` — OAuth access token is expired or within leeway; `poo` will refresh it on use or on `poo auth refresh`.
- `no readable expiry` — OAuth token has no readable `exp` claim.
- `expired (read-only: refresh with the tool that owns the file)` — Expired token in an `auth_readonly: true` file.

Pass `--json` for machine-readable output (`file`, `format`, `provider`, `client_id`, `account_id`, `expires`, `state`).

### Verify Role Resolution (`poo roles`)

```sh
poo roles [--settings /path/to/settings.yaml]
```

Builds the catalog the same way a session does and prints each [role](/configuration/models-and-catalog#roles-and-required-operations) (`chat`, `compaction`, `decider`) with its resolved `MODEL`, `PROVIDER`, and `CREDENTIAL` source (`env:<VAR>`, `static`, or `none`). Exits non-zero if any assigned role fails to resolve, listing candidate models that would satisfy it.

## Related Pages

- [Settings Discovery](/configuration/settings-discovery)
- [Models & Catalog](/configuration/models-and-catalog)
- [Wire API Mapping](/reference/wire-api-mapping)
- [Decision Model](/capabilities/decision-model)
- [CLI Reference](/reference/cli)
