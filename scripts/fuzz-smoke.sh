#!/usr/bin/env bash
# Runs every Fuzz* target in the module for a short time each.
# Usage: scripts/fuzz-smoke.sh [fuzztime]    (default 10s)
set -euo pipefail
fuzztime="${1:-10s}"
cd "$(dirname "${BASH_SOURCE[0]}")/.."
# fuzz_files lists the test files with Fuzz* targets: in a git checkout only tracked files
# and untracked ones git does not ignore, leaving out any path with a dot-directory (such
# as .claude/worktrees, whole copies of the repository); elsewhere every *_test.go file.
fuzz_files() {
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    local files=()
    mapfile -t files < <(git ls-files --cached --others --exclude-standard -- '*_test.go' | grep -vE '(^|/)\.' | sort -u)
    [[ ${#files[@]} -gt 0 ]] || return 0
    grep -l -E '^func Fuzz' -- "${files[@]}" | sed 's|^|./|' || true
  else
    grep -rl --include='*_test.go' -E '^func Fuzz' . | sort
  fi
}

count=0
while IFS= read -r file; do
  dir="$(dirname "${file#./}")"
  pkg="./$dir"
  for fn in $(grep -oE '^func (Fuzz[A-Za-z0-9_]+)' "$file" | awk '{print $2}'); do
    echo "==> $pkg $fn ($fuzztime)"
    go test -run='^$' -fuzz="^${fn}\$" -fuzztime="$fuzztime" "$pkg"
    count=$((count + 1))
  done
done < <(fuzz_files)
if [[ $count -eq 0 ]]; then
  echo "fuzz smoke: no Fuzz* targets found" >&2
  exit 1
fi
echo "fuzz smoke: $count targets passed"
