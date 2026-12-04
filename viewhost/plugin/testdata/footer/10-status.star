# The status plugin: a footer that reads the session.
plugin(name = "status", state = {"phase": 0, "clicks": 0})
theme(ink = 235, accent = "#5fafff")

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
