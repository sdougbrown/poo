---
title: Fullscreen TUI
description: Using poo tui — the fullscreen transcript, editor, jobs panel, overlays, and host chrome.
---

# Fullscreen TUI

`poo tui` is poo's fullscreen terminal interface. It accepts the same flags as `poo repl` and launches `poo serve` as a subprocess. It drives the session over the wire protocol, drawing into the terminal's alternate screen.

Set `ui: tui` in your settings file to make a bare `poo` launch it. The `-c` and `--resume` shortcuts follow the same setting. The `tui` subcommand always launches it, whatever the settings say.

A new conversation runs under `tui_profile`, then `interactive_profile`, then `profile`. See [interactive profiles](/configuration/profiles-and-prompts#interactive-profiles-interactive-profile-repl-profile-tui-profile).

```bash
poo tui
poo tui --profile code --working-dir ./my-repo
poo tui --resume 0195c8a2-7b1e-7000-8000-000000000001
```

## Layout

From the top: the header, the transcript, the host's `widgets.above_editor` slot, the editor, and the footer. A blank row sits above the `widgets.above_editor` slot, and another sits between the editor and the footer. The footer's bottom row draws two slots side by side. The left slot's line before its last takes the row above. The jobs panel draws over the transcript, and the ask, palette and form overlays draw over its bottom rows.

A session whose conversation has not begun draws poo's own welcome where the header goes. The welcome names the build the server announced and the profile the session runs under, with one line of keys. A host that renders the [`header` slot](/capabilities/ui-plugins#slots) owns the position and replaces it, and the welcome turns off once the first turn fills the transcript.

While a run works, a spinner turns in place of the editor's `❯` mark. The client animates it, so it turns between state updates.

The transcript streams assistant text as it arrives. A resumed session loads its history before the editor takes a line.

When a provider request fails, the live transcript adds a short explanation and HTTP status to the settle reason when available. For example, `token expired (HTTP 401)` means you should refresh with the tool that manages your [credentials](/configuration/providers-and-auth). For a read-only Codex CLI or OpenCode store, use that tool instead of `poo auth refresh`.

A tool call starts collapsed, with its summary and outcome on one line. Click the tool line to toggle it, or press `Ctrl-O` to toggle the latest top-level call. Expand a call to read its inputs and result. For example, a delegation shows the prompt sent to the agent. If the preview cuts off, the TUI requests the full input from the session. If that fails, the preview stays visible. Close and reopen the call to retry. A collapsed script shows how many calls it made. Expand it to see its source, result, and nested call lines. Click a nested line to inspect that call on its own.

A feed input that reaches the session starts collapsed as `⇢ feed <instance>`, with the sender or fault beside it. Click the line to expand the formatted message: sender, fault, log path, message text and attachments. Click it again to collapse. A long feed input loads its full text when expanded. Replayed history draws feed inputs the same way. The `transcript_feed`, `transcript_feed_summary`, `transcript_feed_label` and `transcript_feed_body` theme roles style feed wakes, so a [UI plugin](/capabilities/ui-plugins) or `theme.json` can restyle them. The `feed_marker` theme setting changes or hides the `⇢` prefix.

A steer waits above the editor until the run delivers it. Only then does it enter the transcript, with a `»` marker. If the run settles before delivery, a notice asks you to send it again.

Replies render as markdown, as they do in [the repl](/getting-started/repl), in the theme's colors. Your own lines stay plain text. [UI plugins](/capabilities/ui-plugins) can label tool fields and style calls without reading the inputs or results. The transcript wraps to the terminal's width, and a resize wraps every block again.

## Keys

| Key | Behavior |
|---|---|
| `Enter` | Submit the draft. An idle session takes it as a prompt, and a run under way takes it as a steer. With the [slash popup](#slash-commands) open, complete the selected name first. |
| `Esc` | Close the slash popup, or the open form, palette or jobs panel. Cancel the run when one is active and none of them is open. |
| `Ctrl-J` | Insert a newline into the draft without submitting. |
| `Shift-Tab` | Cycle the chat model's reasoning level between runs. A notice explains when the model has no levels to cycle. |
| `Ctrl-P` | Open the command palette. |
| `Ctrl-O` | Expand or collapse the latest top-level tool call. |
| `Alt-J` | Open the jobs panel. |
| `Alt-M` | Turn [mouse capture](#mouse-and-selection) off or back on. |
| `y` / `n` | Allow or deny the permission ask the ask overlay shows. `Esc` denies it too. |
| `j` / `k` | Move the jobs panel's selection when it is open. |
| `x` | Cancel the selected job in the jobs panel. |
| `↑` / `↓`, `←` / `→` | Move through the palette's entries, or through a form's fields and a field's options. |
| `Ctrl-C` | Clear a non-empty draft, and quit when the draft is empty. |
| `PgUp` / `PgDn`, `↑` / `↓` | Move through a multiline draft. Past the draft's first or last row, or while the jobs panel is open, scroll the transcript. |

The keymap is data (`client/base`). A host may send its own with a view, and the client resolves the host's when it does.

A fresh session's draft grows into the transcript's rows, every one but the footer's, so a long first prompt stays on screen beside the welcome. Once the conversation has begun, the draft holds to six rows.

`Alt` keys need a terminal that sends `Alt` as an escape prefix. On macOS, turn on the terminal's "Use Option as Meta key" setting.

Bracketed paste inserts a single line literally. A multiline paste appears inline as `[Pasted N lines]`. Submit to send the original text, or delete the label to remove the whole paste. Without bracketed paste, the terminal types the paste key by key.

## Pasted files

A paste that names one file on this machine attaches the file instead of inserting text. Dragging a file into the terminal usually pastes such a reference. The interface accepts an absolute path or a `file://` URI, quoted or not, with the space or line break a drag adds. A paste that names a directory, a missing file, or another host's file stays text.

The interface copies the file into `attachments/` under the session's working directory. A [restricted `read`](/operations/permissions-and-safety#restrict-to-working-directory) can therefore reach it. While the copy runs, the draft shows `[Attaching <name>…]`, and `Enter` waits for it. A second file with the same name gets a number, such as `shot-1.png`. A file already under the working directory is not copied. When the interface creates `attachments/`, it adds a `.gitignore` that ignores the whole directory, so copies stay out of the repository.

Once the file lands, the draft shows `[name]`. On submit, the model and transcript receive `[Pasted file: attachments/<name>]` (or the original relative path if the file was already in the working directory). The model reads the file with its own tools. One draft can hold several pasted files. Deleting a chip deletes the reference, and the copy stays in `attachments/`. When the copy fails, the draft keeps the path as text, and the transcript says why.

Over ordinary SSH, a local path stays text because the file is not on the remote machine. The [REPL](/getting-started/repl) also keeps paths as text.

### Upload through tssh

Connect with `tssh` and run `/attach` (or `/attach [note]`) to open its local file chooser. If your tssh configuration selects an allowed auto-upload location, it can use that location instead. This command does not send an interrupt. Completed files land together under `attachments/upload-*/` in the session's working directory and appear in the draft as bracketed references. The note, if supplied, stays in the draft. The prompt contains only paths and the pasted-file marking, not the file contents.

The palette's **Toggle experimental drag receive** entry also lets tssh start an upload when you drag files or folders onto its terminal. This is off by default. When enabled, a bare Ctrl-C may wait about 300 ms (600 ms inside tmux); sender timing varies. If typing or a bracketed paste breaks the upload prefix, the interface immediately handles the Ctrl-C and that input in order. Two Ctrl-Cs on a nonempty draft clear it and then quit, rather than merging into one. When the mode is off, Ctrl-C has its usual behavior.

## Slash commands

Type `/help` for the commands shared with [the REPL](/getting-started/repl#slash-commands). Type [`/reload`](/capabilities/ui-plugins#reload-ui-plugins) to apply UI plugin edits to this session. `/less` is available only in the REPL. A [UI plugin](/capabilities/ui-plugins#slash-commands) can add its own slash commands, which appear in completion and in `/help` beside the built-in ones.

A draft that starts with `/` opens a completion popup over the bottom of the transcript. It lists each command whose name starts with the typed word, beside its help line. The session's [skills](/capabilities/skills#invoking-a-skill-by-name) follow the commands, including hidden ones. Once you type past the `/`, skills without a `-` or `_` in their name come before the rest, so `/principles` precedes `/principle-…` skills. `↑` and `↓` move the selection. `Enter` completes the first word to the selected name and keeps any typed arguments, and so does `Tab`. When the selection already matches the typed word, `Enter` submits the draft. `Esc` closes the popup until the draft loses its `/`.

Elsewhere in the draft, type `/` followed by at least two characters of a skill name, such as `/co` for `/code-review`. The popup lists matching skills and their help, not commands, in the same order. Ordinary prose never opens it.

Use `↑` and `↓` to choose a skill and `Tab` to insert its full name with the slash. `Esc` closes the popup without changing the draft. `Enter` still sends the draft without completing the name.

A `/` line that names a skill invokes it: the session hands the model the skill's guidance. A line that names neither a command nor a skill reaches the model as you typed it.

A skill's name anywhere in the draft is a [mention](/capabilities/skills#mentioning-a-skill): the session points the model at the skill's file. The draft underlines each mention in the theme's accent color, `/name` included. A quoted name, or one in backticks, stays plain, and the model gets no pointer for it.

Use `/model` to open the chat model picker, or `/model <name>` to select an exact name. Other text filters the picker. `/models` re-probes the endpoints before opening the picker. `/thinking` cycles the reasoning level, and `/thinking <level>` sets it.

`/cancel` cancels the run, `/bg` moves an eligible call to a background job, and `/quit` closes the session. `/copy` puts the last reply on the clipboard as its Markdown source, the same text the palette's "Copy the last reply" entry copies. `/compact [focus]` runs [on-demand compaction](/capabilities/compaction#on-demand-compaction-session-compact-and-compact) while idle, passing optional focus text to the strategy.

`/cd` lists the repositories the session has written to and marks the one the footer draws. `/cd <dir>` points the footer at the repository that holds `<dir>` and holds it there, and `/cd -` drops that choice.

### The footer

The footer's left line names where the session works: the folder, the branch with its worktree markers, then the chat model and its reasoning level. The folder and the branch are the *focus* repository's.

A session is opened in one directory. That directory is what relative paths resolve against, what the permission policy judges a path against, and what a resume is keyed to. An agent that opens a worktree writes to it by absolute path, and the session's own directory never changes. The focus moves to the repository those writes land in, so the branch on the row is the one the work is on.

The focus moves when a write reaches a repository twice, and stays until another repository does. Writes to a directory outside any repository, such as `/tmp`, are ignored.

Two established repositories are a contest. The [decision model](/capabilities/decision-model) picks between them, and the first one written to twice keeps the focus when no decision model is configured.

Only `edit`, `write` and `patch` are counted. Work done entirely through `bash` moves nothing, and `/cd <dir>` points the row at it.

## Two modes

The interface asks the server for the view surface on the handshake. The server's answer decides the mode.

- **Host mode.** A server that links a view host announces the `view` capability. The interface opens a view, draws the host's chrome, and resolves keys against the host's keymap. Each available action goes to the host as `view/intent`, and the host routes it.
- **Base-intents mode.** A server with no view host announces no `view`. The interface draws a plain footer from the live state. It evaluates the base intent table locally and routes each intent to its wire method.

The built-in footer has two rows. The top row shows the working directory's folder after `⌂` and the branch after `⎇`, as the [REPL statusline](/getting-started/repl) does. Base-intents mode reads no repository, so its top row shows the folder only. The bottom row shows the chat model and reasoning level on the left. Usage, context fill, cache hits when reported, and background work sit on the right.

On narrow terminals, the top row drops the branch, then cuts the folder short. On the bottom row, the right slot takes precedence, and the model gives way to it. The right slot drops cache hits, usage, then context before the job count. On a terminal too short for the transcript and both rows, the top row goes first. Customize its colors in [theme.json](/configuration/settings-discovery#tui-theme-discovery).

Base-intents mode is the normal mode against a hostless server, not a fallback. Every action a host would route has a wire method behind it, and the same keys do the same thing in both modes.

Either mode requires the server's `live_state` contract. A server built before it is refused with a message asking you to upgrade poo. Without live state the client has nothing to render the jobs, feeds and availability from.

## Permission asks

The interface declares `permission_answers` on the handshake, so the server sends it each permission ask its policy raises. The ask overlay shows the tool, its class and what the call does. `y` allows that call and `n` or `Esc` denies it. Each answer names the ask on screen, and the next waiting ask opens in its place. Keys the overlay does not bind still reach the editor.

Only the overlay's own keys answer an ask. A host's key binding, a plugin's palette command, or a binding in another focus that names `ask.allow` or `ask.deny` does nothing. An ask that another asker holds, such as the decision model, opens no overlay.

## Palette and forms

`Ctrl-P` lists the host's entries and local entries such as the jobs panel or "Copy the last reply". Without a host, it also lists model switching and backgrounding. Type to filter titles, then press `Enter` to run the selection. An unavailable entry shows its reason.

A palette entry that opens a form, such as "Switch the model or reasoning", draws the form the host sends. The arrows change a select field, and the client judges each edit with the form's own rules. When the drafted model changes, the reasoning levels offered follow it without a request to the server. A model with no reasoning control hides the reasoning field. `Enter` submits the form, and the host judges it again before it routes the change. When the host refuses, the form stays open with the host's reason.

## Jobs and feeds

The jobs panel lists one row per job, with its tool, status and age. It also lists one row per feed, with the feed's target and status. `x` on a job's row sends `job.cancel` for that job. A job whose row has ended cannot be cancelled.

The built-in footer shows the running job count. An exclamation mark signals a feed that needs attention. A host can draw its own indicator.

## Resuming

`-c` opens the most recent session in the working directory, and `--resume <id>` opens the one an id names. Both work as they do for the REPL. The interface loads the session and pages its history below the sequence the load stopped at. The next prompt goes to the same session.

On exit, the interface prints the session's name and the `poo tui --resume` command.

## Terminal

The interface uses the terminal's alternate screen and restores it on exit. The 256-color palette is the floor: the base theme names a color index for every token, and the client paints the index.

Every string the interface draws from outside is stripped of escape sequences and control characters before it is styled. That covers assistant text, tool names and results, job names, and feed values. A tool's output can neither paint over the interface nor reach the terminal's own controls.

## tmux and remote terminals

At startup the interface asks the terminal what it supports. It turns a feature on only when the terminal confirms it, and a terminal that ignores a query gets the fallback.

| Query | Confirmed | Fallback |
|---|---|---|
| Keyboard protocol (`CSI ? u`) | Kitty keyboard protocol | Legacy key encoding |
| Synchronized output (DECRQM 2026) | Each frame draws as one update | Frames draw unsynchronized |
| Truecolor (XTGETTCAP `RGB`) | 24-bit color | The colors `TERM` and `COLORTERM` name |

A device attributes request (DA1) follows the queries. A terminal answers in order, so the DA1 answer ends the wait. The queries share a 50 ms timeout, or 150 ms when `SSH_CONNECTION` is set. The interface asks while the server starts. An answer that arrives late still reaches the interface.

Every terminal receives a request for the keyboard protocol's basic disambiguation. A terminal that does not speak the protocol ignores it, as does a tmux without `extended-keys`. Keys then arrive in the legacy encoding.

### Mouse and selection

The interface captures the mouse. The wheel scrolls the transcript, or the jobs panel when it is open, and a click expands a tool call. While you read above the newest line, new output does not move the view. Scroll back to the bottom, and the transcript follows new output again.

Drag across visible text, including the draft, to highlight it. Release to copy it to the clipboard. The screen holds still during the drag.

What a drag copies is the text before the width wrapped it: a paragraph the terminal broke over four rows copies as one line, and a long url or command split at a row's end copies whole. The source's own line breaks stay, so two paragraphs selected together stay two. The copy is exact: a block is only re-read when every character of it is accounted for, so a selection the source cannot explain, as across an overlay, keeps those rows as they read.

The `ui_copy` setting picks the mode: `source` (the default) reads the rows back from their source, and `screen` copies them exactly as they read, wrapped breaks included. The palette's **Toggle copying the screen instead of the source** entry switches the two while the interface runs.

Copying requires a terminal that accepts clipboard writes via Operating System Command 52 (OSC 52). Inside tmux, enable `allow-passthrough` too.

For terminal-native selection, hold `Shift` while you drag (`Option` in iTerm2). The terminal handles the drag itself, so the selection can cross tmux panes.

`Alt-M` or the palette's "Toggle mouse capture" entry turns capture off, and on again. `--mouse=false` starts with capture off. With capture off, a drag selects as it does in a shell, and a click no longer expands a tool call. Inside tmux with `mouse on`, the drag selects in tmux's copy mode, within the pane.

With capture off, most terminals send `↑` and `↓` for the wheel in the alternate screen. Those keys scroll the transcript once the cursor is on the draft's edge row. tmux with `mouse on` drops the wheel instead. These bindings send the arrow keys to a pane that takes no mouse, and pass the wheel to one that does:

```
bind -n WheelUpPane if -F '#{mouse_any_flag}' { send -M } { if -F '#{alternate_on}' { send -N 3 Up } { copy-mode -e } }
bind -n WheelDownPane if -F '#{mouse_any_flag}' { send -M } { if -F '#{alternate_on}' { send -N 3 Down } }
```

In nested tmux, add them to each tmux that turns `mouse on`.

### Title and clipboard through tmux

The interface sets the terminal title to `poo`. The palette's "Copy the last reply" entry puts the newest reply on the system clipboard through OSC 52, the terminal's clipboard sequence.

When `TMUX` is set, both sequences go through tmux passthrough to the terminal outside tmux. tmux drops them quietly unless passthrough is on:

```
set -g allow-passthrough on
```

The interface wraps a sequence once, for the tmux it runs in. In nested tmux, the outer tmux receives a plain sequence. It forwards the clipboard with `set -g set-clipboard on`, and it shows the title with `set -g set-titles on`.

### Check a terminal with `--doctor`

`poo tui --doctor` runs the startup queries and prints what it asked, what answered, and what fell back. It also says which [pasted files](#pasted-files) attach. It then exits 0 without starting a server. Inside tmux, the output looks like this:

```
terminal: TERM=tmux-256color
tmux: TMUX is set: the title and the clipboard go through tmux passthrough
  tmux drops them unless allow-passthrough is on
mouse: captured; --mouse=false leaves it to the terminal
attachments: a pasted path to a file on this machine attaches it; one outside the working directory is copied into attachments/
queries: shared timeout 50ms
  query                asked                  answer  result
  keyboard protocol    "\x1b[?u"              none    fallback: legacy key encoding
  synchronized output  "\x1b[?2026$p"         reset   on: synchronized output
  truecolor            "\x1bP+q524742\x1b\\"  none    fallback: the colors $TERM and $COLORTERM name
  device attributes    "\x1b[c"               1;2;4   the terminal answers queries
```

A `none` answer under a `device attributes` row that answered means the terminal does not support that query. A `device attributes` row with no answer means the terminal stayed silent, and every query fell back at the timeout.
