# Codex uses Python 3 and the CLI's ChatGPT login. Antigravity has separate quotas.
plugin(name = "usage")

def duration(seconds):
    minutes = int(seconds) // 60
    if minutes < 1:
        return "<1m"
    if minutes < 60:
        return "%dm" % minutes
    hours = minutes // 60
    if hours < 24:
        return "%dh %dm" % (hours, minutes % 60)
    return "%dd %dh" % (hours // 24, hours % 24)

def render(self, ui, results):
    codex = results.get("codex_usage")
    claude = results.get("claude_usage")
    agy = results.get("agy_usage")
    groups = []
    if codex and codex.ok and codex.value["windows"]:
        plan = codex.value.get("plan")
        groups.append({"name": "Codex" + (" · " + plan if plan else ""), "buckets": codex.value["windows"]})
    elif codex:
        groups.append({"name": "Codex · no quota windows" if codex.ok else "Codex unavailable", "buckets": []})
    if claude and claude.ok and claude.value["windows"]:
        groups.append({"name": "Claude · snapshot " + duration(claude.value["age"]) + " ago", "buckets": claude.value["windows"]})
    elif claude:
        groups.append({"name": "Claude · waiting for Claude Code usage", "buckets": []})
    if agy and agy.ok and agy.value.get("status") == "SUCCESS":
        for group in agy.value["command"]["data"]["groups"]:
            groups.append({"name": "Antigravity · " + group["name"], "buckets": group["buckets"]})
    elif agy:
        groups.append({"name": "Antigravity unavailable · check agy usage --json", "buckets": []})
    rows = []
    for group in groups:
        rows.append(line([seg("  " + group["name"], bold = True)]))
        for bucket in group["buckets"]:
            left = int(bucket["remaining_fraction"] * 100 + 0.5)
            filled = (left + 5) // 10
            bar = "█" * filled + "░" * (10 - filled)
            reset = bucket.get("reset_seconds")
            suffix = "  resets in " + duration(reset) if reset != None and reset > 0 else ""
            label = "    " + bucket["window"] + " " * max(2, 9 - len(bucket["window"]))
            rows.append(line([
                seg(label + bar + "  " + ("  " + str(left))[-3:] + "%", fg = "warn" if left < 20 else "accent", priority = 1),
                seg(suffix, fg = "muted"),
            ]))
    return rows or [line([seg("No quota data available")])]

slash("/usage", commands = ["codex_usage", "claude_usage", "agy_usage"], render = render,
      display = "panel", help = "Quota remaining")
