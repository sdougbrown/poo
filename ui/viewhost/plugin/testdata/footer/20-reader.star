# The reader plugin renders what the status plugin publishes.
plugin(name = "reader")

def right(self, ui):
    phase = ui.pub.get("status.phase")
    return [line([seg(" saw " + str(phase) + " " + tokens(ui.usage.input) + " " + pct(ui.usage.cache_hit_rate, 1) + " ")], align = "right")]

slot("footer.right", right)
