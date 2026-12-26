# Copy into ~/.config/poo/ui/ and add usage.json to cli_registry.paths.
# Sign in with agy first. All groups share the Antigravity account.
plugin(name = "usage")

def render(self, ui, results):
    result = results["agy_usage"]
    if not result.ok or result.value.get("status") != "SUCCESS":
        return line([seg("Antigravity unavailable. Check agy usage --json.", fg = "warn")])
    rows = []
    for group in result.value["command"]["data"]["groups"]:
        rows.append(line([seg(group["name"], bold = True)]))
        for bucket in group["buckets"]:
            left = int(bucket["remaining_fraction"] * 100 + 0.5)
            filled = (left + 5) // 10
            bar = "█" * filled + "░" * (10 - filled)
            reset = bucket.get("reset_time")
            suffix = "  resets " + reset if reset else ""
            rows.append(line([
                seg("  " + bucket["window"] + "  "),
                seg(bar + "  %d%%" % left, fg = "warn" if left < 20 else "accent"),
                seg(suffix, fg = "muted"),
            ]))
    return rows

slash("/usage", commands = ["agy_usage"], render = render,
      display = "panel", help = "Antigravity remaining")
