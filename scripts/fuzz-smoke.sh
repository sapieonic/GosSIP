#!/usr/bin/env bash
# Runs every Fuzz* target in the module for a short time each.
# Usage: scripts/fuzz-smoke.sh [fuzztime]    (default 10s)
set -euo pipefail
fuzztime="${1:-10s}"
cd "$(dirname "${BASH_SOURCE[0]}")/.."
count=0
while IFS= read -r file; do
  dir="$(dirname "${file#./}")"
  pkg="./$dir"
  for fn in $(grep -oE '^func (Fuzz[A-Za-z0-9_]+)' "$file" | awk '{print $2}'); do
    echo "==> $pkg $fn ($fuzztime)"
    go test -run='^$' -fuzz="^${fn}\$" -fuzztime="$fuzztime" "$pkg"
    count=$((count + 1))
  done
done < <(grep -rl --include='*_test.go' -E '^func Fuzz' . | sort)
if [[ $count -eq 0 ]]; then
  echo "fuzz smoke: no Fuzz* targets found" >&2
  exit 1
fi
echo "fuzz smoke: $count targets passed"
