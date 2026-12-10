# Give the model a scratch SQLite database

Use this manifest to give a session a SQLite database for its own
working state. The model decides what to keep: task status, notes,
claims on work, results to query later.
The state lives in tables, not files in the worktree, and a compaction
never touches it. Two registered tools wrap the `sqlite3` CLI:

- `scratch_query` reads. It opens the database read-only and prints each
  statement's rows as a JSON array (`[]` before the first write).
- `scratch_exec` writes. It runs `CREATE TABLE`, `INSERT`, `UPDATE` and
  `DELETE`, and a `RETURNING` clause prints the affected rows.

Two tools instead of one let a permission rule allow reads and ask about
writes, or offer one without the other.

## Set up

1. Put `sqlite3` 3.40.1 or later on `PATH`. Earlier releases accept
   `-safe` but still let `readfile()` and `writefile()` reach any file.

2. Create the scratch directory. The tools do not create it, and they
   fail when it is missing. That keeps a sandboxed command from writing
   to a directory that disappears when the command exits:

   ```sh
   mkdir -p "${XDG_STATE_HOME:-$HOME/.local/state}/poo/scratch"
   ```

3. Add the manifest to your poo settings. Replace the path with your
   checkout path:

   ```yaml
   cli_registry:
     paths: [~/Code/poo/_examples/scratchdb/tools.json]
   ```

   Alternatively, copy `tools.json` into poo's default registry
   directory (`$XDG_CONFIG_HOME/poo/cli-registry/`).

4. Under the [bubblewrap sandbox](../../docs/operations/sandbox.md),
   bind the scratch directory read-write. `$HOME` is not mounted in the
   sandbox, so without the bind both tools report that the directory
   does not exist:

   ```yaml
   tools:
     bwrap:
       rw_binds: [~/.local/state/poo/scratch]
   ```

   Use `$XDG_STATE_HOME/poo/scratch` instead when you set
   `XDG_STATE_HOME`.

## Where the database lives

Each session gets its own file,
`$XDG_STATE_HOME/poo/scratch/<session-id>.db`, or
`~/.local/state/poo/scratch/<session-id>.db` when `XDG_STATE_HOME` is
unset. Because a resume keeps
the session ID, a resumed session finds its tables again.

To share one database between sessions, set `POO_SCRATCH_DB` to a file
path in each session's environment. A parent that dispatches children
with the same `POO_SCRATCH_DB` shares its tables with them; a child
started without the tools in its profile has no access. When the shared
file sits outside the scratch directory, it is that file's directory
that must exist, and be bound under the sandbox. A shared file takes
one writer at a time; a write waits up to five seconds for the lock.

Delete the files you no longer need; nothing prunes them.

## How the pieces bind

- The tools receive only the benign environment (`PATH`, `HOME`, `LANG`,
  `LC_ALL`, `TMPDIR`) plus their `env` bindings. `XDG_STATE_HOME` and
  `POO_SCRATCH_DB` are forwarded through `env?:` bindings, and
  `session:id` supplies the session ID. The `sh -c` wrapper builds the
  database path from them.
- The SQL arrives on stdin, and the wrapper passes it to `sqlite3` as
  one argument, after `--`. No shell parses it. A one-argument script
  runs as SQL, with one exception: a leading `.` makes it a
  dot-command, so the wrapper refuses SQL that starts with `.`. That
  matters because `-safe` still allows `.trace` and `.testcase`, which
  write files.
- `-safe` refuses `ATTACH`, `load_extension()`, `readfile()`, and
  `writefile()`. Together with the dot-command guard, the tools reach
  only their own database. `-readonly` makes `scratch_query` refuse
  writes.
- The argument holds the whole script, so one call's SQL stays under
  the kernel's 128 KiB argument limit.
- The model does not need to remember its schema across a compaction:
  the database describes itself, and the query tool's description tells
  the model to read `sqlite_master` when unsure.
