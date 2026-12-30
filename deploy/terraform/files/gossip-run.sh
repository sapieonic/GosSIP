#!/bin/bash
# gossip-run.sh start|stop|check: runs the release in this script's own directory. The container
# options are those of deploy/docker-compose.yml; keep the two in step.
set -euo pipefail

dir=$(cd "$(dirname "$0")" && pwd)
spool=${GOSSIP_HOST_SPOOL:-/var/lib/gossip/spool}
. "$dir/release.env"

running() { [ "$(docker inspect -f '{{.State.Running}}' gossip 2>/dev/null)" = true ]; }

case "${1:-}" in
  start)
    # Never cut live calls: a container that is up stays up.
    if running; then echo "gossip is already running"; exit 0; fi
    docker rm gossip >/dev/null 2>&1 || true

    mounts=()
    for f in "$dir"/secrets/*; do
      mounts+=(-v "$f:/run/secrets/$(basename "$f"):ro")
    done

    # on-failure, not unless-stopped: Docker restarts a crash, and gossip.service alone starts it
    # after a boot, once the data volume is mounted.
    docker run -d --name gossip \
      --network host \
      --restart on-failure \
      --env-file "$dir/gossip.env" \
      -e GOMEMLIMIT="$GOMEMLIMIT" \
      --label org.opencontainers.image.version="$VERSION" \
      "${mounts[@]}" \
      -v "$spool:/var/spool/gossip" \
      --memory "${MEMORY_MIB}m" \
      --stop-signal SIGTERM --stop-timeout 720 \
      --read-only --tmpfs /tmp \
      --cap-drop ALL --security-opt no-new-privileges:true \
      --ulimit nofile=65536:65536 --ulimit core=0:0 \
      --log-driver json-file --log-opt max-size=50m --log-opt max-file=5 \
      "$IMAGE"
    ;;
  stop)
    # SIGTERM starts the drain; 12 minutes cover the longest one (docs/operations.md section 5).
    # Also for a container that is not up right now: it may be between two restarts of a crash
    # loop, and only an explicit stop ends that.
    if docker inspect gossip >/dev/null 2>&1; then docker stop -t 720 gossip; fi
    ;;
  check)
    # Trunks are pushed by the consumers after a restart, so a missing or down trunk is no fault
    # of the release.
    docker exec gossip gossip-smoke -control "$CONTROL_URL" -ops "$OPS_URL" \
      -token-file /run/secrets/smoke_token -expect-version "$VERSION" -allow-trunk-down
    ;;
  *)
    echo "usage: $0 start|stop|check" >&2
    exit 2
    ;;
esac
