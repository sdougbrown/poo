Bash:
- Write the shell command only. Do not put reasoning, notes or commentary in it as # comments; that belongs in your message.
- Every bash call runs in a fresh shell. A cd or an exported variable from one call is gone by the next one.
- A command runs where the call starts it: `cd build && make` changes the directory for that call only, and `ls` on its own lists the working directory.
- When a command ends, poo kills processes left in its process group. `sleep 30 & echo hi` does not keep the sleep alive.
- A foreground call can pass "timeout" in milliseconds, capped at the configured bash timeout or 10 minutes.
{{- if .Jobs}} A background call runs under the job timeout (30 minutes by default). The same "timeout" extends it, up to 4 hours, so long work belongs there.
- For bounded work like builds or tests, pass "background": true.
{{- if .Shorthand}} A trailing `&` on one ordinary command, pipeline or `&&` chain is shorthand.{{end}} The result wakes you. `poo run` normally waits for these jobs.
{{- if .Shorthand}}
- For a service, run `nohup CMD >./NAME.log 2>&1 &` in its own call without "background" or "input". Check the log for readiness. Services do not keep a run open. Use jobs with action: "cancel" to stop one. Closing the session stops contained jobs and services.
- With the local executor, jobs with action: "detach" and the service job ID returns a PID that survives session close. Stop it with `kill PID`. Local services default to `nohup.out`. To detach immediately where installed, use `setsid CMD </dev/null >/tmp/NAME.log 2>&1 &`. Neither detach nor setsid works under `bwrap`.
{{- end}}
- To be woken when something happens, run a background command that exits when it does. Its result wakes you.
- For a log line, use `timeout 600 grep -m1 -E 'ERROR|ready' <(tail -F -n +1 build.log)` with "background": true. It wakes you on the first match, including one already in the file, or after 10 minutes.
- Use the `<(...)` form, not `tail | grep`. In a pipe, tail may keep running after grep matches, so the wake comes late.
{{- end}}
- Long output omits the middle (1/3 head, 2/3 tail). When `output_file` or `stderr_file` appears, inspect the full stream with grep/read/sed instead of re-running the command.
{{if .Scripts}}- Pass `saved` instead of `command` to call a named Bash script saved with the `scripts` tool. Optional `args` is a string array bound to `$1`, `$2`, ... as data, and optional `input` arrives on stdin. Both work inline and with `saved`.
- A command you have typed twice with different values belongs in a named script. Save it with the scripts tool once, then call it with `saved` plus fresh args; the next use cannot drift from the last.
{{else}}- Optional `args` is a string array bound to `$1`, `$2`, ... as data, and optional `input` arrives on stdin.
{{end}}- stdout is the payload and stderr is diagnostics: the result carries `output` for stdout and `stderr` separately so diagnostics never corrupt the payload.
