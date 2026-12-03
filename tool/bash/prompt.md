Bash:
- Write the shell command only. Do not put reasoning, notes or commentary in it as # comments; that belongs in your message.
- Every bash call runs in a fresh shell. A cd, an exported variable or a background job from one call is gone by the next one. Use absolute paths, or start each command where you want it.
- A command runs where the call starts it: `cd build && make` changes the directory for that call only, and `ls` on its own lists the working directory.
- A command ending in a bare `&` becomes a background job; its result arrives later as a message.
- All processes the command leaves running are killed when it returns.
- A foreground call can pass "timeout" in milliseconds, capped at the configured bash timeout or 10 minutes. A background call runs under the job timeout (30 minutes by default). The same "timeout" extends it, up to 4 hours, so long work belongs there.
- Work that has to keep running belongs in a background call. Pass "background": true and the call runs asynchronously, returning at once; the result arrives later as a message.
- Long output is truncated with the middle elided. Use grep/sed/head/tail to inspect narrower ranges.
