# dougpro: a powerline footer after the dougpro pi theme.
#
# Install it by copying this file into poo's ui directory
# (~/.config/poo/ui/ on Linux). It reads the avenor-status view feed when
# that feed is installed (_examples/feeds/avenor-status.json) and renders
# without it otherwise.

LOGO = [196, 202, 208, 214, 220, 226, 190, 154, 118, 82, 46, 47, 48, 49, 50,
        51, 45, 39, 33, 27, 21, 57, 93, 129, 165, 201, 200, 199, 198, 197]

plugin(name = "dougpro", state = {"phase": 0})
theme(ink = 235, green = 71, gold = 220, orange = 208,
      lifted = 246, raised = 238, muted = 250, alert = 160)

def spin(self, ui):
    self.phase = (self.phase + 1) % len(LOGO)

# The spinner steps only while a run is active. An idle footer draws the
# logo in the raised color whatever the phase, so the phase needs no reset.
every("120ms", spin, when = "run_active")

def markers(git):
    # dougpro uses Nerd Font glyphs; ASCII stands in, so any font draws them.
    m = ""
    if git.untracked: m += "?"
    if git.staged: m += "+"
    if git.unstaged: m += "!"
    if git.ahead: m += "↑"
    if git.behind: m += "↓"
    return m

def left(self, ui):
    logo = LOGO[self.phase] if ui.run.active else "raised"
    segs = [seg(" p ", fg = logo, bg = "lifted", bold = True),
            seg(" " + ui.cwd.base + " ", fg = "ink", bg = "green")]
    # ui.git is None outside a repository.
    if ui.git:
        if ui.git.branch:
            segs.append(seg(" " + trunc(ui.git.branch, 24) + " ", fg = "ink", bg = "gold"))
        m = markers(ui.git)
        if m:
            segs.append(seg(" " + m + " ", fg = "ink", bg = "orange"))
    return line(segs, style = "powerline")

def avenor(ui):
    # The feed's value is avenor's JSON, or None before its first line.
    av = ui.feeds.get("avenor-status")
    data = av.value if av else None
    if type(data) != "dict":
        return []
    segs = []
    running = data.get("runs", {}).get("running", 0)
    if running:
        segs.append(seg(" runs " + str(running) + " ", fg = "ink", bg = "green"))
    if data.get("errors"):
        segs.append(seg(" ! " + str(data["errors"]) + " ", fg = "ink", bg = "alert"))
    return segs

def right(self, ui):
    u = ui.usage
    segs = []
    if ui.jobs:
        segs.append(seg(" bg " + str(len(ui.jobs)) + " ", fg = "muted", bg = "raised"))
    segs.extend(avenor(ui))
    segs.append(seg(" ↑" + tokens(u.input) + " ↓" + tokens(u.output) + " ", fg = "muted", bg = "raised"))
    # The cache segment goes first: the client drops it from a slot
    # narrower than 55 columns.
    if u.cache_read:
        segs.append(seg(" cache " + tokens(u.cache_read) + " " + pct(u.cache_hit_rate, 1) + " ",
                        fg = "muted", bg = "raised", drop_below = 55, priority = 1))
    if ui.context.limit:
        # context.percent runs 0 to 100; pct takes a share from 0 to 1.
        segs.append(seg(" " + pct(ui.context.percent / 100, 0) + " ", fg = "ink", bg = "green"))
    return line(segs, style = "powerline", align = "right")

slot("footer.left", left)
slot("footer.right", right)
