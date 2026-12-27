# dougpro: the pi dougpro footer (pi/agent/extensions/dougpro.ts) for poo.
#
# Two rows, laid out like pi's:
#   row 1: logo tab, directory, branch, git markers ...... provider, model, thinking
#   row 2: traffic and cache stats, context ............ jobs and avenor bubbles
#
# poo puts only footer.left on the upper row, so row 1 right-aligns the model
# block itself: it measures the row and pads the gap. Inside that block, empty
# segments without a background stop poo's automatic right-pointing
# transitions, so the block can draw its own left-pointing ones, as pi does.
#
# pi shows a session name, an agent profile and the session cost; poo's ui
# carries only the session's name, so this footer draws ui.name and leaves
# the rest out.
#
# Needs a Nerd Font. Reads the avenor-status view feed when one is installed.

ARROW_R = ""
ARROW_L = ""

# nf-md-emoticon_poop. Alternatives: nf-fa-poo "", nf-fa-poo_storm
# "", nf-md-emoticon_poop_outline "\U000f0c75".
LOGO_GLYPH = "\U000f01f7"

LOGO = [196, 202, 208, 214, 220, 226, 190, 154, 118, 82, 46, 47, 48, 49, 50,
        51, 45, 39, 33, 27, 21, 57, 93, 129, 165, 201, 200, 199, 198, 197]

plugin(name = "dougpro", state = {"phase": 0})

theme(muted = 250, accent = 75, ok = 71, warn = 220, alert = 167,
      markdown_link = 75,
      dougpro_cwd = 71,
      dougpro_name = 129,
      dougpro_branch = 220,
      dougpro_changes = 208,
      dougpro_provider = 33,
      dougpro_model = 75,
      dougpro_thinking_minimal = 75,
      dougpro_thinking_low = 33,
      dougpro_thinking_medium = 28,
      dougpro_thinking_high = 220,
      dougpro_thinking_xhigh = 208,
      dougpro_thinking_max = 167,
      dougpro_context = 33,
      dougpro_context_fg = 255,
      dougpro_context_warn = 220,
      dougpro_context_alert = 160,
      dougpro_unread = 75,
      dougpro_unavailable = 167,
      dougpro_blocked = 220,
      dougpro_running = 71,
      dougpro_errors = 160)

def spin(self, ui):
    self.phase = (self.phase + 1) % len(LOGO)

# An idle footer draws the logo in the raised color whatever the phase.
every("120ms", spin, when = "run_active")

# A part is a plain dict until the row is measured, then becomes a seg.
def part(text, fg = None, bg = None, bold = False, priority = 0, drop_below = 0):
    return {"text": text, "fg": fg, "bg": bg, "bold": bold,
            "priority": priority, "drop_below": drop_below}

# An empty part with no background: poo draws no transition on either side.
def stop():
    return part("")

# pi's leftTransition: a left-pointing chevron in the next color, on the
# previous one, fenced so poo adds no transition of its own.
def join_left(prev, nxt):
    return [stop(), part(ARROW_L, fg = nxt, bg = prev), stop()]

def cols(text):
    # Find the smallest cell width that fits, using the renderer's truncation rules.
    lo, hi = 0, len(text)
    for _ in range(hi):
        if lo == hi:
            break
        mid = (lo + hi) // 2
        if trunc(text, mid) == text:
            hi = mid
        else:
            lo = mid + 1
    return lo

# The width poo draws: each part's text, plus one column for each automatic
# transition (two neighbours that both have a background) and the closing
# arrow a powerline line ends on when its last part has one.
def measure(parts):
    total = 0
    for i, p in enumerate(parts):
        total += cols(p["text"])
        if p["bg"] == None:
            continue
        if i + 1 < len(parts):
            if parts[i + 1]["bg"] != None:
                total += 1
        else:
            total += 1
    return total

def segs(parts):
    out = []
    for p in parts:
        kw = {}
        if p["fg"] != None: kw["fg"] = p["fg"]
        if p["bg"] != None: kw["bg"] = p["bg"]
        out.append(seg(p["text"], bold = p["bold"], priority = p["priority"],
                       drop_below = p["drop_below"], **kw))
    return out

