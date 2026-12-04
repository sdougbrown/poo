# The reader plugin renders the session's usage.
plugin(name = "reader")

def right(self, ui):
    return [line([seg(" " + tokens(ui.usage.input) + " " + pct(ui.usage.cache_hit_rate, 1) + " ")], align = "right")]

slot("footer.right", right)
