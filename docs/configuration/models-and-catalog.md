---
title: Models & Catalog
description: Configure endpoints, models, roles, context limits, and understand how poo layers and inspects its model catalog.
---

# Models & Catalog

poo resolves every model through a single catalog that merges built-in family rules, live endpoint discovery, a models file, and `settings.yaml`. Sessions and transports read the merged `ModelInfo` record from this catalog.

## Endpoints, Models, and Roles

Configuration splits model setup into three blocks in `settings.yaml` (see [Settings Reference](/reference/settings)):

- **`endpoints`** — where a server lives and how to reach it (`endpoint` base URL, optional `command` for a `cli_agent` CLI, `api_key_env` or `api_key`, optional `session_header`, `skip_probe`, `instructions_per_question`).
- **`models`** — named model declarations that pair an endpoint name with a `model_id` and any model-specific overrides (`api`, `context_limit`, `input_limit`, `compact_at`, `max_output`, `inputs`, `ops`, `tools_mode`, `reasoning`, `reasoning_levels`, `quirks`, `prompt_variant`, `embedding_prefixes`).
- **`roles`** — assigns a catalog model name to each job a session performs.

```yaml
version: 1

endpoints:
  local:
    endpoint: http://localhost:4000/v1
    api_key_env: LOCAL_API_KEY

models:
  coder:
    endpoint: local
    model_id: qwen3-coder-30b
    context_limit: 131072
    max_output: 16384
    tools_mode: native

roles:
  chat: coder
  compaction: local/qwen3-8b
```

A role can reference a model declared under `models` (`coder`) or a model provided by a models file or live discovery using its `<endpoint>/<id>` name (`local/qwen3-8b`).

### Roles and Required Operations

