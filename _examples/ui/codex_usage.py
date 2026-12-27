"""Read the signed-in Codex CLI's quota without starting a model turn."""

import json
import signal
import subprocess
from time import time
from pathlib import Path


def request(server, number, method, params):
    print(json.dumps(dict(id=number, method=method, params=params)), file=server.stdin, flush=True)
    for line in server.stdout:
        reply = json.loads(line)
        if reply.get("id") == number and "method" not in reply:
            if "error" in reply:
                raise SystemExit(f"Codex rejected {method}")
            return reply["result"]
    raise SystemExit("Codex closed the connection")


def timeout(signum, frame):
    raise SystemExit("Codex quota check timed out")


def read_limits():
    with subprocess.Popen(["codex", "app-server", "--stdio"], cwd=Path.home(),
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as server:
        signal.signal(signal.SIGALRM, timeout)
        signal.alarm(10)
        try:
            request(server, 1, "initialize", {"clientInfo": {"name": "poo_usage", "version": "1"}})
            print('{"method":"initialized"}', file=server.stdin)
            return request(server, 2, "account/rateLimits/read", {})["rateLimits"]
        finally:
            signal.alarm(0)
            server.kill()


def windows(limits):
    for key in ("primary", "secondary"):
        window = limits.get(key)
        if not window:
            continue
        minutes = window.get("windowDurationMins")
        label = {300: "5h", 10080: "weekly"}.get(minutes, f"{minutes}m" if minutes else key)
        reset = window.get("resetsAt")
        yield {"window": label, "remaining_fraction": (100 - window["usedPercent"]) / 100,
               "reset_seconds": reset - time() if reset else None}


if __name__ == "__main__":
    limits = read_limits()
    print(json.dumps({"plan": limits.get("planType"), "windows": list(windows(limits))}))
