---
title: UI Plugins
description: Customize the TUI's chrome with Starlark files that render slots, publish values, and declare intents.
---

# UI Plugins

The view host renders built-in chrome: a footer with the model, tokens, context, repository and job state. UI plugins let you change that chrome without changing poo. You write Starlark files in the `ui` directory of poo's user config, and the view host loads them when `poo serve` starts.

## Where plugins live

The view host reads `*.star` files from the `ui` directory of poo's user config directory, in file-name order. On Linux that is `$XDG_CONFIG_HOME/poo/ui/`, falling back to `~/.config/poo/ui/`; on macOS it is `~/Library/Application Support/poo/ui/`, with `~/.config/poo/ui/` standing in when poo lives there. At startup, the host reports files that fail to load and runs the remaining plugins.

### Reload UI plugins

After editing a `*.star` file, type `/reload` in the TUI. The host rereads the UI directory for the current session without interrupting the conversation or an active run. It replaces the theme, commands, and key bindings and resets plugin state, published values, and timers. Other sessions keep their plugins.

If a file fails to load or the first render fails, the TUI reports the error and keeps the previous plugins. Fix the file and run `/reload` again. This command does not reload registry entries, feeds, or settings.

```text
~/.config/poo/ui/
  10-status.star
  20-reader.star
```

## Builtins

A plugin file declares its identity and what it contributes:

