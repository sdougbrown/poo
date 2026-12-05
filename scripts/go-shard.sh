#!/usr/bin/env bash
# Print the package arguments for one shard of `go list ./...`.
#
# Usage: go-shard.sh <index> <total> [package patterns...]
#
# Packages are dealt round-robin, so the shards are disjoint and together
# cover every package exactly once: a new package joins a shard on its own.
# Package patterns default to ./... and may be repeated.
set -euo pipefail

index=${1:?shard index}
total=${2:?shard count}
shift 2

patterns=("$@")
if (( ${#patterns[@]} == 0 )); then
  patterns=(./...)
fi

if (( total < 1 || index < 0 || index >= total )); then
  echo "go-shard: index $index is not in [0, $total)" >&2
  exit 2
fi

pkgs=$(go list "${patterns[@]}" | sort)
if [[ -z $pkgs ]]; then
  echo "go-shard: ${patterns[*]} lists no packages" >&2
  exit 1
fi

shard=$(awk -v i="$index" -v n="$total" 'NR % n == i' <<< "$pkgs")
if [[ -z $shard ]]; then
  echo "go-shard: shard $index of $total is empty" >&2
  exit 1
fi

echo "$shard" | tr '\n' ' '
echo
