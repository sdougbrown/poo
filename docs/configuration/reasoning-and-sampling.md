---
title: Reasoning & Sampling
description: Configure reasoning controls, effort levels, token budgets, per-model sampling, transport quirks, and tool-calling modes.
---

# Reasoning & Sampling

poo separates **how a model controls reasoning** from **what reasoning level a session requests**. You declare the control mechanism on the model definition, and set the requested level in `reasoning.chat`, CLI flags, or the REPL.

## Setting Reasoning Effort on a Custom Model

A common mistake with custom models is setting `reasoning.chat: medium` without telling poo how the model accepts reasoning on the wire. Without a `reasoning` control on the model definition, poo treats the model as `mode: none` and refuses the setting with a configuration error.

Setting reasoning effort on a custom model takes **two parts**:

1. **Declare the model's reasoning control** on the model entry in `settings.yaml` (or [models.yaml](/reference/models-file)).
2. **Select the active level** in `settings.yaml`, via `--reasoning-effort`, or interactively in the REPL.

```yaml
# settings.yaml
version: 1

endpoints:
  myserver:
    endpoint: https://api.example.com/v1
    api_key_env: EXAMPLE_API_KEY

models:
  custom-reasoner:
    endpoint: myserver
    model_id: my-reasoning-model
    context_limit: 131072
    # Part 1: declare how this model accepts reasoning
    reasoning:
      mode: effort
      param: reasoning_effort
    # Optional: restrict accepted levels (lowest first)
    reasoning_levels: [off, low, medium, high]

roles:
  chat: custom-reasoner

# Part 2: select the active reasoning level
reasoning:
  chat: medium
```

You can also set Part 2 per run or interactively:

- **CLI (`poo run`)**: `--reasoning-effort medium`. When you pass a named effort level (`minimal`, `low`, `medium`, `high`, `xhigh`, `max`) on `--reasoning-effort`, `poo run` forces `reasoning: { mode: effort, ... }` even if the model did not declare one, and the parameter follows the model's own wire: a model that already declares an effort path keeps it, a model on a Messages-API endpoint gets `output_config.effort`, and everything else gets `reasoning_effort`. Passing `default` or `off` preserves the model's own reasoning control.
- **REPL**: press `Shift+Tab` or run `/thinking` to cycle levels, or run `/thinking medium` (or `/thinking <tokens>` for budget models). See [Interactive REPL](/getting-started/repl).
- **TUI**: press `Shift+Tab` to cycle levels between runs. See [Fullscreen TUI](/getting-started/tui).

Verify the merged control on any model with `poo models --explain <model>`.

## Reasoning Modes

`reasoning.mode` declares how a model's thinking is controlled on the wire. Four modes exist:

