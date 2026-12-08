#!/usr/bin/env bash
# Runs every Fuzz* target in the module for a short time each.
set -euo pipefail
fuzztime="${1:-10s}"
count=0
while IFS= read -r file; do
  pkg="./$(dirname "$file")"
  for fn in $(grep -oE '^func (Fuzz[A-Za-z0-9_]+)' "$file" | awk '{print $2}'); do
    echo "==> $pkg $fn ($fuzztime)"
    go test -run='^$' -fuzz="^${fn}\$" -fuzztime="$fuzztime" "$pkg"
    count=$((count + 1))
  done
done < <(grep -rl --include='*_test.go' -E '^func Fuzz' . | sort)
echo "fuzz smoke: $count targets passed"
