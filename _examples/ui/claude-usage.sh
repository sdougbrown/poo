#!/bin/bash
# Run from the Claude Code status line with its JSON on stdin.
input=$(cat)

# Keep only quota windows, never the session or workspace payload.
if [[ $input == *'"rate_limits"'* ]]; then
  (
    cache="$HOME/.cache/poo"
    mkdir -p "$cache" || exit
    tmp=$(mktemp "$cache/claude-usage.XXXXXX") || exit
    trap 'rm -f "$tmp"' EXIT
    jq -ce '
      .rate_limits as $limits |
      ["five_hour", "seven_day"] | map(
        . as $key | $limits[$key] |
        select((.used_percentage | type) == "number" and (.resets_at | type) == "number") |
        {window: (if $key == "five_hour" then "5h" else "weekly" end),
         remaining_fraction: (1 - .used_percentage / 100), resets_at}
      ) | select(length > 0) | {observed: (now | todate), windows: .}
    ' <<< "$input" > "$tmp" && mv "$tmp" "$cache/claude-usage.json"
  )
fi
