Bash:
- Write the shell command only. Do not put reasoning, notes or commentary in it as # comments; that belongs in your message.
{{if .PersistentBash}}- Foreground bash calls share one persistent shell per session, so a cd, alias, function or exported variable carries to the next foreground call. The observation reports the effective directory, shell generation, and when state was reset. Background jobs still run in fresh shells.{{else}}- Every bash call runs in a fresh shell. A cd, an exported variable or a background job from one call is gone by the next one. Use absolute paths, or start each command where you want it.
- A command runs where the call starts it: `cd build && make` changes the directory for that call only, and `ls` on its own lists the working directory.{{end}}
- All processes the command leaves running are killed when it returns.
- A foreground call can pass "timeout" in milliseconds, capped at the configured bash timeout or 10 minutes. A background call runs under the job timeout (30 minutes by default). The same "timeout" extends it, up to 4 hours, so long work belongs there.
- Work that has to keep running belongs in a background call. Pass "background": true and the call runs asynchronously, returning at once; the result arrives later as a message.
- A command ending in a bare `&` is shorthand for "background": true: the call becomes a background job, with the `&` dropped. The shorthand takes one command, pipeline or `&&` chain; anything else ending in `&` is refused, so pass "background": true for it.
- To be woken when something happens, run a background command that exits when it does. Its result wakes you.
- For a log line, use `timeout 600 grep -m1 -E 'ERROR|ready' <(tail -F -n +1 build.log)` with "background": true. It wakes you on the first match, including one already in the file, or after 10 minutes.
- Use the `<(...)` form, not `tail | grep`. In a pipe, tail may keep running after grep matches, so the wake comes late.
- Long output is truncated with the middle elided. Use grep/sed/head/tail to inspect narrower ranges.
