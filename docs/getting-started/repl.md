---
title: Interactive REPL
description: Using poo repl — vi input mode, Bash Ctrl chords, slash commands, permission prompts, statusline, and continuing or resuming sessions.
---

# Interactive REPL

`poo repl` is poo's terminal interface. By default, it runs standalone with a private `poo serve` subprocess. Replies render as Markdown with syntax-highlighted code blocks. At a terminal, each tool call draws one line with its summary and outcome, and `Ctrl-O` inspects the latest call.

## Starting the REPL

```bash
# Launch the default UI (repl)
poo

# Explicit subcommand with flags
poo repl --profile code --working-dir ./my-repo
```

Running bare `poo` launches the interface configured by `ui` in settings (defaulting to `repl`). If no settings file exists yet, bare `poo` runs an interactive setup flow in the terminal to configure a sign-in and chat model.

To use a different default profile in interactive sessions than in headless `poo run` / `poo serve` invocations, set `interactive_profile` in your settings file. `repl_profile` overrides it for the REPL alone. See [interactive profiles](/configuration/profiles-and-prompts#interactive-profiles-interactive-profile-repl-profile-tui-profile).

When stdin and stdout are both terminals, the REPL pins the input editor and statusline to the bottom. The transcript scrolls above them. When piped, it falls back to plain line-oriented I/O.

## Keep a session running between terminals

Start `poo server` in one terminal. In another, run `poo --attach` or specify the socket with `poo --server <path>`. Both require a running server. Use `poo --standalone` instead to ignore `POO_SERVER` and `server.auto_attach`.

Type `/detach` to leave work running. Find the session ID with `poo server ps`, then reconnect with `poo --attach --resume <session-id>`. For a custom socket, use `poo --server <path> --resume <session-id>`.

On a shared server, `/quit` requests a close with `IfIdle` set. Another attached client or an active run, job, or feed triggers `session_busy`. Choose detach (`d`), kill (`k`), or cancel (`c`) to stay connected.

## Input Editing and Keybindings

At a terminal, the REPL uses a readline editor in **vi insert mode** (`vi-insert`) and persists input history in `<user-cache-dir>/poo/repl-history-v2`. A pasted file path stays text: only the [fullscreen TUI](/getting-started/tui#pasted-files) attaches pasted files or [uploads through tssh](/getting-started/tui#upload-through-tssh).

### Control Keys and Bash Chords

| Key | Behavior |
|---|---|
| `Enter` | Submit the entire draft (including multi-line drafts). |
| `Ctrl-J` | Insert a newline into the draft without submitting. |
| `Esc` | Stop the active turn/run if working; switch to vi command mode (`vi-command`) when idle. |
| `Ctrl-C` | Cancel the active run if working; clear the current draft if non-empty; exit the REPL (exit code `130`) when the prompt is empty. |
| `Shift+Tab` | Cycle the chat model's reasoning level (same as `/thinking`). |
| `Ctrl-O` | Show or hide the latest tool call's inputs and result above the prompt. |
| `PgUp` / `PgDn` | Page through the inspected call without changing the draft. |
| `Ctrl-A` | Jump to the beginning of the line. |
| `Ctrl-E` | Jump to the end of the line. |
| `Ctrl-B` | Move cursor back one character. |
| `Ctrl-F` | Move cursor forward one character. |
| `Ctrl-T` | Transpose the two characters before the cursor. |
| `Ctrl-K` | Kill from the cursor to the end of the line. |
| `Ctrl-U` | Clear from the cursor to the start of the line. |
| `Ctrl-W` | Cut the word behind the cursor. |

### Steering an Active Run

Submitting a regular message (not a slash command) during an active run sends a **steer** message (`run/message`). The session queues it and delivers it to the model at the end of the current turn. Slash commands other than `/bg` wait until the run settles.

At a terminal, a steer waits on a pending line above the prompt until the session delivers it. The transcript then echoes it with a `»` mark. If the run settles first, a notice names the steer so you can send it again.

### Tool calls

At a terminal, a tool call draws one line once its result lands: the tool, its summary, and the outcome. A `codemode` call also counts the nested calls its script made, and those calls draw no lines of their own.

`Ctrl-O` opens a strip above the prompt with the latest call expanded. The strip shows labelled inputs, the result, and one line per nested call. For example, inspect a delegation to read the agent's prompt or a script to read its source. When the preview cuts off, the REPL requests the full input. If the request fails, reopen the strip to retry. Use `PgUp` and `PgDn` to read a long input. Press `Ctrl-O` again to close the strip. The strip leaves the transcript and the draft as they are. Piped output draws every call and a preview of its result.

## Slash Commands

| Command | Description |
|---|---|
| `/model` | List available models in the catalog (numbered), marking the active chat model with `←`. |
| `/model <text>` | Switch to an exact model name, or filter the catalog by fragment. A single match switches immediately; multiple matches print a ranked, numbered list. |
| `/model <number>` | Switch to a model by number from the most recent `/model` or `/models` list. |
| `/models` | Probe configured endpoints for what they currently serve, refresh the catalog, and list the models. Supports `/models <text>` and `/models <number>`. |
| `/roles` | List the session's movable model roles — chat, decider — and the model each answers to. |
| `/roles <role> <model>` | Move one role to a named model between runs, without touching the other roles. The server refuses a decider model that cannot answer decision questions. |
| `/thinking` | Cycle the reasoning level (`default`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, `off`). Same as `Shift+Tab`. |
| `/thinking <level>` | Set the reasoning level explicitly, or pass a token budget for budget-based models. `default` omits the reasoning field; `off` asks the model not to think. |
| `/bg` | Move the currently running backgroundable tool call (such as `bash`) into a session background job without restarting it. |
| `/cd` | List the repositories the session has written to, most recent first, marking the one the footer draws. |
| `/cd <dir>` | Point the footer at the repository that holds `<dir>`, and hold it there. |
| `/cd -` | Drop that choice, so the footer follows the session's own writes again. |
| `/less` | Open the session transcript in `less -R`. |
| `/copy` | Copy the last reply to the system clipboard as its Markdown source, through OSC 52. |
| `/compact [focus]` | Run [on-demand compaction](/capabilities/compaction#on-demand-compaction-session-compact-and-compact) while idle. Optional focus text guides what the replacement keeps. |
| `/help` | Show the command list (aliases: `/h`, `?`). |
| `/cancel` | Cancel the active run. |
| `/detach` | Exit the REPL without closing the shared session. |
| `/kill` | Close the shared session for everyone, even during active work. |
| `/quit` | Close and exit, prompting if the shared session is busy (aliases: `/q`, `/exit`). |

Inside tmux, enable [`allow-passthrough`](/getting-started/tui#title-and-clipboard-through-tmux) for `/copy`. Without it, tmux drops the clipboard write.

::: tip Where the footer points
A session opened in one repository often does its work in a [linked worktree](/getting-started/tui#the-footer). The focus follows the writes that land in another repository, and `/cd` overrides it. The session's working directory never moves: relative paths, the permission boundary and a resume all keep reading the directory the session was opened in.
:::

::: tip Backgrounding with `/bg`
`/bg` only moves a call when exactly one backgroundable call is running. The promoted job survives run cancellation and extends a `bash` call's timeout to twice its foreground bound (capped at `jobs.timeout_s`). Pass `background: true` at launch when a command needs the full job timeout.
:::

## Permission Prompts

The REPL declares the `permission_answers` wire capability, so asks routed to the `wire` asker appear inline in the terminal:

```text
⚙ permission · bash
rm -rf build/
  allow bash? [y/N]
```

Type `y` or `yes` to allow the call. Any other input — including pressing `Enter` on an empty line or reaching EOF — denies the call. See [Permissions & Safety](/operations/permissions-and-safety) for configuring rules and askers.

## Statusline

The statusline sits on the bottom row of the pinned footer (or inline before the prompt when no pinned footer is active) and displays:

```text
⌂ my-repo │ ⎇ main │ gpt-6 │ 🧠 medium │ ctx 12.4k/128k
```

- **Folder (`⌂`)** — basename of the session's working directory.
- **Git branch (`⎇`)** — current branch or short commit hash when in a detached HEAD (omitted outside a git repository).
- **Model** — active chat model name.
- **Reasoning (`🧠`)** — active reasoning level (omitted when set to `default`).
- **Context fill (`ctx`)** — input token count from the most recent request against the model's prompt limit.

## Continuing and Resuming Sessions

Logged sessions can be reopened directly from the command line:

```bash
# Reopen the most recently active unlocked session for the current directory
poo repl --continue
poo repl -c
poo -c

# Reopen a specific session by ID
poo repl --resume <session-id>
poo --resume <session-id>
```

Find session IDs with `poo sessions list`. On exit, the REPL prints the session's name and the `poo repl --resume` command.

When a session is reopened:

- It keeps its working directory and profile. If you switched models with `/model`, it resumes with your last selection.
- The REPL renders up to the **newest 500 history items** as scrollback before the first prompt. None of the replayed scrollback is re-sent to the model.
- When the server [separates reasoning from replies](/extending/wire-protocol#assistant-message-history), the REPL shows recorded reasoning under `· thinking ·` before the reply. If there’s no reply, the reasoning appears on its own. `/copy` copies only the last reply. Older servers can combine both in one message.
- If the previous process crashed, any recovery actions (such as a truncated tail or interrupted runs) are shown as a warning.
- `--continue` skips sessions currently locked by another process.

### Refusals (Exit Code 2)

The REPL refuses to start and exits with code `2` when:

- Both `--continue` and `--resume` are passed together.
- `--continue` finds no unlocked logged session matching the working directory.
- `--ephemeral` or `session.mode: ephemeral` is active.
- `--resume <id>` targets a session whose recorded working directory differs from the current one (resume from that directory or pass `--working-dir <dir>`).
