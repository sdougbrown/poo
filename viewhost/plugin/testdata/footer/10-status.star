# The status plugin: a footer that reads the session, a spinner that runs
# while the run does, and an intent that counts clicks.
plugin(name = "status", state = {"phase": 0, "clicks": 0})
theme(ink = 235, accent = "#5fafff")

def spin(self, ui):
    self.phase = self.phase + 1
    publish("phase", self.phase)

every("100ms", spin, when = "run_active")

def click(self, ui, args):
    self.clicks = self.clicks + args["by"]

intent("click", click, title = "Count a click", args = {"by": "integer"})
bind("global", "ctrl+k", ["plugin.status.click", "run.cancel"])
command("Count a click", "plugin.status.click", args = {"by": 1})

def left(self, ui):
    segs = [seg(" " + ui.cwd.base + " ", fg = "ink", bg = "green")]
    if ui.git and ui.git.branch:
        segs.append(seg(" " + trunc(ui.git.branch, 8) + " ", fg = "ink", bg = "gold"))
    av = ui.feeds.get("avenor-status")
    if av and av.value:
        segs.append(seg(" runs " + str(av.value.get("runs", {}).get("running", 0)) + " "))
    for ask in ui.asks:
        segs.append(seg(" ask " + ask.tool + " summary=" + str(hasattr(ask, "summary")) + " "))
    segs.append(seg(" phase " + str(self.phase) + " clicks " + str(self.clicks) + " w" + str(ui.width) + " "))
    return line(segs, style = "powerline")

slot("footer.left", left)
