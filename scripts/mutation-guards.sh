#!/usr/bin/env bash
# Mutation check of the security guards (ADR 0007, plan T1.22, docs/test-matrix.md).
#
# For every row of scripts/mutation-guards.txt: copy the repository to a temporary
# directory (the working tree is never touched), disable the guard there, check that the
# mutant compiles and that the named tests FAIL. The unmutated tests must pass first, so a
# test that was already red cannot count as a kill.
#
# Usage: scripts/mutation-guards.sh [id-regex]    e.g. scripts/mutation-guards.sh '^M3'
#
# Exits non-zero when a mutant survives, a mutation does not apply or does not compile,
# a baseline run fails, or a `// guard:` marker in the code has no row in the table.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
table="$root/scripts/mutation-guards.txt"
filter="${1:-.}"
timeout="${MUTATION_TEST_TIMEOUT:-10m}"

work="$(mktemp -d "${TMPDIR:-/tmp}/gossip-mutation.XXXXXX")"
# MUTATION_KEEP=1 keeps the copy and the test logs (.mutation-logs/) for inspection.
if [[ "${MUTATION_KEEP:-}" == 1 ]]; then
  trap 'echo "kept $work (logs in $work/.mutation-logs)" >&2' EXIT
else
  trap 'rm -rf "$work"' EXIT
fi
# Copy the tree without .git (in a worktree .git is a file pointing elsewhere), bin, and
# local dot-directories such as .claude (agent worktrees, each a whole copy of the
# repository): only .github, which is tracked, is kept. node_modules (commit hook and
# release tooling) is left out everywhere.
excludes=(--exclude=./.git --exclude=./bin --exclude=.claude --exclude=node_modules)
for d in "$root"/.[!.]*/; do
  [[ -d "$d" ]] || continue
  d="$(basename "$d")"
  [[ "$d" == .github || "$d" == .git ]] && continue
  excludes+=("--exclude=./$d")
done
(cd "$root" && tar "${excludes[@]}" -cf - .) | (cd "$work" && tar -xf -)
log="$work/.mutation-logs"
mkdir -p "$log"

