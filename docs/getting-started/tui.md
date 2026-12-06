---
title: Fullscreen TUI
description: Using poo tui — the fullscreen transcript, editor, jobs panel, overlays, and host chrome.
---

# Fullscreen TUI

`poo tui` is poo's fullscreen terminal interface. It accepts the same flags as `poo repl` and launches `poo serve` as a subprocess. It drives the session over the wire protocol, drawing into the terminal's alternate screen.

Set `ui: tui` in your settings file to make a bare `poo` launch it. The `-c` and `--resume` shortcuts follow the same setting. The `tui` subcommand always launches it, whatever the settings say.

```bash
poo tui
poo tui --profile code --working-dir ./my-repo
poo tui --resume 0195c8a2-7b1e-7000-8000-000000000001
```

## Layout

From the top: the host's `header` slot, the transcript, the host's `widgets.above_editor` slot, the editor, and the footer. A blank row sits above the `widgets.above_editor` slot, and another sits between the editor and the footer. The footer draws two slots side by side. The jobs panel draws over the transcript, and the ask, palette and form overlays draw over its bottom rows.

While a run works, a spinner turns in place of the editor's `❯` mark. The client animates it, so it turns between state updates.

The transcript is the client's own. It streams the run's assistant text as it arrives, and draws each tool call with its result below it. A resumed session's history is paged in before the editor takes a line. The conversation you left sits above the prompt you are about to write.

Replies render as markdown, as they do in [the repl](/getting-started/repl), in the theme's colors. Your own lines and tool output stay plain text. The transcript wraps to the terminal's width, and a resize wraps every block again.

## Keys

| Key | Behavior |
|---|---|
| `Enter` | Submit the draft. An idle session takes it as a prompt, and a run under way takes it as a steer. |
| `Esc` | Close the open form, palette or jobs panel. Cancel the run when one is active and none of them is open. |
| `Ctrl-J` | Insert a newline into the draft without submitting. |
| `Shift-Tab` | Cycle the chat model's reasoning level, as in [the repl](/getting-started/repl). The key does nothing while a run is under way, or for a model with no levels to cycle. |
| `Ctrl-P` | Open the command palette. |
| `Alt-J` | Open the jobs panel. |
| `y` / `n` | Allow or deny the permission ask the ask overlay shows. `Esc` denies it too. |
| `j` / `k` | Move the jobs panel's selection when it is open. |
| `x` | Cancel the selected job in the jobs panel. |
| `↑` / `↓`, `←` / `→` | Move through the palette's entries, or through a form's fields and a field's options. |
| `Ctrl-C` | Clear a non-empty draft, and quit when the draft is empty. |
| `PgUp` / `PgDn`, `↑` / `↓` | Scroll the transcript while the jobs panel is open; the editor keeps them for its own editing until a transcript focus exists. |

The keymap is data (`client/base`). A host may send its own with a view, and the client resolves the host's when it does.

`Alt` keys need a terminal that sends `Alt` as an escape prefix. On macOS, turn on the terminal's "Use Option as Meta key" setting.

The interface turns on bracketed paste, so a paste lands in the draft as text and triggers no binding. A terminal without bracketed paste types the paste key by key.

## Two modes

The interface asks the server for the view surface on the handshake. The server's answer decides the mode.

- **Host mode.** A server that links a view host announces the `view` capability. The interface opens a view, draws the host's chrome, and resolves keys against the host's keymap. Each available action goes to the host as `view/intent`, and the host routes it.
- **Base-intents mode.** A server with no view host announces no `view`. The interface draws its own footer: the chat model, its reasoning level, tokens spent, context fill, and the job and feed chip. It evaluates the base intent table against the live state it pulls. An intent routes to the wire method it names: `prompt.submit` is `run/prompt`, `run.steer` is `run/message` with mode `steer`, and `job.cancel` is `job/cancel`.

Base-intents mode is the normal mode against a hostless server, not a fallback. Every action a host would route has a wire method behind it, and the same keys do the same thing in both modes.

Either mode requires the server's `live_state` contract. A server built before it is refused with a message asking you to upgrade poo. Without live state the client has nothing to render the jobs, feeds and availability from.

