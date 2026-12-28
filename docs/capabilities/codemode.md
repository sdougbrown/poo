---
title: Codemode
description: Execute model-written QuickJS or Starlark scripts through poo's nested-call seam with full permission and session-log enforcement.
---

# Codemode

Codemode lets the model write a short script to orchestrate tool calls instead of issuing them one turn at a time. Intermediate tool outputs stay inside the script. The model sees the script’s output, return value, and a summary of nested failures.

In `poo`, codemode is not a privileged escape hatch: it is wired through `poo`'s nested-call seam (`poo.NestedCaller`). Every tool call a script makes passes through the same permission engine and session log as a direct call from the model. The doom loop counts only the calls the model makes.

## How it works

1. The model invokes the `codemode` tool with a `script` argument, or with `saved` naming a codemode script saved with the `scripts` tool. Optional `args` and `input` objects are available to the script as `args` and `input`; both are `null` (QuickJS) or `None` (Starlark) when omitted.
2. `poo` runs the script inside a sandboxed engine (`poo/ext/codemode.Engine`) that exposes no host filesystem, network, or timers — only the session's offered tools.
3. Each tool call the script makes is dispatched through `poo.NestedCaller`:
   - **Permissions:** Every nested call is judged individually by the [permission policy and asker chain](/operations/permissions-and-safety). A refusal or error is returned to the script as structured data (`outcome`, `is_error`, `ok`) rather than crashing the run.
   - **Doom-loop detection:** A script's calls do not count toward the session's doom-loop thresholds; a runaway script is bounded by its own `exec_steps` and timeout instead.
   - **Session logging:** Each nested call is recorded in the [session log](/reference/session-log-v0) with mode `"nested"` and the parent `codemode` call's handle.
   - **Tool nesting:** Scripts can use `scripts` but cannot run `codemode`, `jobs`, `feeds`, `finish` or background-only tools.
4. Nested tool calls keep up to 1,000,000 characters of output internally so the script can filter or summarize large results. The result lists the total number of failures and up to five handles with reasons. This summary does not include the tools’ output or make the script fail. The script’s displayed output remains subject to `output_cap_chars` and the session’s observation cap.
5. If a script fails or times out partway through, `poo` still reports the call count and prior printed output. The model can then see what already ran.

## Engines

`poo` ships two engines behind the `poo/ext/codemode.Engine` interface. A custom binary that links no engine offers no `codemode` tool; see [Build Your Own Binary](/extending/custom-binary) for wiring engines.

### QuickJS (default)

`poo/ext/codemode/quickjs` runs QuickJS-NG compiled to WebAssembly under `wazero`. It requires no Node.js installation, mounts an inert null filesystem, and provides no network or timer APIs.

A script is the body of an async JavaScript function:

```js
const files = await Promise.all([
  tools.read({ path: "README.md" }),
  tools.read({ path: "go.mod" }),
]);
return files.map((r) => (!r.ok ? r.text : r.text.split("\n")[0]));
```

Key primitives:

- `await tools.<name>(args)` invokes a session tool and resolves to `{ handle, tool, outcome, text, is_error, ok, structured }`. `structured` is a native JSON value (or `null` when absent; invalid JSON remains a string).
- `Promise.all([...])` batches calls together. A batch executes concurrently when every call in it is read-only; otherwise calls run in submission order.
- `await parallel(() => [...])` overlaps independent calls, including writes. Tool promises must be created synchronously inside the callback and returned once each:

  ```js
  const [a, b] = await parallel(() => [
    tools.edit({ path: "a.txt", old: "draft", new: "final" }),
    tools.edit({ path: "b.txt", old: "draft", new: "final" }),
  ]);
  ```

  If two `poo` writes overlap on the same resolved path in one process, one returns `is_error: true` with `structured: { code: "edit_conflict" }`. `poo` does not detect shell command conflicts or roll back a batch.
- `r.ok` is false for a failed or denied call, or for a `bash` command that exits nonzero. The raw fields are unchanged.
- `text(result)` shows a tool result. For `bash` and registered CLI tools that return a command envelope, it shows readable output and keeps failure and truncation notices.
  Use `await tools.bash({ command: "git status --short" }).then(text)` for a short result.
  For large JSON results, select the data you need. Return it as JSON or pass its `JSON.stringify` output to `text`.
- `print(value)` appends a line to the script's output; `return value` returns a JSON value.
- `load(key)` returns the JSON value stored under a non-empty string key in the session's codemode store, or `undefined` when the key is missing. `store(key, value)` keeps a JSON value for later codemode calls; storing `undefined` deletes the key.
- Batches run in submission order, with at most 16 calls per batch.

### Starlark

`poo/ext/codemode/starlark` runs scripts in Starlark, a deterministic Python-like dialect with no file, network, clock, module-loading, or recursion capabilities, and an explicit execution-step budget (`exec_steps`).

Enable it with `tools.codemode.engine: starlark`:

```yaml
tools:
  codemode:
    engine: starlark
    exec_steps: 250000
```

Starlark builtins:

