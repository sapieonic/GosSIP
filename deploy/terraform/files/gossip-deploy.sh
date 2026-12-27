#!/bin/bash
# gossip-deploy.sh DIR: makes the release in DIR the running one. Run by SSM as root.
#
# Everything that can fail without touching calls (secrets, image pull) comes first. Then the
# running edge drains, the new one starts, and if it is not healthy the previous release comes
# back and the script fails. Releases are kept in /etc/gossip/{current,previous,failed}.
# GOSSIP_ETC, GOSSIP_UNIT_DIR and GOSSIP_DATA exist for tests/deploy-script-test.sh.
set -euo pipefail
umask 077

src=$1
etc=${GOSSIP_ETC:-/etc/gossip}
units=${GOSSIP_UNIT_DIR:-/etc/systemd/system}
data=${GOSSIP_DATA:-/var/lib/gossip}
ready_tries=${GOSSIP_READY_TRIES:-120}
check_tries=${GOSSIP_CHECK_TRIES:-30}
pause=${GOSSIP_PAUSE:-5}

log() { echo "gossip-deploy: $*"; }
die() { log "ERROR: $*" >&2; exit 1; }

for ((i = 1; ; i++)); do
  [ -e "$etc/host-ready" ] && break
  [ "$i" -lt "$ready_tries" ] || die "the host was never prepared; see /var/log/cloud-init-output.log"
  sleep "$pause"
done
mountpoint -q "$data" || die "$data is not mounted; refusing to write recordings to the root disk"

exec 9>"$etc/deploy.lock"
flock -n 9 || die "another deploy is running"

next=$etc/next
rm -rf "$next"
mkdir -p "$next/secrets"
cp "$src/gossip.env" "$src/release.env" "$src/gossip-run.sh" "$src/gossip.service" "$next/"
. "$next/release.env"

log "reading secrets"
while read -r name arn; do
  value=$(aws secretsmanager get-secret-value --region "$REGION" --secret-id "$arn" \
    --query SecretString --output text) || die "cannot read secret $name ($arn): is its value set?"
  [ -n "$value" ] && [ "$value" != None ] || die "secret $name ($arn) is empty"
  printf '%s\n' "$value" > "$next/secrets/$name"
done < "$src/secrets.list"
# During a rotation a token secret holds two values; the check needs one.
[ -s "$next/secrets/$SMOKE_TOKEN" ] || die "no secret named $SMOKE_TOKEN"
cut -d, -f1 "$next/secrets/$SMOKE_TOKEN" > "$next/secrets/smoke_token"
chown 65532:65532 "$next"/secrets/*
chmod 0400 "$next"/secrets/*

digest() { (cd "$1" && find . -type f -print0 | sort -z | xargs -0 sha256sum | sha256sum); }
healthy() {
  local i out=
  for ((i = 1; i <= check_tries; i++)); do
    if out=$(bash "$etc/current/gossip-run.sh" check 2>&1); then echo "$out"; return 0; fi
    sleep "$pause"
  done
  echo "$out"
  return 1
}

# A deploy that was cut off between the two moves below left no current release.
if [ ! -d "$etc/current" ] && [ -d "$etc/previous" ]; then mv "$etc/previous" "$etc/current"; fi

if [ -d "$etc/current" ] && [ "$(digest "$next")" = "$(digest "$etc/current")" ] &&
  bash "$etc/current/gossip-run.sh" check >/dev/null 2>&1; then
  rm -rf "$next"
  log "$VERSION is already running with this configuration; nothing to do"
  exit 0
fi

log "pulling $IMAGE"
DOCKER_CONFIG=$(mktemp -d)
export DOCKER_CONFIG
trap 'rm -rf "$DOCKER_CONFIG"' EXIT
aws ecr get-login-password --region "$REGION" |
  docker login --username AWS --password-stdin "$REGISTRY" >/dev/null || die "registry login failed"
docker pull -q "$IMAGE" || die "cannot pull $IMAGE; has it been pushed?"

stop_edge() {
  systemctl stop gossip.service || true
  bash "$etc/current/gossip-run.sh" stop # systemd skips ExecStop when the start had failed
}
activate() {
  install -m 0644 "$etc/current/gossip.service" "$units/gossip.service"
  systemctl daemon-reload
  systemctl enable gossip.service >/dev/null 2>&1
  systemctl restart gossip.service
}

if [ -d "$etc/current" ]; then
  log "draining the running edge (live calls get up to its drain deadline)"
  stop_edge
  rm -rf "$etc/previous"
  mv "$etc/current" "$etc/previous"
fi
mv "$next" "$etc/current"

log "starting $VERSION"
if activate && healthy; then
  log "$VERSION is running"
  exit 0
fi

log "$VERSION is not healthy; its last log lines:"
docker logs --tail 40 gossip 2>&1 || true
stop_edge
rm -rf "$etc/failed"
mv "$etc/current" "$etc/failed"
if [ -d "$etc/previous" ]; then
  mv "$etc/previous" "$etc/current"
  log "going back to the previous release"
  if activate && healthy; then die "$VERSION failed; the previous release is running again"; fi
  die "$VERSION failed and the previous release did not come back either"
fi
die "$VERSION failed; there is no previous release to go back to"