| Mode | Purpose | Default `param` if omitted |
| :--- | :--- | :--- |
| `none` | Model reasoning cannot be controlled (default when unset) | — |
| `toggle` | Boolean on/off switch (common on local servers) | `chat_template_kwargs.enable_thinking` |
| `effort` | Named effort level (`minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or model-declared levels) | `reasoning_effort` |
| `budget` | Positive integer token budget | `thinking.budget_tokens` |

### How Settings Map to Request Fields

The table below shows what poo sends for each combination of `reasoning.chat` (or session level) and `reasoning.mode`:

| Setting | `none` | `toggle` | `effort` | `budget` |
| :--- | :--- | :--- | :--- | :--- |
| `default` (or unset) | No field | No field | No field | No field |
| `off` | No field | `<param>: false` | Off word or quietest level (see below) | No field |
| Named level (e.g. `high`) | Error | `<param>: true` | `<param>: "<level>"` | Error |
| Positive integer (e.g. `4096`) | Error | `<param>: true` | Error | `<param>: 4096` |

- `default` always omits the reasoning field so the endpoint's own default applies.
- `off` is accepted by every model: `toggle` sends `false`, `effort` sends the model's off word (or quietest level), and `none`/`budget` omit the field.

### Common `param` Spellings

`reasoning.param` supports dot-separated paths, which poo encodes as nested JSON objects in the request body:

| Backend / API | `mode` | `param` | Wire JSON sent |
| :--- | :--- | :--- | :--- |
| OpenAI-compatible Chat Completions | `effort` | `reasoning_effort` | `{"reasoning_effort": "medium"}` |
| Ollama (model reports the `thinking` capability, no `enable_thinking` template) | `effort` | `reasoning_effort` | `{"reasoning_effort": "none"}` |
| OpenAI Responses / Codex (`api: responses`) | `effort` | `reasoning_effort` | `{"reasoning": {"effort": "medium", "summary": "auto"}}` |
| Local servers (llama.cpp, vLLM, SGLang) | `toggle` | `chat_template_kwargs.enable_thinking` | `{"chat_template_kwargs": {"enable_thinking": true}}` |
| Anthropic Messages (adaptive effort) | `effort` | `output_config.effort` | `{"output_config": {"effort": "high"}, "thinking": {"type": "adaptive"}}` |
| Anthropic Messages (token budget) | `budget` | `thinking.budget_tokens` | `{"thinking": {"type": "enabled", "budget_tokens": 4096}}` |

Notes on transport behavior:
- **Anthropic Messages (`api: anthropic_messages`)**: when `param` starts with `output_config.`, the transport automatically sets `thinking.type: "adaptive"`. When `param` starts with `thinking.`, it automatically sets `thinking.type: "enabled"`.
- **Codex / Responses (`api: responses`)**: only accepts `mode: effort` with `param: reasoning_effort`. Toggle or budget controls on a Responses model return a configuration error.
- **Claude Agent (`api: cli_agent`)**: accepts `mode: effort` with `low`, `medium`, `high`, `xhigh`, or `max`, and passes the active level to the CLI as `--effort`. `default` and `off` omit the flag; toggle, budget, and sampling fields are not sent.

## `reasoning_levels` and Off-Word Handling

`reasoning_levels` lists the exact levels a model accepts, ordered **lowest first**:

```yaml
reasoning:
  mode: effort
  param: reasoning_effort
reasoning_levels: [none, low, medium, high, xhigh]
```

When `reasoning_levels` is set:

- **Validation**: poo rejects levels outside the list (except `default` and `off`) instead of sending a value the server would ignore or reject.
- **Verbatim spelling**: declared levels are sent as spelled (including custom names such as `max` or `none`).
- **Deduplication**: names compare without case, and `off` and `none` are one setting — a list that spells both keeps the first spelling. The same dedup applies to the merged catalog entry, whatever layer declared the list.
- **REPL and TUI cycling**: `/thinking` and `Shift+Tab` cycle through the model's declared levels.
- **`off` resolution on `effort` models**:
  1. If `reasoning_levels` contains `"off"` or `"none"`, poo sends that word verbatim (so an endpoint that spells off as `none` receives `"none"`).
  2. If `reasoning_levels` is non-empty but contains neither `"off"` nor `"none"`, poo sends the first (quietest) declared level (e.g. `"low"`).
  3. If `reasoning_levels` is empty, poo sends `"none"`.
  4. On the Codex Responses transport, `off` is always translated to `reasoning.effort: "none"`.

When switching models mid-session in the REPL, if the current reasoning level is not accepted by the new model, poo resets it to `off`.

## Persistent Reasoning

Persistent reasoning is a mode, not another effort level. The model manages its time across repeated attempts against a deadline, instead of spending a fixed amount of reasoning per answer. It questions its assumptions, and uses what each attempt taught it on the next. The API refuses a request that sets both persistent reasoning and an effort, so a request carries one or the other.

poo names the mode as a declared reasoning level, `persistent`, on a model that speaks the Responses API:

```yaml
# models.yaml
endpoints:
  openai-codex:
    models:
      gpt-6.3-astra:
        reasoning:
          mode: effort
          param: reasoning_effort
        reasoning_levels: [low, medium, high, xhigh, max, persistent]
```

Selecting the level makes the request carry `reasoning.experimental.persistent.deadline: "24h"`, the only deadline the API takes, and no effort. The request also includes the hosted `clock` tool, which the endpoint runs: poo sends no tool result for it. `24h` is the only deadline value, so the level is the whole setting. On any other wire the level is a configuration error, because only the Responses API carries persistent reasoning.

The stream's progress and idle bounds follow the deadline for a persistent request, so a turn that reasons for hours is not ended as a hung stream.

The response carries timing items beside the answer: `reasoning_deadline` (the absolute cutoff), `current_time_reminder`, and the `clock_call`/`clock_call_output` pair. poo keeps them as provider blocks, the same opaque mechanism that carries encrypted reasoning (see [Wire API Mapping](/reference/wire-api-mapping)), so a stateless request gives them back with the history.

What poo does not do yet:

- **Renew the deadline.** A `configuration_update` input item renews it for 24 hours mid-turn.
- **A settle reason for the expiry.** A response that runs out reports `incomplete_details.reason: reasoning_deadline_exceeded` as a named provider error, not a settle reason of its own.

## Per-Model Sampling

poo supports four sampling parameters: `temperature`, `top_p`, `top_k`, and `min_p`. Unset parameters are omitted from requests so the endpoint uses its own defaults.

Sampling is layered in two places:

1. **Model defaults** in [models.yaml](/reference/models-file) under `endpoints.<ep>.models.<id>.sampling`.
2. **Per-model overrides** in `settings.yaml` under the top-level `sampling` map, keyed by catalog model name:

```yaml
# settings.yaml
sampling:
  local/qwen3-coder:
    temperature: 0.2
    top_p: 0.9
    top_k: 40
    min_p: 0.05
```

Overrides merge field by field over the model's defaults.

- If a model's catalog temperature mode is `fixed` or `unsupported`, poo drops `temperature` even when an override sets it.
- The Anthropic Messages transport sends `temperature`, `top_p`, and `top_k` (it does not send `min_p`).

## Transport Quirks

`quirks` is an ordered list of named request-shaping and response-repair adaptations applied by the OpenAI-compatible Chat Completions transport. Set `quirks` on a model in `settings.yaml` or `models.yaml`:

```yaml
models:
  local-audio:
    endpoint: sglang
    model_id: qwen-omni
    inputs: [text, audio]
    quirks: [think_tags, audio_url]
```

Shipped quirks:

| Quirk | Phase | Behavior |
| :--- | :--- | :--- |
| `think_tags` | Response | Extracts `<think>...</think>` blocks from streamed text into structured thinking blocks |
| `chat_template_thinking` | Request | Sets `chat_template_kwargs.enable_thinking: true` unless already claimed by the model's reasoning control |
| `simplify_tool_schemas` | Request | Strips tool parameter JSON schemas down to `type`, `properties`, and `required` for servers with weak schema parsers |
| `degenerate_stream` | Response | Detects and logs repetitive/degenerate output loops without interrupting the stream |
| `text_tool_calls` | Response | Enables the text tool-call parser even when `tools_mode` is not `text` or `auto` |
| `audio_url` | Request | Rewrites `input_audio` content parts to `audio_url` data URLs (needed by servers such as SGLang that mirror `image_url`) |
| `opaque_reasoning` | Response | Drops reasoning a server streams as an encrypted blob rather than text (SubQ Savant), because a blob is not the model's thinking |
| `leaked_tool_markup` | Response | Strips the tool-call markup a model leaks into its prose when its serializer reaches the endpoint as content, and notes the lost call so the model can send it again. Reads SubQ Savant's `SQML` tags and DeepSeek's `｜｜DSML｜｜` tags (SubQ Savant, DeepSeek) |
| `impossible_usage` | Response | Drops a usage report that names more prompt tokens than the request carries bytes, which no prompt count can exceed, so the run falls back to its own estimate instead of compacting against a window it never filled (opencode-go) |

Rules:
- Quirks run in the order listed.
- A quirk never overrides a request parameter already set by the model's `reasoning` or `sampling` controls.
- Unknown quirk names are skipped with a warning rather than failing the request.

## Retry Budget (`retry`)

The plan bounds three budgets. Server failures get three attempts. Network failures get six, because the transport may be the slow party. Transient rate limits (`429`) also get six attempts so concurrent bursts can clear. The backoff starts at one second and doubles. A `Retry-After` overrides the backoff, capped at 60 seconds; a limit that asks for longer settles the run.

A model that sits behind a provider with slow patches overrides the budget:

```yaml
models:
  glm-flash:
    endpoint: home
    model_id: glm-flash
    retry:
      attempts: 3
      network_attempts: 6
      # Optional: the waits between attempts, in milliseconds, doubling
      # along the list. The plan starts at 1000 and doubles.
      backoff_ms: [500, 1000, 2000, 4000, 8000]
```

Naming `attempts` alone pins the network and rate-limit budgets to it: asking for one attempt per request means one, not six.

## Stream Watchdog

Every server-sent event (SSE) transport — Chat Completions, Responses, and Anthropic Messages — runs two bounds on an open stream. The **byte idle** bound fails a stream that sends no bytes for two minutes. The **progress** bound fails a stream that sends no event for ten minutes, even while keep-alives keep bytes on the wire. SSE comments and Anthropic `ping` events are keep-alives; every other event restarts the bound.

Either bound ends the attempt as a retryable network failure, which draws on the network budget above. A failure that arrives after the stream carried part of the answer cannot repeat the request. It becomes an interrupted stream, which the run continues in a new turn, up to two consecutive breaks. Neither bound takes settings or flags.

## Tool-Calling Modes (`tools_mode`)

`tools_mode` controls how poo advertises tools and parses tool calls for a model:

| Value | Behavior |
| :--- | :--- |
| `native` | Sends tool definitions on the wire and reads structured wire tool calls |
| `text` | Describes tools in the system prompt and parses tool calls from response text |
| `auto` | Sends tool definitions on the wire and falls back to parsing response text when the wire returns no tool calls |
| `none` | Sends no tools |

When `tools_mode` is `text` or `auto`, the OpenAI Chat Completions text parser supports `hermes`, `qwen_xml`, `mistral`, `json`, and `auto` formats (set by the curated catalog's `tools.text_format`, defaulting to `auto`). On the Anthropic Messages transport, `native`, `auto`, and unset all send native wire tools.
