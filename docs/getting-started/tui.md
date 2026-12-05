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

From the top: the host's `header` slot, the transcript, the host's `widgets.above_editor` slot, the editor, and the footer. The footer draws two slots side by side. The jobs panel draws over the transcript, and the ask, palette and form overlays draw over its bottom rows.

The transcript is the client's own. It streams the run's assistant text as it arrives, and draws each tool call with its result below it. A resumed session's history is paged in before the editor takes a line. The conversation you left sits above the prompt you are about to write.

## Keys

| Key | Behavior |
|---|---|
| `Enter` | Submit the draft. An idle session takes it as a prompt, and a run under way takes it as a steer. |
| `Esc` | Close the open form, palette or jobs panel. Cancel the run when one is active and none of them is open. |
| `Ctrl-P` | Open the command palette. |
| `Ctrl-J` | Open the jobs panel. |
| `y` / `n` | Allow or deny the permission ask the ask overlay shows. `Esc` denies it too. |
| `j` / `k` | Move the jobs panel's selection when it is open. |
| `x` | Cancel the selected job in the jobs panel. |
| `↑` / `↓`, `←` / `→` | Move through the palette's entries, or through a form's fields and a field's options. |
| `Ctrl-C` | Clear a non-empty draft, and quit when the draft is empty. |
| `PgUp` / `PgDn`, `↑` / `↓` | Scroll the transcript while the jobs panel is open; the editor keeps them for its own editing until a transcript focus exists. |

The keymap is data (`client/base`). A host may send its own with a view, and the client resolves the host's when it does.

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

`Ctrl-P` opens the command palette. It lists the host's entries and the client's own, such as the jobs panel. Typing filters by title, and `Enter` runs the selected entry. An entry the session cannot run now is greyed with its reason and sends nothing.

A palette entry that opens a form, such as "Switch the model or reasoning", draws the form the host sends. The arrows change a select field, and the client judges each edit with the form's own rules. When the drafted model changes, the reasoning levels offered follow it without a request to the server. A model with no reasoning control hides the reasoning field. `Enter` submits the form, and the host judges it again before it routes the change. When the host refuses, the form stays open with the host's reason.

## Jobs and feeds

The jobs panel lists one row per job, with its tool, status and age. It also lists one row per feed, with the feed's target and status. `x` on a job's row sends `job.cancel` for that job. A job whose row has ended cannot be cancelled.

The footer's chip carries the running job count. It turns to the alert tone when a feed is restarting or faulted.

## Resuming

`-c` opens the most recent session in the working directory, and `--resume <id>` opens the one an id names. Both work as they do for the REPL. The interface loads the session and pages its history below the sequence the load stopped at. The next prompt goes to the same session.

## Terminal

The interface uses the terminal's alternate screen and restores it on exit. The 256-color palette is the floor: the base theme names a color index for every token, and the client paints the index.

Every string the interface draws from outside is stripped of escape sequences and control characters before it is styled. That covers assistant text, tool names and results, job names, and feed values. A tool's output can neither paint over the interface nor reach the terminal's own controls.
