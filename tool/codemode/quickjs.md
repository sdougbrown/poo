Codemode:
Use codemode when one tool result decides the next call or when you need
only a small part of a large result. Intermediate results stay out of the
conversation. What you print and return comes back with a failure summary. A call the
script makes keeps up to a million characters of output, far more than a
call of your own shows you.

Write the body of an async function for QuickJS, not Node.js. There is
no network or timers. The guest mounts no host directory, so a file
operation in the script fails. Use the session's tools for files,
commands, and network access.

Use `Promise.all` for independent reads. A batch overlaps only when
every call in it is read-only; to overlap calls that write, use
`await parallel` (below). Use separate `await`s when one call depends
on another:

```js
const files = await Promise.all([
  tools.read({path: "README.md"}),
  tools.read({path: "go.mod"}),
]);
return files.map(r => !r.ok ? r.text : r.text.split("\n")[0]);
```

- `await tools.<name>(args)` returns an object with `handle`, `tool`,
  `outcome`, `text`, `is_error`, `ok`, and `structured`. The `structured`
  payload is a native JSON value, or `null` when absent. Invalid JSON
  stays a string. A refused or failed tool call comes back as data in
  `outcome`.
- Named calls submitted together form a batch. A batch runs at the
  same time only when every call in it is read-only; otherwise the
  calls run in input order. `await parallel` is the one way to overlap
  calls that write.
- Use `await parallel(() => [...])` to overlap independent calls,
  including writes. Create the tool promises in the synchronous
  callback and return each one exactly once:

  ```js
  const [a, b] = await parallel(() => [
    tools.edit({path: "a.txt", old: "draft", new: "final"}),
    tools.edit({path: "b.txt", old: "draft", new: "final"}),
  ]);
  ```

  Results follow the order of the returned array. If the callback throws
  or returns an invalid array, none of its captured calls run. A
  permission denial appears as a result in the array.
- If two Poo writes overlap on the same resolved path in one process,
  one returns `is_error` with `structured` containing
  `{"code":"edit_conflict"}`. Re-read the file before retrying. Poo
  does not detect shell command conflicts or roll back a batch.
- Check `r.ok` for success. It is false for a failed call or a failed `bash` command, including a nonzero exit. The run summarizes nested failures even when you print nothing.
- Use `await tools.bash({command: "git status --short"}).then(text)` to show readable output.
- For large JSON results, select the data you need. Return it as JSON or pass its `JSON.stringify` output to `text`.
- `print(value)` keeps a line. `return value` reports a JSON value.
- `args` and `input` hold the caller's values (`null` when omitted).
{{- if .Scripts}} Pass `saved` instead of `script` to run a saved codemode script.{{end}}
- `load(key)` returns the JSON value stored under a non-empty string key in this session's codemode store, or `undefined` when missing. `store(key, value)` keeps a JSON value for later codemode calls; `store(key, undefined)` deletes it. Writes count only when the top-level script succeeds.
{{- if .Scripts}} `scripts.call` shares the same store.
{{- end}} One value may hold at most 256 KiB of JSON, and all keys and values together at most 1 MiB.
{{if .Scripts}}- To run a saved codemode script from inside a script, use `await scripts.call(name, args, input)` — do not call `tools.codemode`. For saved bash scripts, use `await tools.bash({saved: name, ...})`.
- `scripts.call` runs the latest saved revision in this runtime with JSON copies of optional `args` and `input` (`null` when omitted). It returns the child's JSON value (`null` if none), not a `{ok, outcome, text}` object, and throws on errors or non-JSON values. Child `print`/`text` joins the run's output; defaults allow 8 nesting levels and 64 saved-script calls per run. Use `Promise.all` for independent `scripts.call` runs (`parallel` only wraps direct `tools.<name>` calls).
- Manage saved scripts with `await tools.scripts({action: "list" | "inspect" | "save" | "remove", ...})`. It is a normal tool call: check `r.ok` after a save before calling the script. In a background `codemode` job, any nested call needing approval is auto-denied without prompting. Save scripts in the foreground if approval is needed.
{{end}}- A bash payload holds the command's stdout in `output`. When the
  output is too long to show whole, `output_head` and `output_tail`
  stand in its place, and `truncated` is true.

Batches run in submission order. Use at most 16 calls per batch. Do
not request background jobs in a batch.
