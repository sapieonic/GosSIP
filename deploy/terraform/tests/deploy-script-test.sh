#!/bin/bash
# Runs files/gossip-deploy.sh and gossip-run.sh against fake docker, aws and systemctl commands
# in a temporary directory. Needs no root, no Docker and no AWS. Takes a few seconds.
set -euo pipefail

files=$(cd "$(dirname "$0")/../files" && pwd)
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
mkdir -p "$t/bin" "$t/etc" "$t/units" "$t/data" "$t/src" "$t/state"
export T=$t PATH="$t/bin:$PATH"
export GOSSIP_ETC=$t/etc GOSSIP_UNIT_DIR=$t/units GOSSIP_DATA=$t/data GOSSIP_HOST_SPOOL=$t/data/spool
export GOSSIP_READY_TRIES=2 GOSSIP_CHECK_TRIES=2 GOSSIP_PAUSE=0

fake() { cat > "$t/bin/$1"; chmod +x "$t/bin/$1"; }
fake chown <<'E'
#!/bin/bash
E
fake mountpoint <<'E'
#!/bin/bash
[ ! -e "$T/state/unmounted" ]
E
fake aws <<'E'
#!/bin/bash
echo "aws $*" >> "$T/calls"
case "$1 $2" in
  "ecr get-login-password") echo pw ;;
  "secretsmanager get-secret-value")
    id=$(sed -n 's/.*--secret-id \([^ ]*\).*/\1/p' <<< "$*")
    cat "$T/state/secret-$id" ;;
esac
E
# A container is one of: absent, running, restarting (crash loop), exited. Images named *bad*
# crash; *unhealthy* ones run but fail the check.
fake docker <<'E'
#!/bin/bash
echo "docker $*" >> "$T/calls"
c=$T/state/container
case "$1" in
  inspect)
    [ -e "$c" ] || exit 1
    if [ "$2" = -f ]; then [ "$(cat "$c")" = running ] && echo true || echo false; fi ;;
  login) cat >/dev/null ;;
  pull) [ ! -e "$T/state/no-image" ] ;;
  rm)
    [ -e "$c" ] || exit 1
    case "$(cat "$c")" in running | restarting) exit 1 ;; esac
    rm "$c" ;;
  run)
    [ ! -e "$c" ] || { echo "name in use" >&2; exit 125; }
    image=${!#}; echo "$image" > "$T/state/image"
    case "$image" in *bad*) echo restarting > "$c" ;; *) echo running > "$c" ;; esac ;;
  stop) [ -e "$c" ] || exit 1; echo exited > "$c" ;;
  exec) [ "$(cat "$c" 2>/dev/null)" = running ] && ! grep -q unhealthy "$T/state/image" ;;
  logs) echo "log line" ;;
esac
E
fake systemctl <<'E'
#!/bin/bash
echo "systemctl $*" >> "$T/calls"
run="bash $T/etc/current/gossip-run.sh"
case "$1" in
  stop) [ ! -e "$T/state/active" ] || { rm "$T/state/active"; $run stop; } ;;
  restart)
    [ ! -e "$T/state/active" ] || { rm "$T/state/active"; $run stop; }
    $run start && touch "$T/state/active" ;;
esac
E

release() { # release IMAGE: what Terraform would send
  cp "$files"/gossip-run.sh "$files"/gossip.service "$t/src/"
  echo "GOSSIP_CONSUMERS=agency" > "$t/src/gossip.env"
  cat > "$t/src/release.env" <<E
IMAGE='$1'
REGISTRY='registry'
VERSION='$1'
REGION='ap-south-1'
MEMORY_MIB='3072'
GOMEMLIMIT='2764MiB'
CONTROL_URL='http://10.60.0.10:8080'
OPS_URL='http://10.60.0.10:9090'
SMOKE_TOKEN='agency_tokens'
E
  printf 'admin_token arn-admin\nagency_tokens arn-tokens\n' > "$t/src/secrets.list"
}
deploy() { : > "$t/calls"; bash "$files/gossip-deploy.sh" "$t/src" > "$t/out" 2>&1; }
fail() { echo "FAIL: $*"; echo "--- output"; cat "$t/out"; echo "--- calls"; cat "$t/calls"; exit 1; }
ok() { deploy || fail "$1: deploy failed"; }
refused() { if deploy; then fail "$1: deploy should have failed"; fi; }
runs() { [ "$(cat "$t/state/image")" = "$1" ] && [ "$(cat "$t/state/container")" = running ] || fail "$2: $1 should be running"; }
says() { grep -q -- "$1" "$t/out" || fail "output should say: $1"; }
untouched() { ! grep -qE 'docker (stop|run|rm)' "$t/calls" || fail "$1: calls were touched"; }

echo admin > "$t/state/secret-arn-admin"
echo token-one > "$t/state/secret-arn-tokens"

release v1
refused "host not prepared"; says "never prepared"
touch "$t/etc/host-ready"
touch "$t/state/unmounted"; refused "no data volume"; says "not mounted"; rm "$t/state/unmounted"

ok "first deploy"; runs v1 "first deploy"
[ "$(stat -c %a "$t/etc/current/secrets/admin_token")" = 400 ] || fail "secret files must be 0400"
[ "$(stat -c %a "$t/etc/current/secrets")" = 700 ] || fail "the secrets directory must be 0700"
grep -q -- "--stop-timeout 720 .*--cap-drop ALL" "$t/calls" || fail "container options"

ok "same release again"; says "nothing to do"; untouched "same release again"

echo "token-two,token-one" > "$t/state/secret-arn-tokens"
ok "rotated secret"; runs v1 "rotated secret"
grep -q "docker stop -t 720" "$t/calls" || fail "a rotated secret must drain and restart"
[ "$(cat "$t/etc/current/secrets/smoke_token")" = token-two ] || fail "the check needs one token"

release v2
touch "$t/state/no-image"; refused "image not pushed"; says "cannot pull"; untouched "image not pushed"
runs v1 "image not pushed"; rm "$t/state/no-image"

: > "$t/state/secret-arn-admin"; refused "empty secret"; says "is empty"; untouched "empty secret"
echo admin > "$t/state/secret-arn-admin"

ok "upgrade"; runs v2 "upgrade"

for broken in v3-bad v3-unhealthy; do
  release "$broken"
  refused "$broken"; says "previous release is running again"; runs v2 "$broken rolled back"
done

release v2
ok "after a rollback"; says "nothing to do"

mv "$t/etc/current" "$t/etc/previous"
release v4
ok "after an interrupted deploy"; runs v4 "after an interrupted deploy"

echo "PASS: deploy script"
