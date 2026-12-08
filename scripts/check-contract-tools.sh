#!/usr/bin/env bash
# Regenerates every fixture with the scripts in api/tools and fails if any differs from the
# committed file, so the generators and the fixtures cannot drift apart.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
out="$(mktemp -d)"
trap 'rm -rf "$out"' EXIT

mkdir -p "$out/fixtures"
python3 -I "$root/api/tools/make_fixtures.py" "$out/fixtures" >/dev/null
python3 -I "$root/api/tools/failure_mapping.py" "$out/failure-mapping.json" "$root/api/schemas/common.json" >/dev/null
python3 -I "$root/api/tools/signing_vectors.py" "$out/signing-vectors.json" >/dev/null
cp "$out/failure-mapping.json" "$out/signing-vectors.json" "$out/fixtures/"

fail=0
for f in "$out"/fixtures/*.json; do
  b="$(basename "$f")"
  if ! cmp -s "$f" "$root/api/fixtures/$b"; then
    echo "drift: api/fixtures/$b differs from what api/tools generates" >&2
    diff -u "$root/api/fixtures/$b" "$f" | head -20 >&2 || true
    fail=1
  fi
done
for f in "$root"/api/fixtures/*.json; do
  b="$(basename "$f")"
  if [ ! -f "$out/fixtures/$b" ]; then
    echo "drift: api/fixtures/$b is not produced by api/tools" >&2
    fail=1
  fi
done
[ "$fail" -eq 0 ] && echo "contract tools: $(ls "$out"/fixtures/*.json | wc -l) fixtures regenerate identically"
exit "$fail"
