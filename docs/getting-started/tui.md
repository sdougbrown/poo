---
title: Fullscreen TUI
description: Using poo tui — the fullscreen transcript, editor, jobs panel, and host chrome.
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

From the top: the host's `header` slot, the transcript, the host's `widgets.above_editor` slot, the editor, and the footer. The footer draws two slots side by side, and the jobs panel draws over the transcript.

The transcript is the client's own. It streams the run's assistant text as it arrives, and draws each tool call with its result below it. A resumed session's history is paged in before the editor takes a line. The conversation you left sits above the prompt you are about to write.

## Keys

| Key | Behavior |
|---|---|
| `Enter` | Submit the draft. An idle session takes it as a prompt, and a run under way takes it as a steer. |
| `Esc` | Cancel the run when one is active. Otherwise close the jobs panel when it is open. |
| `Ctrl-J` | Open the jobs panel. |
| `j` / `k` | Move the jobs panel's selection when it is open. |
| `x` | Cancel the selected job in the jobs panel. |
| `Ctrl-C` | Clear a non-empty draft, and quit when the draft is empty. |
| `PgUp` / `PgDn`, `↑` / `↓` | Scroll the transcript while the jobs panel is open; the editor keeps them for its own editing until a transcript focus exists. |

The keymap is data (`client/base`). A host may send its own with a view, and the client resolves the host's when it does.

## Two modes

The interface asks the server for the view surface on the handshake. The server's answer decides the mode.

- **Host mode.** A server that links a view host announces the `view` capability. The interface opens a view, draws the host's chrome, and resolves keys against the host's keymap. Each available action goes to the host as `view/intent`, and the host routes it.
- **Base-intents mode.** A server with no view host announces no `view`. The interface draws its own footer: the chat model, its reasoning level, tokens spent, context fill, and the job and feed chip. It evaluates the base intent table against the live state it pulls. An intent routes to the wire method it names: `prompt.submit` is `run/prompt`, `run.steer` is `run/message` with mode `steer`, and `job.cancel` is `job/cancel`.

Base-intents mode is the normal mode against a hostless server, not a fallback. Every action a host would route has a wire method behind it, and the same keys do the same thing in both modes.

Either mode requires the server's `live_state` contract. A server built before it is refused with a message asking you to upgrade poo. Without live state the client has nothing to render the jobs, feeds and availability from.

## Jobs and feeds

The jobs panel lists one row per job, with its tool, status and age. It also lists one row per feed, with the feed's target and status. `x` on a job's row sends `job.cancel` for that job. A job whose row has ended cannot be cancelled.

The footer's chip carries the running job count. It turns to the alert tone when a feed is restarting or faulted.

## Resuming

`-c` opens the most recent session in the working directory, and `--resume <id>` opens the one an id names. Both work as they do for the REPL. The interface loads the session and pages its history below the sequence the load stopped at. The next prompt goes to the same session.

## Terminal

The interface uses the terminal's alternate screen and restores it on exit. The 256-color palette is the floor: the base theme names a color index for every token, and the client paints the index.

Every string the interface draws from outside is stripped of escape sequences and control characters before it is styled. That covers assistant text, tool names and results, job names, and feed values. A tool's output can neither paint over the interface nor reach the terminal's own controls.
