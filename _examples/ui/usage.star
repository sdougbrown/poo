# Copy into ~/.config/poo/ui/ and add usage.json to cli_registry.paths.
# Sign in with agy first. All groups share the Antigravity account.
plugin(name = "usage")

def render(self, ui, results):
    result = results["agy_usage"]
    if not result.ok or result.value.get("status") != "SUCCESS":
        return "Antigravity unavailable. Check agy usage --json."
    rows = ["Antigravity remaining"]
    for group in result.value["command"]["data"]["groups"]:
        rows.append(group["name"])
        for bucket in group["buckets"]:
            left = int(bucket["remaining_fraction"] * 100 + 0.5)
            filled = (left + 5) // 10
            bar = "█" * filled + "░" * (10 - filled)
            reset = bucket.get("reset_time")
            suffix = "  resets " + reset if reset else ""
            rows.append("  %s  %s  %d%%%s" % (bucket["window"], bar, left, suffix))
    return "\n".join(rows)

slash("/usage", commands = ["agy_usage"], render = render, help = "Show Antigravity quotas")