# ── Row 1 ────────────────────────────────────────────────────────────────

def markers(git):
    m = ""
    if git.untracked: m += ""
    if git.staged: m += ""
    if git.unstaged: m += ""
    if git.ahead: m += "\U000f0738"
    if git.behind: m += "\U000f072f"
    return m

def location(self, ui, detail):
    logo = LOGO[self.phase] if ui.run.active else "raised"
    parts = [part(" " + LOGO_GLYPH + " ", fg = logo, bg = "lifted", bold = True),
             part("  ../" + ui.cwd.base + " ", fg = "ink", bg = "dougpro_cwd")]
    last = "dougpro_cwd"
    if ui.name and detail > 0:
        parts.append(part(" " + ui.name + " ", fg = "ink", bg = "dougpro_name"))
        last = "dougpro_name"
    if ui.git and ui.git.branch and detail > 0:
        parts.append(part("  " + trunc(ui.git.branch, 24) + " ", fg = "ink", bg = "dougpro_branch"))
        last = "dougpro_branch"
        m = markers(ui.git)
        if m and detail > 1:
            parts.append(part(" " + m + " ", fg = "ink", bg = "dougpro_changes"))
            last = "dougpro_changes"
    # The closing arrow, drawn by hand: the padding after it has no
    # background, so poo would not close the run of blocks itself.
    parts.append(part(ARROW_R, fg = last))
    return parts

THINKING = {"minimal": "dougpro_thinking_minimal", "low": "dougpro_thinking_low", "medium": "dougpro_thinking_medium",
            "high": "dougpro_thinking_high", "xhigh": "dougpro_thinking_xhigh", "max": "dougpro_thinking_max"}

def model(ui):
    chat = ui.model.chat
    icon = "\U000f015f" if "/" in chat else "\U000f061a"
    name = trunc(chat.split("/")[-1] if chat else "no-model", 32)
    # An empty level is "default": poo sends no reasoning field, and the
    # server's own default applies. "off" is the level that asks for quiet,
    # so the two never share a label.
    thinking = ui.model.reasoning or "default"
    tbg = THINKING.get(thinking, "raised")
    parts = [part(ARROW_L, fg = "dougpro_provider"),
             part(" " + icon + "  ", fg = "ink", bg = "dougpro_provider", bold = True)]
    parts.extend(join_left("dougpro_provider", "dougpro_model"))
    parts.append(part(" " + name + " ", fg = "ink", bg = "dougpro_model", bold = True))
    parts.extend(join_left("dougpro_model", tbg))
    parts.append(part(" " + thinking + " ", fg = "ink", bg = tbg, bold = True))
    # Ends flush: no closing arrow on the right edge.
    parts.append(stop())
    return parts

def top_row(self, ui):
    right = model(ui)
    rw = measure(right)
    # Shed the markers, then the branch, before the model gives way.
    for detail in [2, 1, 0]:
        left = location(self, ui, detail)
        lw = measure(left)
        if lw + 2 + rw <= ui.width:
            return line(segs(left + [part(" " * (ui.width - lw - rw))] + right), style = "powerline")
    return line(segs(right), style = "powerline")

# ── Row 2 ────────────────────────────────────────────────────────────────

def notch():
    # pi's tmux divider: out to the surface color and back, two chevrons.
    return part("", bg = "surface")

def bottom_row(ui):
    u = ui.usage
    parts = []
    traffic = []
    if u.input: traffic.append("↑" + tokens(u.input))
    if u.output: traffic.append("↓" + tokens(u.output))
    if traffic:
        parts.append(part(" " + " ".join(traffic) + " ", fg = "muted", bg = "raised"))
    if u.cache_read:
        cache = "\U000f00e8" + tokens(u.cache_read) + " \U000f04c5" + pct(u.cache_hit_rate, 1)
        if parts:
            parts.append(part("", bg = "surface", drop_below = 55))
        parts.append(part(" " + cache + " ", fg = "muted", bg = "raised", drop_below = 55))
    limit = ui.context.limit or ui.model.context_limit
    if ui.context.input_tokens == None:
        shown, p = "?/" + tokens(limit), None
    else:
        p = ui.context.percent
        shown = pct(p / 100, 1) + "/" + tokens(limit)
    cbg = "dougpro_context"
    if p != None and p > 90:
        cbg = "dougpro_context_alert"
    elif p != None and p > 70:
        cbg = "dougpro_context_warn"
    if parts:
        parts.append(notch())
    parts.append(part(" \U000f0877 " + shown + " \U000f0453 ", fg = "dougpro_context_fg" if cbg == "dougpro_context" else "ink",
                      bg = cbg, priority = 9))
    return line(segs(parts), style = "powerline")