- `call(name, args)` runs one tool call and returns a dict with `handle`, `tool`, `outcome`, `text`, `is_error`, `ok`, and `structured`.
- `gather([(name, args), ...])` runs a batch of up to 16 calls in list order (concurrently when all calls are read-only, sequentially otherwise).
- `json.decode(text)` and `json.encode(value)` convert between JSON strings and Starlark values.
- `load_value(key)` returns the JSON value stored under a non-empty string key in the session's codemode store, or `None` when the key is missing. `store_value(key, value)` keeps a JSON value for later codemode calls; storing `None` deletes the key.
- `print(x)` records an output line.
- `exit(value)` ends the script and returns `value` as JSON.

## Store values

Codemode scripts keep small JSON values in the session's codemode store. QuickJS uses `load(key)` and `store(key, value)`; Starlark uses `load_value(key)` and `store_value(key, value)`. A missing key loads as `undefined` or `None`. Storing `undefined` in QuickJS or `None` in Starlark deletes the key; Starlark therefore cannot store a bare JSON `null`. Values are JSON copies, and the store has no top-level tool.

The store belongs to the session. Writes stage in the top-level run and commit only when it succeeds. A failed run discards its writes. Saved codemode scripts share the run's store, and each saved script's writes commit with its caller. Saved Bash scripts cannot reach it.

One value may hold at most 256 KiB of JSON. All keys and values together may hold at most 1 MiB. Successful runs that change the store append a `codemode.store` record to the [session log](/reference/session-log-v0#codemode-store), so resumed sessions keep their values.

## Call a saved script

Use `tools.scripts(...)` in QuickJS or `call("scripts", ...)` in Starlark to list, inspect, save or remove helpers. The session checks [permissions for each action](/operations/permissions-and-safety#permission-rules). A rule that asks is refused without prompting in a background job: the run that could answer is gone, so the call comes back denied. After a successful save, you can call the helper immediately:

```js
const saved = await tools.scripts({
  action: "save", name: "answer", script: "return 42"
});
if (!saved.ok) return saved.text;
return await scripts.call("answer");
```

```python
saved = call("scripts", {
    "action": "save", "name": "answer", "script": "exit(42)"
})
if not saved["ok"]:
    exit(saved["text"])
exit(call_script("answer"))
```

Each call resolves the current saved revision (unlike a top-level `saved` call, which pins its source at preparation). Helper lookup itself is not a separate permission-checked tool call; every tool the helper invokes still passes through the permission engine. The helper gets JSON copies of `args` and `input` and returns a JSON copy of its result. Omitted arguments and missing results become `null` in QuickJS or `None` in Starlark. A return value can contain up to 1,048,576 JSON characters in QuickJS or bytes in Starlark. Saved codemode scripts share the caller's [codemode store](#store-values), and their writes commit with the top-level run.

The helper shares the caller's runtime, tool permissions, output cap, timeout and Starlark step budget. QuickJS helpers also share `globalThis`, so pass inputs through `args` and `input` instead of globals. Its printed lines join the caller's output. Use `Promise.all` for independent QuickJS scripts, not the `parallel` callback.

Scripts can call themselves or each other. The top-level script starts at depth zero. Each branch has its own depth, but every call counts toward the run's total. The session log lists distinct revisions in `script_deps` on `tool.result` or `job.ended`, even if a script fails.

## Background execution

`codemode` supports background execution like other [background-capable tools](/capabilities/tools-and-jobs). Pass `background: true` on the tool call to run the script as a background job:

- The script's nested tool calls continue running after the originating turn ends, up to the job's timeout (`jobs.timeout_s`).
- Its output and return value arrive as a job result when the script finishes.
- Nested calls inside a batch cannot themselves request background jobs.

## Configuration

Configure codemode under `tools.codemode` in your settings file (see [Settings Reference](/reference/settings)):

```yaml
tools:
  codemode:
    engine: quickjs          # or "starlark"
    timeout_s: 120
    script_max_bytes: 65536
    max_script_depth: 8
    max_script_calls: 64
    output_cap_chars: 16384
```

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `tools.codemode.engine` | string | `"quickjs"` | Script runtime: `"quickjs"` or `"starlark"`. |
| `tools.codemode.timeout_s` | int | `120` | Wall-clock limit for one script run, in seconds. |
| `tools.codemode.script_max_bytes` | int | `65536` | Maximum accepted script length in bytes (64 KiB). |
| `tools.codemode.max_script_depth` | int | `8` | Maximum depth of saved script calls. Zero selects the default. |
| `tools.codemode.max_script_calls` | int | `64` | Maximum saved script calls per run. Zero selects the default. |
| `tools.codemode.output_cap_chars` | int | `16384` | Maximum printed characters retained before truncation (16 KiB). |
| `tools.codemode.exec_steps` | int | `10000000` (Starlark) | Execution step budget. Supported by Starlark only; setting it with QuickJS (or an unset engine) is a configuration error. |

To disable codemode in a session or profile, add `codemode` to `tools.disabled` or `profiles.<name>.tools.disabled`.
