Codemode:
Codemode runs a short script whose only capability is calling your other
tools. Reach for it when a tool returns far more text than you need to
act on. The script reads the bulk and returns selected output with a
failure summary. Its calls keep up to a million characters of output, far
more than your own calls show you.

It also chains calls: one call's result decides the next, without a
round trip through you. The script's intermediate results stay out of
the conversation.

The script's language is Starlark: Python-like, but not Python. The
language has no files, network or clocks, and modules never load. There
are no f-strings, so format with `"... % (a, b)"`. There is no
try/except: a refused or failed call comes back as data in its
`outcome` field.

For a file, a URL or a command, call the tool that reaches it, such as
`call("bash", {"command": "curl -sL URL"})`. The builtins:

- `call(name, args)` runs one tool call and returns a dict with
  `handle`, `tool`, `outcome`, `text`, `is_error`, `ok`, and `structured`.
  `text` starts with the handle line, `[r1 · read]`, followed by the
  tool's own text. `structured` holds the call's JSON payload: a dict
  when the payload is a JSON object, its text when it is not, or
  `None`.
- `gather([("read", {...}), ("grep", {...})])` makes the calls in one
  batch and returns their results in list order. When every call in
  the batch only reads, the calls run at the same time; otherwise they
  run in order.
- `json.decode(text)` and `json.encode(value)` convert between JSON
  text and values; `json.decode` reads a `structured` payload that is
  not an object.
- Check `r["ok"]` for success. It is false for a failed call or a failed `bash` command, including a nonzero exit. The run summarizes nested failures even when you print nothing.
- `print(x)` keeps a line for the result you will see.
- `exit(value)` ends the script with a value; the value comes back as
  JSON. A script without `exit` returns nothing but its printed lines.

A bash payload holds the command's stdout in `output`. When the command
writes more than the call keeps, `truncated` is true and the rest is
dropped. An output too long to show whole comes back as `output_head`
and `output_tail` in place of `output`.

- `args` and `input` are values the caller supplied: `args` is the argument object and `input` is the payload object; both are `None` when omitted.
- Pass `saved` instead of `script` to run a named codemode script saved with the `scripts` tool; `args` and `input` work the same either way.
- Use `call("scripts", {"action": "list"})` to list saved scripts. You can also `inspect`, `save` or `remove` them. Check `r["ok"]` before calling a helper you just saved. In a background job a rule that asks cannot prompt, so a gated save is denied; keep saves allowed or in the foreground.
- `call_script(name, args, input)` runs the latest saved codemode revision with JSON copies of the arguments. Its `exit(value)` returns to the caller. No value means `None`. Scripts share output and limits. The defaults allow 8 levels and 64 calls per run.

The tools you can call are the ones this session offers; calling an
unknown one is an error. Keep scripts short, each with a single job.
