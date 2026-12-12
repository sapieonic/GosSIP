#!/usr/bin/env bash
# Runs the test portal's local development stack (docs/test-portal-design.md §8.3), all on
# loopback:
#
#   simulated trunk  gossip-simtrunk   SIP 127.0.0.2:5070, hook http://127.0.0.1:8099
#   edge             gossip            SIP 127.0.0.1:5060, control 127.0.0.1:18080, ops 127.0.0.1:19090
#   portal           gossip-testportal http://127.0.0.1:8088
#
# The edge runs with its development switches (private external IP, private trunk hosts,
# loopback consumer hosts, insecure URLs) and one consumer, testportal, with small quotas.
# Every secret is random, written to a fresh temporary directory (mode 0700) and passed by
# *_FILE; the portal's user and password are printed once everything is up. Ctrl-C stops
# all three. Linux; on macOS first add the second loopback address:
#   sudo ifconfig lo0 alias 127.0.0.2
#
# Usage: make testportal-dev    (builds the binaries, then runs this script)
#        scripts/testportal-dev.sh    (uses the binaries in bin/)
#
# Environment (all optional):
#   GOSSIP_BIN, GOSSIP_SIMTRUNK_BIN, GOSSIP_TESTPORTAL_BIN   binaries (default bin/...)
#   TESTPORTAL_DEV_KEEP=1   keep the temporary directory (logs, secrets) after exit
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
edge_bin="${GOSSIP_BIN:-$root/bin/gossip}"
simtrunk_bin="${GOSSIP_SIMTRUNK_BIN:-$root/bin/gossip-simtrunk}"
portal_bin="${GOSSIP_TESTPORTAL_BIN:-$root/bin/gossip-testportal}"

sip_addr=127.0.0.1:5060
control_addr=127.0.0.1:18080
ops_addr=127.0.0.1:19090
trunk_ip=127.0.0.2
trunk_port=5070
hook_addr=127.0.0.1:8099
portal_addr=127.0.0.1:8088
portal_url="http://$portal_addr"
portal_user=tester

for b in "$edge_bin" "$simtrunk_bin" "$portal_bin"; do
  if [[ ! -x "$b" ]]; then
    echo "testportal-dev: $b is missing; run make testportal-dev (or make build testportal)" >&2
    exit 1
  fi
done
if ! command -v curl >/dev/null; then
  echo "testportal-dev: curl is needed to wait for readiness" >&2
  exit 1
fi

dir="$(mktemp -d "${TMPDIR:-/tmp}/gossip-testportal-dev.XXXXXX")"
chmod 0700 "$dir"
mkdir -m 0700 "$dir/secrets" "$dir/spool" "$dir/portal-data"

