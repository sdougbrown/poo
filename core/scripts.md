Saved scripts:
- `scripts` saves, lists, inspects and removes named scripts for this session. Saving binds a name to source code and an engine (`bash` or `codemode`); it does not run the code.
- Call a saved script with `bash` or `codemode` using `saved` plus fresh `args` and `input`. The same optional `args` and `input` work inline, so saving a working call does not change its behavior.
- For `bash`, `command` or `saved` supplies the script; `args` is a string array bound to `$1`, `$2`, ... as data, and `input` arrives on stdin. For `codemode`, `script` or `saved` supplies the script; `args` and `input` are objects available as `args` and `input`.
- `scripts` with `action: "list"` lists names, engines, revisions and source hashes. `action: "inspect"` prints one definition's source. `action: "save"` with a new name or source creates the next revision; `action: "remove"` removes a name.
- A replaced definition changes only future calls. Running jobs and feeds keep their top-level revision, while in-script helper calls resolve the latest revision on each call.