| Role | Purpose | Required `ops` | Required? |
| :--- | :--- | :--- | :--- |
| `chat` | Primary conversation and tool-calling turns | `chat` | Yes (session fails to build if unresolved) |
| `decider` | Fast yes/no permission and state decisions (see [Decision Model](/capabilities/decision-model)) | `systemone` or `decisions` | Optional (warning if unresolved) |
| `compaction` | Summarizing or reconstructing history during compaction (see [Context Compaction](/capabilities/compaction)) | `chat` | Optional (warning if unresolved) |
| `embed` | Turning text into vectors for a tool that scores candidates against a query (the codegraph tool's `semantic` verb) | `embed` | Optional (warning if unresolved) |

For embedding models trained with task prefixes, configure them on the model. Include the trailing spaces:

```yaml
models:
  nomic-embed:
    endpoint: local
    model_id: nomic-embed
    ops: [embed]
    embedding_prefixes:
      query: "search_query: "
      document: "search_document: "
roles:
  embed: nomic-embed
```

Codegraph prepends these strings to the query and each candidate in one embedding request. Omitted prefixes leave the text unchanged. Each prefix inherits independently from lower catalog layers.

If no layer sets `ops` on a model, the catalog defaults it to `[chat]`. Assigning a model that does not declare the operation a role needs (for example, assigning a `systemone`-only decider model to `chat`) is a configuration error.

### Launch-time roles file

A roles file selects role models and the chat reasoning level for a launch. Name one in settings, or select one with `--roles-file`:

```yaml
roles_file: ./roles.yaml
```

The file is YAML or JSON. It holds launch defaults, an optional chat reasoning level, and entries for exact profile names:

```yaml
roles:
  chat: local/qwen3-coder
  decider: local/gemma-decider
reasoning:
  chat: medium
profiles:
  reviewer:
    roles:
      chat: local/qwen3-8b
    reasoning:
      chat: low
```

Roles use the same catalog names as `roles`. A relative `roles_file` resolves against the settings file's directory. A relative `--roles-file` resolves against the invocation's working directory. Both expand a leading `~/`.

Later scopes override earlier ones: settings, file defaults, the file entry for the active profile, then `--model` and `--reasoning-effort`. A profile entry applies only under its exact name. Profile inheritance adds no role entries. [Merged user and project settings](/configuration/settings-discovery#merging-user-and-project-settings) run these scopes for each file in turn.

A chat assignment at a scope without `reasoning.chat` resets the level to the model's default. A scope with only reasoning overrides the level. `--model` overrides only `chat`, and resets inherited reasoning unless `--reasoning-effort` is given.

Unknown keys or roles, empty refs, an unreadable file, and a reasoning level the chat model rejects fail the build. The failure names the scope that set the level. `poo roles` shows each role's source and the effective reasoning.

## Catalog Layering

Each model in the catalog is assembled from four layers merged in order. Later layers win **field by field** — setting one field in a higher layer leaves every other field from lower layers intact:

1. **`curated`** — family rules embedded in the binary (`gemma`, `qwen`, `minimax`, `deepseek`, `subq-savant`, `glm`), matched by `model_id` prefix. They supply family defaults such as `context_limit`, `ops`, `tools.mode`, `reasoning`, `temperature`, `prompt_cache`, and `quirks`. The list is not exhaustive: a family earns a rule only for a field its endpoint's own record cannot express.
2. **`discovery`** — what the endpoint reports when probed (OpenAI `/models`, llama.cpp server props, or Ollama model show). Results are cached at `<StateDir>/poo/discovery.json` with a 10-minute freshness TTL (`DefaultDiscoveryTTL`). Session builds read the local cache without blocking on network probes; `poo models` and `poo models --explain` reprobe live. Set `skip_probe: true` on endpoints that do not expose a model list. When an endpoint omits `context_limit`, the catalog reuses the smallest limit discovered for that `model_id` on a sibling gateway endpoint (attributed to `default`). A sibling shares the origin and gateway base segment (stripping version and `/openai`, `/anthropic`, or `/responses`), or shares the origin and `api_key_env`.

   Ollama can serve a smaller context window than a model advertises, and it cuts a longer prompt without an error. For a local Ollama model, discovery takes the window in this order:

   - The loaded model's window, from `/api/ps`.
   - The window that `OLLAMA_CONTEXT_LENGTH` or the model's `num_ctx` fixes. Ollama versions that predate `serving_context_length` do not report it.
   - The advertised maximum, with a warning.

   A probe does not load a model, and sessions read the cached result. Run `poo models` while the model is loaded to record its window. A later probe of the unloaded model records the advertised maximum again. To fix the window, set `OLLAMA_CONTEXT_LENGTH` on the server or `context_limit` on the model.
3. **`models_file`** — endpoints and models declared in a models file, assembled in two steps:
   - First, the embedded `builtin-models.yaml` (or `POO_BUILTIN_MODELS`) loads when a credential file exists. Each built-in endpoint is gated by the merged credential the session resolves after settings and models-file overrides apply.
   - Second, your `models.yaml` or imported pi `models.json` (set via `models_file` or auto-discovered beside `settings.yaml`), folded over the built-ins by name.
4. **`settings`** — `endpoints`, `models`, and top-level `sampling` in `settings.yaml`.

For endpoints with a `command`, `poo models` asks the CLI for models and context windows (for example `claude-agent/opus`). The REPL, TUI and `poo serve` open with the cached catalog and refresh missing or stale CLI results in the background. Startup waits when a launch role needs the CLI to resolve its model.

Any field still unset after all four layers takes a catalog default (`default` layer): `api` defaults to the endpoint's `api` or `chat_completions`, and `ops` defaults to `[chat]`.

`tools.mode` also defaults, and the role decides it. A model that serves `chat` gets `auto`: the tools go in the request, and a model that answers them as text is still read. A model that serves no chat operation — a decision model — gets `none`, because the text parser reading its answer for a call it cannot make is the only thing a mode would change there. The Messages, Responses, and CLI Agent wires make native calls and nothing else, so their models get `native`.

Only a model that names `none` sends no tools. An empty mode is never a mode of its own: the Chat Completions wire reads anything that is not `native` or `auto` as "send nothing", so a model given tool instructions in the prompt with no tools on the wire writes the call into its answer instead.

For the full `models.yaml` schema, pi `models.json` import rules, and `POO_BUILTIN_MODELS` behavior, see [Models File Reference](/reference/models-file). For credential resolution and built-in providers, see [Providers & Auth](/configuration/providers-and-auth).

## Context, Input, and Output Limits

poo distinguishes three token limits on a model:

| Field | Meaning | Effect |
| :--- | :--- | :--- |
| `context_limit` | Total context window shared by prompt and response | Sizes the output room (`max_tokens`) and bounds prompt size when `input_limit` is unset |
| `compact_at` | Estimated input tokens that trigger early compaction | Leaves the prompt and output limits unchanged |
| `input_limit` | Largest prompt the endpoint accepts (when smaller than `context_limit`) | Caps the prompt budget used by compaction and model-switch checks (`min(context_limit, input_limit)`), while leaving `max_tokens` sized from `context_limit` |
| `max_output` | Maximum tokens the model writes in one response | Sets the request's `max_tokens` ceiling |

poo always computes and sends `max_tokens` rather than relying on an endpoint's hidden default. A `cli_agent` model is the exception: poo sends it no `max_tokens`, and the CLI and model's own output limit governs. When `max_output` is unset or `0`, poo derives a default ceiling from `context_limit`:

| `context_limit` | Default `max_output` |
| :--- | :--- |
| Unknown (`<= 0`) | `16384` |
| `< 65536` | `8192` |
| `65536` – `131071` | `16384` |
| `>= 131072` | `32768` |

Before sending a request, poo clamps `max_tokens` to the room remaining in `context_limit` after the estimated prompt and output reserve (floored at `1`).

## Inspecting the Catalog

### `poo models` and `poo models --explain`

Run `poo models` to reprobe configured endpoints and print every available model:

```bash
poo models
poo models --json
```

To see every resolved field for one model and **which layer set it**, pass `--explain`:

```bash
poo models --explain coder
poo models --explain openai-codex/gpt-6.1-sol
```

Output shows `FIELD`, `VALUE`, and `LAYER` (`curated`, `discovery`, `models_file`, `settings`, or `default`), including nested fields such as `reasoning.mode`, `reasoning.param`, `reasoning.levels`, `tools.mode`, and `sampling.temperature`. Use this whenever a model behaves unexpectedly to see whether a value came from family defaults, a probe, a models file, or `settings.yaml`.

### `poo roles`

Run `poo roles` to verify role resolution before starting a session:

```bash
poo roles
poo roles --profile reviewer --roles-file ./roles.yaml
poo roles --model local/qwen3-8b
```

It prints a table of `ROLE`, `MODEL`, `PROVIDER`, `CREDENTIAL` (`env:<VAR>`, `static`, or `none`), and `SOURCE` for `chat`, `decider`, `compaction`, and `embed`. `SOURCE` names the setting or flag that assigned the role, such as `roles.chat`, `roles_file.profiles.reviewer.roles.chat`, or `--model`. The `reasoning` row shows the effective chat reasoning level and its source, including `default` when the launch uses the model default.

- Prints no secrets and triggers no token refresh.
- Uses the same role assignments as a session build, including `--profile`, `--roles-file`, and `--model`.
- Reads cached discovery without probing. A session build can discover command-backed models that `poo roles` cannot yet see.
- Exits non-zero if any assigned role cannot be resolved or does not serve the required operation. In that case, it lists the catalog models that could serve that role.
