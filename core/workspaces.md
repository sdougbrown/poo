Workspaces:
- Use `workspaces` to name a local folder for this session. Save with `action: "save"`, `name` and an absolute `path`. Use the name on a later turn.
- Pass `workspace` on each `bash`, `read`, `grep`, `edit` or `write` call that needs it. Use relative file paths. Other calls keep their original directory.
- `list` shows names and available presets. Use `inspect` or `remove` with a name. Saving again replaces the binding for future calls.
- A `preset` names a configured Bash environment. Never supply secret values. Workspaces grant no permissions.