## Permission asks

The interface declares `permission_answers` on the handshake, so the server sends it each permission ask its policy raises. The ask overlay shows the tool, its class and what the call does. `y` allows that call and `n` or `Esc` denies it. Each answer names the ask on screen, and the next waiting ask opens in its place. Keys the overlay does not bind still reach the editor.

Only the overlay's own keys answer an ask. A host's key binding, a plugin's palette command, or a binding in another focus that names `ask.allow` or `ask.deny` does nothing. An ask that another asker holds, such as the decision model, opens no overlay.

## Palette and forms

`Ctrl-P` opens the command palette. It lists the host's entries and the client's own, such as the jobs panel and "Copy the last reply". Typing filters by title, and `Enter` runs the selected entry. An entry the session cannot run now is greyed with its reason and sends nothing.

A palette entry that opens a form, such as "Switch the model or reasoning", draws the form the host sends. The arrows change a select field, and the client judges each edit with the form's own rules. When the drafted model changes, the reasoning levels offered follow it without a request to the server. A model with no reasoning control hides the reasoning field. `Enter` submits the form, and the host judges it again before it routes the change. When the host refuses, the form stays open with the host's reason.

## Jobs and feeds

The jobs panel lists one row per job, with its tool, status and age. It also lists one row per feed, with the feed's target and status. `x` on a job's row sends `job.cancel` for that job. A job whose row has ended cannot be cancelled.

The footer's chip carries the running job count. It turns to the alert tone when a feed is restarting or faulted.

## Resuming

`-c` opens the most recent session in the working directory, and `--resume <id>` opens the one an id names. Both work as they do for the REPL. The interface loads the session and pages its history below the sequence the load stopped at. The next prompt goes to the same session.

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

A device attributes request (DA1) follows the queries. A terminal answers in order, so the DA1 answer ends the wait. A terminal that never answers costs at most 150 ms, such as a tmux that swallows the queries or a slow ssh link. The interface asks while the server starts, so the wait rarely delays startup. An answer that arrives late still reaches the interface.

Every terminal receives a request for the keyboard protocol's basic disambiguation. A terminal that does not speak the protocol ignores it, as does a tmux without `extended-keys`. Keys then arrive in the legacy encoding.

The interface captures the mouse, so the wheel scrolls the transcript, or the jobs panel when it is open. While you read above the newest line, new output does not move the view. Scroll back to the bottom, and the transcript follows new output again. `--mouse=false` leaves the mouse to the terminal's own text selection. The wheel then scrolls the terminal, not the transcript.

### Title and clipboard through tmux

The interface sets the terminal title to `poo`. The palette's "Copy the last reply" entry puts the newest reply on the system clipboard through OSC 52, the terminal's clipboard sequence.

When `TMUX` is set, both sequences go through tmux passthrough to the terminal outside tmux. tmux drops them quietly unless passthrough is on:

```
set -g allow-passthrough on
```

The interface wraps a sequence once, for the tmux it runs in. In nested tmux, the outer tmux receives a plain sequence. It forwards the clipboard with `set -g set-clipboard on`, and it shows the title with `set -g set-titles on`.

### Check a terminal with `--doctor`

`poo tui --doctor` runs the startup queries and prints what it asked, what answered, and what fell back. It then exits 0 without starting a server. Inside tmux, the output looks like this:

```
terminal: TERM=tmux-256color
tmux: TMUX is set: the title and the clipboard go through tmux passthrough
  tmux drops them unless allow-passthrough is on
mouse: captured; --mouse=false leaves it to the terminal
queries: each waits at most 150ms
  query                asked                  answer  result
  keyboard protocol    "\x1b[?u"              none    fallback: legacy key encoding
  synchronized output  "\x1b[?2026$p"         reset   on: synchronized output
  truecolor            "\x1bP+q524742\x1b\\"  none    fallback: the colors $TERM and $COLORTERM name
  device attributes    "\x1b[c"               1;2;4   the terminal answers queries
```

A `none` answer under a `device attributes` row that answered means the terminal does not support that query. A `device attributes` row with no answer means the terminal stayed silent, and every query fell back at the timeout.
