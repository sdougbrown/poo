plugin(name = "avenor")

slash("/child", "avenor_status", arg = "runtime", help = "Inspect an Avenor child by runtime ID")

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
bind("global", "alt+a", ["plugin.avenor.children"])