def child_rows(self, ui):
    feed = ui.feeds.get("avenor-status")
    data = feed.value if feed and type(feed.value) == "dict" else {}
    children = data.get("children", [])
    width = max(1, ui.width - 1)
    if not children:
        message = "No active children"
        if not feed or feed.status != "running":
            message = "Feed " + (feed.status if feed else "not installed")
        elif not data:
            message = "Waiting for status"
        elif data.get("nested_total") or data.get("truncated") or any(data.get("runs", {}).values()):
            message = "Counts only — child details unavailable"
        return [line([seg(trunc(message, width), fg = "accent")])]
    rows = []
    if feed.status != "running":
        rows.append(line([seg("Stale · feed " + feed.status, fg = "warn")]))
    for c in children[:12]:
        pending = c.get("pending_permission")
        status = "Permission pending" if pending else c.get("status")
        title = " · ".join([x for x in [status, c.get("phase"), c.get("label")] if x])
        detail = " · ".join([x for x in ["/child " + c["runtime_id"], c.get("agent"), c.get("backend"), c.get("model")] if x])
        rows.append(line([seg(trunc(title, min(width, 100)), fg = "warn" if pending else "accent", bold = True)]))
        rows.append(line([seg(trunc(detail, min(width, 100)))]))
    if len(children) > 12 or data.get("truncated"):
        rows.append(line([seg("More children not shown", fg = "muted")]))
    return rows

panel("children", child_rows, title = "Avenor children")
bind("global", "alt+a", ["plugin.dougpro.children"])

def left(self, ui):
    return [top_row(self, ui), bottom_row(ui)]

# ── Right: the bubble stack ──────────────────────────────────────────────

def feed_active(status):
    # The statuses a feed row is alive in: an attempt runs, waits to restart,
    # or its filter holds it suspended. A stopped or faulted row is not.
    return status == "running" or status == "restarting" or status == "suspended"

def bubbles(ui):
    out = []
    running = 0
    for id in ui.jobs:
        if ui.jobs[id].status == "running":
            running += 1
    if running:
        out.append(part("  " + str(running) + " ", fg = "muted", bg = "raised"))
    feeds = 0
    for name in ui.feeds:
        if feed_active(ui.feeds[name].status):
            feeds += 1
    if feeds:
        out.append(part(" \U0000EB47 " + str(feeds) + " ", fg = "muted", bg = "raised"))
    av = ui.feeds.get("avenor-status")
    data = av.value if av else None
    if type(data) == "dict":
        runs = data.get("runs", {})
        if data.get("unread", 0):
            out.append(part("  " + str(data["unread"]) + " ", fg = "ink", bg = "dougpro_unread", bold = True))
        count = data.get("nested_total", 0) or (runs.get("running", 0) + runs.get("blocked", 0) + runs.get("unavailable", 0))
        if count:
            if runs.get("unavailable", 0):
                icon, color = "\U000f169d", "dougpro_unavailable"
            elif runs.get("blocked", 0):
                icon, color = "\U000f0b58", "dougpro_blocked"
            else:
                icon, color = "\U000f06a9", "dougpro_running"
            out.append(part(" " + icon + " " + str(count) + " ", fg = "ink", bg = color, bold = True))
        if data.get("errors", 0):
            out.append(part("  " + str(data["errors"]) + " ", fg = "ink", bg = "dougpro_errors", bold = True))
    return out

def right(self, ui):
    # A right-aligned powerline line opens on a left-pointing arrow and joins
    # its blocks the same way: pi's bubble stack.
    return line(segs(bubbles(ui)), style = "powerline", align = "right")

slot("footer.left", left)
slot("footer.right", right)