| Builtin | What it does |
|---|---|
| `plugin(name, state)` | Names the plugin and declares the state keys its handlers may write. |
| `panel(id, render, title)` | Opens a [live panel](#named-panels) from the palette or a key binding. |
| `slot(name, render)` | Renders one of the built-in chrome slots. The plugin's output replaces the built-in slot's. |
| `every(interval, call, when)` | Runs a handler on an interval of at least 50 ms, only while a view is open and the condition `when` names holds. |
| `publish(key, value)` | Shares a value other plugins read as `ui.pub["<plugin>.<key>"]`. |
| `intent(id, call, title, args)` | Declares an intent a client reaches as `plugin.<name>.<id>`, with strict typed arguments. |
| `bind(scope, key, ids)` | Binds a key to intents. The scope may be any scope the base keymap binds; `overlay.ask` is refused. |
| `command(title, intent, args)` | Adds a palette entry that runs an intent. |
| `slash(name, command, arg, fixed, before, help, commands, render, display)` | Runs registered CLI commands and optionally renders their results. |
| `rename(name)` | Names the session. It runs in an intent or timer handler, never in a render. |
| `theme(**tokens)` | Sets theme tokens by name. |
| `tool_display(name, fields, marker)` | Declares how clients present a tool's input fields, without exposing arguments to the plugin. |

Segment and measure builtins build render output: `seg`, `line`, `trunc`, `tokens`, and `pct`. The Starlark `json` module is available.

A `line` with `style = "powerline"` joins its segments with arrows that point away from the edge it is aligned to. A left-aligned line ends on a right-pointing arrow. A right-aligned line starts on a left-pointing arrow and ends flush against the right edge.

`intent`, `bind`, and `command` accept only intent ids the base table or a plugin declares, and never a protected intent. A violation fails the plugin's load.

## Slash commands

`slash` declares a command a person types, beside poo's own:

```python
plugin(name = "rename")
slash("/rename", "avenor_peers", arg = "name", fixed = {"action": "rename"},
      help = "Rename this session for Avenor peers")
```

The first argument is the slash name. The second is a registered command's name from the [CLI registry](/capabilities/cli-registry), never an executable or a shell line. `arg` names the one registry argument the text after the command binds to. `fixed` are registry arguments the plugin supplies itself. The example runs `avenor_peers` with `{"action": "rename", "name": <what you typed>}`.

`before` is an optional plugin function that runs first, on the session's own view, with `self`, `ui` and the typed text. In the example above, `before = set_name` runs `set_name(self, ui, name)`. It is where a plugin records the invocation, or names the session it is about. A handler that fails stops the command.

The registry's schema validates the merged arguments before any process exists. A name the entry does not take is refused with the registry's own message. The command runs where the session's tools run: the session's working directory, executor, and environment bindings, `session:id` included. It runs off the view's owner, and the TUI shows what it wrote. A slash command is the person's own action, so it raises no permission ask: the operator who invokes it is the authorization.

The command is an explicit operator action. A render, a timer, or a model call cannot reach it. Only a person's action sends the intent: the slash command, or a palette entry that names the same intent. The plugin cannot name an executable.

### Render command results

Use `render` to combine independent registry results into one multiline notice. The commands run concurrently only when you invoke the slash command.

```python
def summary(self, ui, results):
    return "\n".join([name + ": " + (str(r.value) if r.ok else "unavailable")
                      for name, r in results.items()])

slash("/usage", commands = ["agy_usage", "codex_usage"], render = summary)
```

Register each command separately. One invocation authorizes all entries, so choose commands whose results you trust the plugin to read. Set `output.mode: json` on each entry. The renderer never receives exit envelopes.

Pass one `command` or a list of one to eight distinct `commands`. The list requires `render`. Rendered commands take no `arg`, `fixed`, or `before`.

The read-only renderer receives results in declaration order after all calls finish. A refusal, failed exit, missing or null JSON value, or result beyond the registry observation limit (30,000 characters by default) gives `ok = False` and `value = None`. Other results remain available. By default, return up to 64 KiB of plain text for the transcript. For a snapshot, set `display = "panel"` and return [styled lines](#named-panels). Closing the view cancels outstanding calls.

The [usage example](https://github.com/sdougbrown/poo/tree/main/_examples/ui) shows remaining quotas and relative reset times. Copy `usage.star` into `~/.config/poo/ui/` and add the path to `usage.json` to `cli_registry.paths`. Remove unwanted providers from both the `commands` list and the registry file.

- **Codex:** Sign in with ChatGPT in the Codex CLI. Copy `codex_usage.py` into `~/.config/poo/`. The helper uses Python 3 and `codex app-server` on macOS or Linux.
- **Antigravity:** Install `jq` and sign in with `agy`. Its Claude and GPT groups use Antigravity quotas, not separate subscriptions.
- **Claude Code:** Install `jq` and copy `claude-usage.sh` into `~/.config/poo/`. In your Bash status line, pass the original JSON to `bash ~/.config/poo/claude-usage.sh <<< "$input"` after reading it into `input`. The helper saves only quota windows and their observation time in `~/.cache/poo/claude-usage.json`. Only Claude Code activity refreshes this snapshot.

Restart poo and type `/usage`.

## Naming the session

`rename(name)` asks the host to name the session, and the host applies it after the handler returns, off the view's owner goroutine. The name is recorded in the session log, so the listing, the wire and every attached client see it. It is bounded at 120 characters, holds no control character, and an empty name clears it. A rename is allowed while a run is active. The names a handler asks for are applied in order, and a name the session refuses faults the plugin with the reason in its diagnostics. In a slash command's `before` handler, the name lands only when the registered command runs.

The heuristic is the plugin's. This timer names the session once, from the branch or the working directory. Its own state stops it from overwriting a later rename by the person:

```python
plugin(name = "autoname", state = {"named": False})

def auto(self, ui):
    if self.named or ui.run.active:
        return
    name = ui.cwd.base
    if ui.git and ui.git.branch:
        name = ui.git.branch
    rename(name)
    self.named = True

every("2s", auto)
```

## Tool displays

`tool_display` customizes tool cards in the TUI, not REPL output. It declares presentation at load time, after `plugin(...)`, naming a tool exactly:

```python
plugin(name = "tool_cards")
theme(tool_marker = "› ", tool_header_bg = 237, tool_input_bg = 235,
      tool_output_bg = 234, tool_error_bg = "#3c2828")
tool_display("avenor_spawn",
    fields = [
        {"name": "agent", "role": "summary"},
        {"name": "model", "label": "Model", "role": "label"},
        {"name": "prompt", "label": "Brief", "role": "prompt"},
    ],
    marker = "→ ")
```

`fields` is an ordered list of dictionaries. Each requires a nonempty `name` and a `role`; `label` is optional. The roles are:

| Role | Presentation |
|---|---|
| `summary` | Compact text in the tool header. |
| `label` | A labeled value in expanded details. |
| `code` | Source code in expanded details. |
| `prompt` | Multiline prompt text in expanded details. |

`tool_marker` sets the prefix for all tool names. It defaults to `• `, including the space. Set it to `""` to hide the prefix. A nonempty `marker` in `tool_display` takes precedence.

Backgrounds are optional. `tool_header_bg` colors the header, even when collapsed. `tool_input_bg` and `tool_output_bg` cover expanded arguments and results, including labels, indentation and wrapped lines. Failed results use `tool_error_bg` if set, otherwise `tool_output_bg`.

Use `theme(...)` to color the header with `tool_name`, `tool_summary`, `tool_success`, and `tool_error`. Details use `tool_label`, `tool_prompt`, `tool_added`, and `tool_removed`. `tool_code` colors source when syntax highlighting is unavailable.

Feed wakes use `transcript_feed`, `transcript_feed_summary`, `transcript_feed_label`, and `transcript_feed_body`. Override them to restyle feed wakes apart from tool calls and user messages. `theme(feed_marker = "→ ")` sets the feed wake prefix. It defaults to `⇢ `, including the space. Set it to `""` to hide the prefix.

Field names must be unique within a declaration. Unknown roles, unknown dictionary keys, and non-string values fail the plugin's load.

The last declaration for a tool wins, in file-name order. A failed file contributes nothing. Undeclared tools keep the client's built-in presentation.

The host sends declarations through `theme.tool_displays` in the view protocol. The empty key holds the default marker. Clients interpret them locally; plugins receive no tool arguments, source code, prompts, or results. A render, timer, or intent handler cannot call `tool_display`.

## Slots

A slot is a named region of the chrome. The built-in slots are `footer.left` and `footer.right`. The [TUI](/getting-started/tui#layout) draws the last line of `footer.left` beside the first line of `footer.right`. A line before the last in `footer.left` takes the row above, and the built-in chrome puts the folder and branch there. A plugin that renders a slot replaces the built-in chrome for it. This holds when the plugin faulted too: the slot renders empty, so the break is visible instead of hidden by a fallback.

A client also draws its own welcome in the `header` position while the conversation has not begun. A plugin that renders `header` replaces it: the slot is yours to fill. The client's welcome yields to whatever you render there, or leaves the position empty when your render returns none. The built-in chrome itself renders no `header`.

### Named panels

Copy `avenor.star` into the UI directory to use **Alt+A** with any theme. The panel reads the `avenor-status` feed. Register `avenor_status` in the CLI registry to inspect a child with `/child <runtime-id>`.

Use `panel` for a live view or `slash` for a snapshot. Both open over the transcript without adding a message. Arrow keys and Page Up or Page Down scroll. **Esc** returns to your draft or jobs. Permission prompts take priority.

```python
plugin(name = "runs")

def children(self, ui):
    feed = ui.feeds.get("avenor-status")
    data = feed.value if feed and feed.value else {}
    return [line([seg(c["label"], bold = True), seg(" · " + c["status"])])
            for c in data.get("children", [])[:20]]

panel("children", children, title = "Avenor children")
bind("global", "alt+a", ["plugin.runs.children"])
```

Press **Alt+A** or choose **Avenor children** in the palette. Each panel declares a plugin intent and a live slot with the same qualified name. The host renders it even when closed, like other slots. The intent metadata marks a panel, so a key or palette entry opens it even when this frame's slot is absent. Only the invoking client opens it. Different plugins can reuse the same local ID.

For a snapshot, use `slash("/usage", commands = ["agy_usage"], render = render, display = "panel")`. The renderer receives `results` as usual. Its lines stay fixed until you run the command again. The heading uses the command’s help text or slash name.

Both renderers return a `line`, a list of lines, or `None`. Keep each encoded slot or snapshot response within 16 KiB. Opening a panel replaces the current one.

### Plugin panel

Use `slot("panel", render)` for a read-only list that needs more space than the footer.

Press **Ctrl+P** and choose **Show plugin panel**. The panel covers the bottom of the transcript. Scroll with the arrow keys or Page Up and Page Down. Press **Esc** to return to the draft or jobs. Permission prompts take priority.

Each client controls its own scroll position and visibility. The host renders the slot even when the panel is closed. Only one plugin can own it.

This example shows up to ten children from the Avenor status feed. It bounds each row to stay within the host’s 16 KiB slot limit.

```python
plugin(name = "children")

def children(self, ui):
    feed = ui.feeds.get("avenor-status")
    if not feed or feed.status != "running" or not feed.value:
        return [line([seg("Waiting for Avenor status")])]
    rows = []
    runs = feed.value.get("children", [])
    for child in runs[:10]:
        state = "Permission pending" if child["pending_permission"] else child["status"]
        title = child["label"] + " · " + state + " · " + child["phase"]
        detail = " · ".join([child[k] for k in ["runtime_id", "agent", "backend", "model"]])
        rows.append(line([seg(title[:100], bold = True)]))
        rows.append(line([seg("  " + detail[:100])]))
    if len(runs) > 10:
        rows.append(line([seg(str(len(runs) - 10) + " more children")]))
    if feed.value.get("truncated"):
        rows.append(line([seg("Avenor omitted some children")]))
    return rows or [line([seg("No child details in this feed")])]

slot("panel", children)
```

## What a plugin reads

Every render, timer and intent call receives `self` — the plugin's own state, writable only in timer and intent handlers — and `ui`, the read-only view of the session:

- `ui.cwd`, `ui.git`, `ui.run`, `ui.jobs`, `ui.results`, and `ui.asks`. `ui.git` is `None` outside a repository.
- `ui.focus`, the repository the session's writes land in, or `None` when it works where it was opened. A focus reads `root`, `base`, and `linked`, which says the root is a linked worktree. It is `None` more often than `ui.git` is: the focus follows writes, and a session that does all its work through `bash` never sets one. See [the footer](/getting-started/tui#the-footer).
- `ui.siblings`, a row per other session the connection serves, keyed by session id. Each row reads `id`, `dir`, `dir_base`, `focus` (a record like `ui.focus`, or `None`), `branch`, `run` (`active` and `phase`), `admission`, and `model`. The session's own row is not in it.
- `ui.feeds`, the feed instances by name (a row appears for every feed, and the [view feeds](/capabilities/feeds-and-daemon#state-feeds-for-the-view-kind-state-target-view) are the ones with values). Each row reads `value`, `status`, `last_error`, and `value_rev`; `value` is `None` until a feed publishes, and stays `None` for a feed that produces messages for the model.
- `ui.model` and `ui.context` (including `percent`), `ui.usage`, `ui.rev`, `ui.admission`, `ui.width`, and `ui.height`.
- `ui.name`, the session's name, empty while it has none. A rename the session took reaches the next render.
- `ui.pub`, the values plugins have published.

The `ui` is the contract's boundary: rows that could carry a tool's arguments — an ask's summary, a result's payload — never cross it.

A sibling's row is built from that session's state by the host that owns it. The row carries what chrome needs: the repository, the branch, and the shape of the run. It carries no conversation, no tool arguments, and no asks.

An open view redraws a sibling's row when any field of that row changes, even with no view of its own open.

A session renders alone unless its host serves more than one session. The fullscreen interface starts a server per session, so `ui.siblings` is empty there. It fills in when several sessions share one `poo serve`.

## Timers and faults

`every` schedules a handler on the projection's owner goroutine; no two plugin calls ever run concurrently. A call that exceeds its step or wall-clock limit, or that raises, faults the plugin for the session. A faulted plugin's slots render empty, its timers stop, and its intents turn unavailable with the reason; a diagnostic names the file and line. Other plugins keep running.

A plugin holds at most 1024 published keys; one more faults it. Segment text passes through the same sanitizer the fullscreen client applies to everything it renders. A plugin cannot emit terminal escape sequences it did not mean to.

## Example

```python
plugin(name = "status", state = {"phase": 0})

def spin(self, ui):
    self.phase = self.phase + 1

every("100ms", spin, when = "run_active")

def left(self, ui):
    return [line([seg(" " + ui.cwd.base + " "), seg(" phase " + str(self.phase) + " ")])]

slot("footer.left", left)
```

The state, published values, and timer schedule are per session: two sessions served by one host render the same plugins independently.

## A complete footer: dougpro

[`_examples/ui/dougpro.star`](https://github.com/sdougbrown/poo/blob/main/_examples/ui/dougpro.star) is a full powerline footer, after the dougpro theme for pi. Copy it into the `ui` directory and use a Nerd Font. The top row pairs the repository with the model and reasoning level. The bottom row shows usage, context, jobs and feeds.

- **Theme tokens:** `theme(...)` overrides [base colors and roles](/configuration/settings-discovery#tui-theme-discovery) and adds plugin roles. Change `dougpro_cwd` without changing `dougpro_running`.
- **A run spinner:** an `every("120ms", ..., when = "run_active")` timer steps the logo through a color list. An idle footer draws the logo in the `raised` token, so the timer needs no reset when the run ends.
- **Repository markers:** `footer.left` shows the directory, the branch, and markers for untracked, staged, unstaged, ahead, and behind. It skips them outside a repository.
- **The session's name:** `footer.left` draws `ui.name` between the directory and the branch, from the `dougpro_name` token. A session with no name draws nothing there.
- **Narrow widths:** the top row drops markers, branch and directory in order. The client hides the cache segment below 55 columns.
- **A view feed:** `footer.right` reads `ui.feeds.get("avenor-status")` and shows unread messages, nested runs and errors. With no feed installed, or no value yet, the segments are left out. The feed's manifest is [`_examples/feeds/avenor-status.json`](https://github.com/sdougbrown/poo/blob/main/_examples/feeds/avenor-status.json); see [view feeds](/capabilities/feeds-and-daemon#state-feeds-for-the-view-kind-state-target-view).