pids=()
names=()
# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
  local code=$?
  trap - EXIT INT TERM
  echo
  echo "testportal-dev: stopping"
  # Reverse order: portal, edge, trunk.
  for ((i = ${#pids[@]} - 1; i >= 0; i--)); do
    kill -TERM "${pids[$i]}" 2>/dev/null || true
  done
  for p in "${pids[@]}"; do
    wait "$p" 2>/dev/null || true
  done
  if [[ "${TESTPORTAL_DEV_KEEP:-}" == 1 ]]; then
    echo "testportal-dev: kept $dir"
  else
    rm -rf "$dir"
  fi
  exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# secret writes 48 random hex characters to the named file (mode 0600).
secret() {
  local f="$dir/secrets/$1"
  (umask 077 && od -An -N24 -tx1 /dev/urandom | tr -d ' \n' >"$f")
  [[ "$(wc -c <"$f")" -eq 48 ]] || { echo "testportal-dev: could not make a secret" >&2; exit 1; }
}
secret admin_token
secret edge_token
secret callback_secrets
secret portal_password

# start NAME BIN ARGS...: runs BIN with only the variables in the array env_vars (plus
# PATH and HOME), its output (stdout and stderr) to $dir/NAME.log.
start() {
  local name=$1
  shift
  env -i PATH="$PATH" HOME="$dir" "${env_vars[@]}" "$@" >"$dir/$name.log" 2>&1 &
  pids+=("$!")
  names+=("$name")
}

# alive fails, with the process's log, when one of the started processes has exited.
alive() {
  local i
  for i in "${!pids[@]}"; do
    if ! kill -0 "${pids[$i]}" 2>/dev/null; then
      echo "testportal-dev: ${names[$i]} exited; last lines of its output:" >&2
      tail -n 20 "$dir/${names[$i]}.log" >&2 || true
      return 1
    fi
  done
}

# wait_for NAME URL: polls URL until it answers 200 (30 s at most).
wait_for() {
  local name=$1 url=$2 n
  for ((n = 0; n < 150; n++)); do
    alive || exit 1
    if curl -fsS -o /dev/null --max-time 1 "$url" 2>/dev/null; then
      return 0
    fi
    sleep 0.2
  done
  echo "testportal-dev: $name did not become ready at $url; see $dir/$name.log" >&2
  exit 1
}

# ---- simulated trunk -------------------------------------------------------------------
env_vars=()
start simtrunk "$simtrunk_bin" -ip "$trunk_ip" -port "$trunk_port" -hook "$hook_addr" -target "$sip_addr"
for ((n = 0; n < 50; n++)); do
  alive || exit 1
  [[ -s "$dir/simtrunk.log" ]] && break
  sleep 0.1
done
[[ -s "$dir/simtrunk.log" ]] || { echo "testportal-dev: gossip-simtrunk printed no addresses" >&2; exit 1; }
check_numbers="$("$simtrunk_bin" -check-numbers)"

# ---- edge ------------------------------------------------------------------------------
consumer=GOSSIP_CONSUMER_TESTPORTAL_
env_vars=(
  GOSSIP_EXTERNAL_IP=127.0.0.1
  GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true
  GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS=true
  GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS=true
  GOSSIP_ALLOW_INSECURE_URLS=true
  GOSSIP_BIND_IP=127.0.0.1
  GOSSIP_SIP_UDP_PORT="${sip_addr##*:}"
  GOSSIP_SIP_TCP_PORT="${sip_addr##*:}"
  GOSSIP_RTP_PORTS=30000-30099
  GOSSIP_CONTROL_ADDR="$control_addr"
  GOSSIP_OPS_ADDR="$ops_addr"
  GOSSIP_ADMIN_TOKEN_FILE="$dir/secrets/admin_token"
  GOSSIP_GLOBAL_CHANNELS=10
  GOSSIP_DRAIN_DEADLINE=5s
  GOSSIP_SHUTDOWN_CALLBACK_FLUSH=5s
  GOSSIP_SPOOL_DIR="$dir/spool"
  GOSSIP_ALLOWED_DESTINATION_PREFIXES=+91
  GOSSIP_LOG_LEVEL=info
  GOSSIP_CONSUMERS=testportal
  "${consumer}TOKENS_FILE=$dir/secrets/edge_token"
  "${consumer}CALLBACK_SECRETS_FILE=$dir/secrets/callback_secrets"
  "${consumer}CALLBACK_URL=$portal_url/gossip/callbacks"
  "${consumer}INBOUND_OFFER_URL=$portal_url/gossip/offers"
  "${consumer}ALLOWED_URL_PREFIXES=$portal_url/gossip/,ws://$portal_addr/gossip/media/"
  "${consumer}RESERVED_CHANNELS=0"
  "${consumer}MAX_CHANNELS=4"
  "${consumer}CPS=1"
  "${consumer}MAX_TRUNKS=4"
  "${consumer}MAX_DIDS=10"
  # No recording bucket here: a dial with record gets 400 invalid_request (problem
  # no_recording_bucket) and Start recording 409 (reason no_recording_bucket).
  AWS_EC2_METADATA_DISABLED=true
)
start edge "$edge_bin"
wait_for edge "http://$ops_addr/readyz"

# ---- portal ----------------------------------------------------------------------------
env_vars=(
  GOSSIP_TESTPORTAL_ENABLED=true
  GOSSIP_TESTPORTAL_INSECURE_DEV=true
  GOSSIP_TESTPORTAL_USERNAME="$portal_user"
  GOSSIP_TESTPORTAL_PASSWORD_FILE="$dir/secrets/portal_password"
  GOSSIP_TESTPORTAL_PUBLIC_URL="$portal_url"
  GOSSIP_TESTPORTAL_LISTEN_ADDR="$portal_addr"
  GOSSIP_TESTPORTAL_CONSUMER_ID=testportal
  GOSSIP_TESTPORTAL_EDGE_CONTROL_URL="http://$control_addr"
  GOSSIP_TESTPORTAL_EDGE_OPS_URL="http://$ops_addr"
  GOSSIP_TESTPORTAL_EDGE_TOKEN_FILE="$dir/secrets/edge_token"
  GOSSIP_TESTPORTAL_CALLBACK_SECRETS_FILE="$dir/secrets/callback_secrets"
  GOSSIP_TESTPORTAL_ADMIN_TOKEN_FILE="$dir/secrets/admin_token"
  GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES=+91
  GOSSIP_TESTPORTAL_DATA_DIR="$dir/portal-data"
  GOSSIP_TESTPORTAL_DEV_SIMTRUNK_HOOK="http://$hook_addr"
  GOSSIP_TESTPORTAL_CHECK_NUMBERS="$check_numbers"
  GOSSIP_TESTPORTAL_LOG_LEVEL=info
)
start portal "$portal_bin"
wait_for portal "$portal_url/healthz"

cat <<EOF

  GosSIP test portal (dev mode) is up.

    URL       $portal_url
    user      $portal_user
    password  $(cat "$dir/secrets/portal_password")

  Simulated trunk: SIP $trunk_ip:$trunk_port (udp and tcp), hook http://$hook_addr
  Edge: SIP $sip_addr, control http://$control_addr, ops http://$ops_addr
  Logs: $dir/simtrunk.log, edge.log and portal.log
        (the directory is removed on exit; TESTPORTAL_DEV_KEEP=1 keeps it)
  Numbers: see test/simtrunk/plan (+919990000001 answers with echo).

  Ctrl-C stops all three.

EOF

while alive; do
  sleep 1
done
exit 1
