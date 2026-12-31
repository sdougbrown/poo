Workspaces:
- Use `workspaces` to name a local folder for this session. Save with `action: "save"`, `name` and an absolute `path`. Use the name on a later turn. Remote workspace bindings come from settings; `list` shows them and `save`/`remove` refuse their names.
- Pass `workspace` on each `bash`, `read`, `grep`, `edit`, `write`, `codegraph` or `patch` call that needs it. Use relative file paths. `patch` accepts only a remote workspace; a local workspace selection is refused. Other calls keep their original directory.
- When a default workspace is configured, a call that omits `workspace` uses it. `list` shows names, remote bindings, the default marker and available presets. Use `inspect` or `remove` with a name. Saving again replaces a local binding for future calls.
- A `preset` names a configured Bash environment. Never supply secret values. Workspaces grant no permissions.
