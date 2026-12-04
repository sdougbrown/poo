---
title: The client intent table and keymap
description: The data contract every Go or non-Go client of poo's wire starts from — the umpire intent table whose rules read the live state's conditions, and the base keymap's scopes and protected intents.
---

# The client intent table and keymap

Every client of poo's wire starts from the same two data files: an **intent table** saying which actions the view surface can take and when each is available, and a **keymap** saying which key raises which action in which focus scope. Both ship as data rather than code — `client/base` embeds them and nothing else — so a client in another language reads the same table and answers it with whatever umpire implementation its language has.

The Go reference lives in the [`client` package](/extending/custom-binary#the-client-package): its `client.Conditions` derives the conditions this page names from the live state, and the terminal user interface (TUI), the view host and any embedder evaluate the table against them.

## The intent table

`intents.umpire.json` is an [umpire](https://github.com/umpire-tools/umpire-go) availability schema. Its fields are the intents — the actions a view surface can take, such as `prompt.submit`, `run.steer`, `model.select`, `reasoning.set`, `job.cancel` — and its rules gate each intent on **conditions**, with a rule's reason written as the answer to "why not": the reason is what a client shows when the intent is unavailable.

The conditions come from the live state a client pulls:

- `prompt_available` — the session's admission is `open`, the same predicate the server applies to `run/prompt`.
- `steer_available` — the run's phase is `active`.
- `run_active` — a run is under way and not settling.
- `call_backgroundable` — a live call row is eligible to become a background job.
- `jobs_running` — a job row still carries the `running` status.
- `reasoning_settable`, `reasoning_cyclable`, `reasoning_levels` — the chat model's catalog entry: a model with a reasoning mode can be set, one with levels or a `toggle` mode can be cycled, and the levels list names the fair levels.

One condition answers to no state: `ask_outstanding`, which gates the **protected intents** (`ask.allow`, `ask.deny`). Approving or denying a permission ask is a decision only the person in front of the terminal makes, so it is reachable from the client's own ask UI and from nothing a plugin or a bound key names. The client adds this condition itself, from the wire ask it holds.

A client ports the table by parsing the JSON and evaluating the rules; a schema its umpire cannot parse fails fast, which is the point — the table is a contract, not a suggestion.

## The keymap

`keymap.json` is an ordered list of bindings. Each binding names a key within a **focus scope** — where the focus is when the key lands, such as the editor, the jobs panel or an overlay — and a list of actions that key tries in order. The first one the state makes available wins.

An action is either an intent from the table, or a `local.*` name for what changes no session state: scrolling, focus, opening the palette or the jobs panel, closing an overlay. Local actions are the client's own; the keymap names them so every client binds the same keys, and the base package holds no behavior behind them.

The protected intents appear only in the `overlay.ask` scope, where the client draws the ask they answer. The Go package's test refuses a keymap that raises one of them anywhere else.

## Versioning

Both files carry a `version`. A client that reads a table with a major version it does not know refuses it rather than guessing; the capability negotiation on the wire says whether a view surface exists at all (see [the wire protocol](/extending/wire-protocol)), and these files say what a client that has one can do with it.