trim() { local s="$1"; s="${s#"${s%%[![:space:]]*}"}"; printf '%s' "${s%"${s##*[![:space:]]}"}"; }

# Rows of the table, comments and blank lines dropped.
rows=()
while IFS= read -r line; do
  [[ -z "${line//[[:space:]]/}" || "$line" =~ ^[[:space:]]*# ]] && continue
  rows+=("$line")
done <"$table"

# go_files lists the repository's Go files, relative to root: in a git checkout the tracked
# ones plus untracked ones git does not ignore, leaving out any path with a dot-directory
# (such as .claude/worktrees, whole copies of the repository); elsewhere every *.go file.
go_files() {
  if git -C "$root" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    git -C "$root" ls-files --cached --others --exclude-standard -- '*.go' | grep -vE '(^|/)\.' | sort -u
  else
    (cd "$root" && find . -name '*.go' -type f | sed 's|^\./||' | sort)
  fi
}

# guard_markers prints file:line:text for every guard marker outside tests.
guard_markers() {
  local files=()
  mapfile -t files < <(go_files | grep -v '_test\.go$')
  [[ ${#files[@]} -gt 0 ]] || return 0
  (cd "$root" && grep -n -H -E '// guard:M[0-9]' -- "${files[@]}") || true
}

# Coverage: every guard marker line in the code must be the target of at least one row.
status=0
while IFS= read -r hit; do
  file="${hit%%:*}"; rest="${hit#*:}"; text="${rest#*:}"
  covered=0
  for row in "${rows[@]}"; do
    IFS=$'\x1f' read -r _ rfile rmarker _ <<<"$(sed 's/ | /\x1f/g' <<<"$row")"
    rfile="$(trim "$rfile")"; rmarker="$(trim "$rmarker")"
    if [[ "$rfile" == "$file" && "$text" == *"$rmarker"* ]]; then covered=1; break; fi
  done
  if [[ $covered -eq 0 ]]; then
    echo "UNCOVERED guard marker: $file: $(trim "$text")" >&2
    status=1
  fi
done < <(guard_markers)

# apply FILE MARKER SUBST: mutate the copy; exit 2 if the marker is not unique or the
# substitution changes nothing.
apply() {
  MARKER="$2" SUBST="$3" perl -e '
    my ($path) = @ARGV;
    open(my $in, "<", $path) or die "open $path: $!";
    my @lines = <$in>; close $in;
    my @at = grep { index($lines[$_], $ENV{MARKER}) >= 0 } 0..$#lines;
    if (@at != 1) { print STDERR "marker found ".scalar(@at)." times\n"; exit 2 }
    for my $i ($at[0] .. ($at[0] + 3 < $#lines ? $at[0] + 3 : $#lines)) {
      local $_ = $lines[$i];
      my $before = $_;
      eval $ENV{SUBST}; die $@ if $@;
      next if $_ eq $before;
      $lines[$i] = $_;
      open(my $out, ">", $path) or die "write $path: $!";
      print $out @lines; close $out;
      printf STDERR "line %d: %s", $i + 1, $_;
      exit 0;
    }
    print STDERR "substitution changed nothing\n"; exit 2;
  ' "$work/$1"
}

# run_tests LOG PKG RUN: go test in the copy; a build that fails without a compile error (seen
# under memory pressure) is retried once. Returns go test's status; 2 if it never built.
run_tests() {
  local out="$1" pkg="$2" run="$3" try
  for try in 1 2; do
    if (cd "$work" && go test -count=1 -timeout "$timeout" -run "$run" "$pkg") >"$out" 2>&1; then
      return 0
    fi
    if ! grep -qE '\[(build|setup) failed\]' "$out"; then
      return 1
    fi
    echo "    build failed (attempt $try):" >&2
    tail -n 20 "$out" | sed 's/^/      /' >&2
  done
  return 2
}

declare -A baseline=()
results=()
n=0
for row in "${rows[@]}"; do
  IFS=$'\x1f' read -r id file marker subst pkg run <<<"$(sed 's/ | /\x1f/g' <<<"$row")"
  id="$(trim "$id")"; file="$(trim "$file")"; marker="$(trim "$marker")"
  subst="$(trim "$subst")"; pkg="$(trim "$pkg")"; run="$(trim "$run")"
  [[ "$id" =~ $filter ]] || continue
  n=$((n + 1))
  tag="$n-${id}"
  echo "==> [$id] $file: $subst :: go test $pkg -run '$run'" >&2

  key="$pkg $run"
  if [[ -z "${baseline[$key]:-}" ]]; then
    if run_tests "$log/$tag.base" "$pkg" "$run"; then
      baseline[$key]=ok
    else
      baseline[$key]=fail
    fi
  fi
  if [[ "${baseline[$key]}" != ok ]]; then
    results+=("$id|$file|$pkg|$run|BASELINE FAILS")
    tail -n 30 "$log/$tag.base" 2>/dev/null | sed 's/^/    /' >&2 || true
    status=1; continue
  fi

  cp "$root/$file" "$work/$file.orig"
  verdict=""
  if ! apply "$file" "$marker" "$subst" 2>"$log/$tag.apply"; then
    verdict="NOT APPLIED ($(tr '\n' ' ' <"$log/$tag.apply"))"
  elif ! (cd "$work" && go vet "$pkg" && go test -count=1 -run '^$' "$pkg") >"$log/$tag.build" 2>&1; then
    verdict="DOES NOT COMPILE"
    sed 's/^/    /' "$log/$tag.build" >&2
  else
    rc=0
    run_tests "$log/$tag.mut" "$pkg" "$run" || rc=$?
    case $rc in
      0) verdict="SURVIVED" ;;
      1) verdict="killed" ;;
      *) verdict="BUILD ERROR" ;;
    esac
  fi
  mv "$work/$file.orig" "$work/$file"
  [[ "$verdict" == killed ]] || status=1
  results+=("$id|$file|$pkg|$run|$verdict")
done

if [[ $n -eq 0 ]]; then
  echo "no mutation matched '$filter'" >&2
  exit 1
fi

printf '\n%-8s %-32s %-20s %-58s %s\n' GUARD FILE PACKAGE TESTS RESULT
for r in "${results[@]}"; do
  # The -run regex may itself contain '|': everything between pkg and the last field.
  verdict="${r##*|}"; head="${r%|*}"
  id="${head%%|*}"; head="${head#*|}"; file="${head%%|*}"; head="${head#*|}"
  pkg="${head%%|*}"; run="${head#*|}"
  printf '%-8s %-32s %-20s %-58s %s\n' "$id" "$file" "$pkg" "$run" "$verdict"
done

if [[ $status -ne 0 ]]; then
  echo "mutation guards: FAILED (a mutant survived, a mutation did not apply, or a marker is uncovered)" >&2
  exit 1
fi
echo "mutation guards: all $n mutants killed"
