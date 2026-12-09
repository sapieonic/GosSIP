# Operating GosSIP

How to run GosSIP in production on AWS: ports, security groups, the Elastic IP, kernel tuning,
restarts with drain, alerts, logs, secrets and capacity. Configuration variables are listed in
the [README](../README.md#configuration); metrics in [`metrics.md`](metrics.md).

GosSIP runs as **one instance** (ADR 0013) on one EC2 host with an Elastic IP, in Docker with
**host networking** (ADR 0012). See [`../deploy/docker-compose.yml`](../deploy/docker-compose.yml)
and [`../deploy/gossip.env.example`](../deploy/gossip.env.example).

## 1. Ports

| Purpose | Protocol / port | Bound to | Reached from |
|---|---|---|---|
| SIP signalling | UDP 5060 (`GOSSIP_SIP_UDP_PORT`) | `GOSSIP_BIND_IP` | trunk signalling IPs only |
| SIP signalling | TCP 5060 (`GOSSIP_SIP_TCP_PORT`) | `GOSSIP_BIND_IP` | trunk signalling IPs only |
| RTP and RTCP | UDP 10000–19999 (`GOSSIP_RTP_PORTS`; RTP on even ports, RTCP on the next odd port) | `GOSSIP_BIND_IP` | trunk media IPs |
| Control API | TCP 8080 (`GOSSIP_CONTROL_ADDR`) | private address only | consumers' services in the VPC |
| Ops: `/metrics`, `/healthz` | TCP 9090 (`GOSSIP_OPS_ADDR`) | private address only | Prometheus and operators in the VPC |

Outbound traffic from the host:

| To | Protocol / port | Why |
|---|---|---|
| Trunk signalling IPs | UDP/TCP, the trunk's port (usually 5060) | INVITE, OPTIONS, REGISTER |
| Trunk media IPs | UDP, the trunk's RTP range | RTP and RTCP |
| Consumers (private) | TCP 443 (or the port in their URLs) | callbacks, inbound offers, media WebSockets |
| S3 (`s3.<region>.amazonaws.com`) | TCP 443 | recording uploads (use an S3 gateway VPC endpoint) |
| DNS resolver | UDP/TCP 53 | trunk host names are resolved at `PUT /v1/trunks` |
| NTP (Amazon Time Sync, 169.254.169.123) | UDP 123 | signatures are checked within ±300 s |
| Instance metadata (IMDSv2) | TCP 80, 169.254.169.254 | AWS credentials for S3 from the instance role |

The control API and ops listeners refuse to start on a public address. Never put them behind a
public load balancer.

## 2. AWS security groups

Security groups are stateful, so replies to our own requests need no inbound rule. Keep the
GosSIP instance in its own security group.

**Inbound rules**

| Rule | Source | Notes |
|---|---|---|
| UDP 5060 | each trunk's signalling IP or CIDR (`/32` where possible) | the same list consumers put in `inbound_source_cidrs` and the trunk hosts' resolved addresses |
| TCP 5060 | same | only for trunks with `transport: tcp` |
| UDP 10000–19999 | each trunk's media IPs | see "RTP sources" below |
| TCP 8080 | security groups of Agency and voice-core | control API |
| TCP 9090 | Prometheus security group, bastion | metrics and /healthz |

**Outbound rules**: allow all, or tighten to the list in section 1.

**RTP sources.** Many trunks send media from addresses other than their signalling address,
sometimes from a wide pool. Ask each trunk for its media ranges and record them in the spike
checklist, then open UDP 10000–19999 to exactly those ranges. Opening the RTP range wider (even
`0.0.0.0/0`) does **not** make more trunks work: strict latching (ADR 0023) accepts media only
from the exact address and port in the trunk's SDP or, after four valid consecutive packets,
from a **trusted** IP: the SDP address's IP on another port, the trunk's pinned signalling
addresses, or the source IP of an inbound INVITE. Media from any other host is never latched,
inside or after the 5 s learning window, and is dropped and counted
(`sip_rtp_foreign_drops_total`). So a trunk whose media comes from a pool that is neither in
its SDP nor among its signalling addresses gets one-way audio whatever the security group says;
it needs a per-trunk media address list (not in v1, see section 11). A wider rule only lets more
hosts send packets that are then dropped, so keep it as narrow as the trunks allow and watch the
foreign-drop counter.

**SIP sources.** GosSIP also checks every SIP packet against the pushed trunk table and drops
unknown sources silently before parsing (`sip_unknown_source_drops_total`). The security group
is the first layer, the source filter the second. Do not open 5060 to the world "because the
edge drops it anyway": scanners then cost CPU and fill counters.

When a consumer adds a trunk, the operator must add its IPs to the security group **and** the
consumer must push the trunk. Keep a single list (for example in Terraform) per trunk.

## 3. Elastic IP, NAT and `GOSSIP_EXTERNAL_IP`

On EC2 the host only sees its private address; the Elastic IP is a 1:1 NAT in front of it. SIP
puts addresses inside messages, so GosSIP must write the public address itself:

* `GOSSIP_BIND_IP` = the instance's private address (for example `10.0.1.20`). All SIP and RTP
  sockets bind here. Do not use the EIP: it is not on any interface.
* `GOSSIP_EXTERNAL_IP` = the Elastic IP (for example `203.0.113.10`). It is written into Via
  `sent-by`, Contact, SDP `o=` and `c=`, and REGISTER Contact. It must be a public IPv4
  address (the edge is IPv4-only): start-up refuses IPv6 and loopback, private, link-local and
  shared (CGNAT, `100.64.0.0/10`) addresses. `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true` lifts the
  public-address check for local development and tests only; never set it in production (a
  warning is logged at start-up, as for `GOSSIP_ALLOW_INSECURE_URLS`).
* Two more development-only switches relax the address guards for a laptop or lab setup, and
  start-up refuses each of them (exit code 2) unless `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true` is
  also set, so a production configuration cannot turn them on:
  `GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS=true` accepts loopback and private (RFC 1918, CGNAT, ULA)
  trunk hosts, inbound source CIDRs and trunk media addresses (the edge's own addresses,
  link-local and multicast stay refused, so a simulated trunk on the same machine must use
  another loopback address such as `127.0.0.2`); `GOSSIP_ALLOW_LOOPBACK_CONSUMER_HOSTS=true` lets
  callbacks, inbound offers and media WebSockets connect to a consumer on loopback (private
  consumer addresses are always allowed). Each logs a warning at start-up.
* GosSIP replies to the source address and port of each request (rport behaviour), never to a
  private address found in a Via or Contact.
* Give trunk providers the EIP for their allowlists. If the EIP changes, update
  `GOSSIP_EXTERNAL_IP`, restart (with drain), and tell every trunk provider.
* Use host networking only. Docker's bridge network would add a second NAT and would need ten
  thousand published UDP ports.
* No STUN, ICE or SIP ALG is needed. If anything between the host and the internet rewrites SIP
  (an "ALG" on a firewall), turn it off.

Check after a deploy: place a test call and capture the INVITE with `sngrep` on the host. Via,
Contact and `c=` must show the EIP; the trunk's 200 OK must reach us; RTP must flow both ways
(see [`spike-checklist.md`](spike-checklist.md)).

## 4. Host tuning

RTP is many small UDP packets: 50 packets per second per call and direction. Under bursts the
default socket buffers can overflow and packets are lost before GosSIP reads them. GosSIP uses
the kernel's default buffer sizes today, so raise the **defaults** as well as the maxima. In
`/etc/sysctl.d/90-gossip.conf`:

```
# Socket buffers (defaults apply to every RTP socket).
net.core.rmem_default = 1048576
net.core.wmem_default = 1048576
net.core.rmem_max = 8388608
net.core.wmem_max = 8388608
# Queue between the NIC and the sockets.
net.core.netdev_max_backlog = 10000
# Keep ephemeral ports (outbound TCP to consumers and S3) out of the RTP range.
net.ipv4.ip_local_port_range = 32768 60999
```

Apply with `sysctl --system`. Watch for drops with `netstat -su` (`receive buffer errors`) or
`cat /proc/net/snmp | grep Udp:` (`RcvbufErrors`).

Other host settings:

* File descriptors: two UDP sockets per call plus TCP and WebSockets. The compose file sets
  `nofile` to 65536.
* Clock: keep chrony on Amazon Time Sync. Consumers reject signatures more than 300 s off.
* Disk: the spool needs room for the recording backlog (section 9). Put Docker's volume
  directory on a volume with free-space alarms.
* Use a current kernel and an instance type with enhanced networking (ENA).

## 5. Drain and restart

GosSIP keeps trunks, DIDs, calls and idempotency keys in memory only. A restart loses them, and
a new **boot id** (`boot_…`) tells consumers to push trunks and DIDs again (ADR 0003). Drain
makes planned restarts safe for live calls (ADR 0013).

While draining:

* `POST /v1/calls` gets `503 draining` with `Retry-After` (seconds to the deadline).
* New inbound INVITEs get `503` with `Retry-After`; no offer is sent. Trunks with a second route
  may fail over.
* Live calls continue. At the deadline (default `GOSSIP_DRAIN_DEADLINE=600s`) the edge ends what
  is left: answered calls get BYE, ringing ones CANCEL, both with
  `Reason: Q.850;cause=41;text="system_shutdown"`. Consumers get `hangup` with
  `reason: system_shutdown`.
* `GET /v1/health` shows `"status": "draining"` and the drain status with `active_calls`.
* Drain cannot be undone. Only a restart ends it.

### Planned restart (deploy)

1. Pick a quiet time. Inbound callers are refused while draining.
2. Start the drain (admin token, from inside the VPC):

   ```sh
   curl -sS -X POST "http://10.0.1.20:8080/v1/admin/drain" \
     -H "Authorization: Bearer $GOSSIP_ADMIN_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"deadline_s": 600}'
   ```

   Calling it again replaces the deadline (for example `{"deadline_s": 60}` to hurry up).
3. Watch the live calls fall:

   ```sh
   curl -sS "http://10.0.1.20:8080/v1/health" -H "Authorization: Bearer $GOSSIP_ADMIN_TOKEN" | jq .drain
   ```

   or `sum(sip_calls_active)` in Prometheus.
4. When `active_calls` is 0 (or the deadline has passed), stop the container:
   `docker compose -f deploy/docker-compose.yml stop`. SIGTERM on an edge that is already
   draining keeps the current deadline when it is sooner than `GOSSIP_DRAIN_DEADLINE` from
   now, and otherwise shortens it to that, so a long admin drain (`deadline_s` up to 86400)
   never outlives the container's stop grace period. It exits once the calls are gone.
   A drain started through the API never stops the process by itself; always finish with
   SIGTERM.
5. Start the new version: `docker compose -f deploy/docker-compose.yml up -d`.
6. Check `GET /v1/health`: new `boot_id`, `status: ok`. Within a minute consumers should have
   pushed their trunks and DIDs; with the admin token every trunk should be listed, `state: up`,
   and `registration_state: registered` for registering trunks.

You can also skip step 2: `docker compose stop` sends SIGTERM, which starts the same drain with
`GOSSIP_DRAIN_DEADLINE`. `stop_grace_period` in the compose file (12 minutes) must stay longer
than the whole shutdown, or Docker will kill the process (SIGKILL) and cut live calls without
callbacks; answered ones are only ended (BYE, `hangup` with `edge_restart`) at the next start,
from the crash-recovery journal ("Unplanned restart" below). On SIGTERM the edge:

1. drains with `GOSSIP_DRAIN_DEADLINE` (or the sooner deadline of a drain already running) and
   waits for the live calls, at most until that deadline plus 40 s for the BYE/CANCEL
   transactions of the calls ended with `system_shutdown`;
2. if calls are still live then, ends them itself (BYE, CANCEL or reject, `system_shutdown`)
   and waits up to 5 s more for those transactions and their `hangup`/`inbound-status`
   callbacks, before it closes the SIP layer;
3. lets recording uploads in flight finish for up to 10 s (the rest stays in the spool and is
   uploaded after the restart);
4. flushes queued callbacks for up to `GOSSIP_SHUTDOWN_CALLBACK_FLUSH` (default 30 s);
5. shuts the HTTP servers down (up to 5 s).

With the defaults that is at most 600 + 40 + 5 + 10 + 30 + 5 s = 11.5 minutes; raise
`stop_grace_period` with `GOSSIP_DRAIN_DEADLINE` or `GOSSIP_SHUTDOWN_CALLBACK_FLUSH`.

A second SIGTERM (or Ctrl-C) while the edge drains is ignored: the drain runs to its end. Only
SIGKILL cuts it short (see "Unplanned restart" below for what that loses).

Exit codes: `0` clean stop; `1` the edge could not start, for example a listening address
already in use (logged at error level as `cannot build the service` or `cannot start the
service`, naming the address); `2` invalid configuration (one line per problem on stderr, each
naming the variable; nothing is logged to stdout); `3` the shutdown was not clean: callbacks
were dropped (logged as `callbacks dropped at shutdown`) or calls were still live (logged as
`unclean shutdown`). Alert on a `3`.

**Known limitation: callbacks are not persisted.** `hangup`, `inbound-status` and the other
call callbacks live in memory only. Any still queued or being retried when the flush budget
runs out (for example because a consumer's endpoint is down during the restart) are dropped
and never retried. The edge then logs, at error level and once per consumer,
`callbacks dropped at shutdown` with the count per event, and counts them in
`sip_callbacks_dropped_total{reason="shutdown"}` (or `reason="closed"` for one emitted after
the flush). Call state is not kept across the restart either, so `GET /v1/calls/{id}` cannot
fill the gap afterwards: consumers must time calls out on their side. `recording` callbacks
are the exception: they stay in the spool and are re-emitted after the restart.

The code has a pluggable outbox for these callbacks (`callbacks.Store`, wired through
`app.Options.CallbackStore`, ADR 0028): a durable store would keep them across the restart
and the next start would re-send them with the same `event_id` and `sequence`. Only the
in-memory default (`NopStore`) ships, and no configuration variable selects a store, so the
limitation above stands until a durable implementation (file, Redis, SQL) is added.

Between the restart and the consumers' re-push, dials to unknown trunks get `404 not_found` and
inbound INVITEs for unknown DIDs get 404. Keep this window short: consumers should poll
`GET /v1/health` every few seconds and re-push as soon as the boot id changes
([`consumer-guide.md`](consumer-guide.md#5-push-trunks-and-dids-on-every-new-boot-id)).

### Post-deploy smoke check

`gossip-smoke` (`cmd/gossip-smoke`, built by `make build` into `bin/gossip-smoke` and shipped in
the image as `/usr/local/bin/gossip-smoke`) checks a running edge from the outside right after a
deploy. It needs only HTTP access to the control and ops addresses: run it on the host, inside
the VPC, or in the container (`docker exec`; the image has no shell, curl or jq). It reads a
consumer token from `$GOSSIP_SMOKE_TOKEN` or `-token-file`, and optionally the admin token from
`$GOSSIP_SMOKE_ADMIN_TOKEN` or `-admin-token-file` (to see every consumer's trunks); tokens are
never taken from flags, so they do not show in the process list, and never printed.

```sh
docker exec -e GOSSIP_SMOKE_TOKEN="$AGENCY_TOKEN" gossip gossip-smoke \
  -control http://10.0.1.20:8080 -ops http://10.0.1.20:9090 \
  -previous-boot-id boot_01J...   # the boot id before the deploy (GET /v1/health)
  -expect-version v1.4.2 -expect-trunks vobiz-mumbai-1,vobiz-mumbai-2
```

Checks, in order, each with its own exit code (the run exits with the first failure's code;
every check still runs and is reported):

| Check | Passes when | Exit code on failure |
|---|---|---|
| `health` | `GET /v1/health` answers 200 with `status: ok`, a `boot_…` id equal to `X-Gossip-Boot-Id`, `draining: false`; the version matches `-expect-version` and the boot id differs from `-previous-boot-id` when given | 10 |
| `ops` | `GET /healthz` is 200 and `GET /metrics` exports the families in `-metrics` (default `sip_drain_state`, `sip_recording_spool_files`, `sip_recording_spool_bytes`, which exist from start-up) | 11 |
| `auth` | `GET /v1/trunks` without a token and with a wrong token get `401 unauthorized`, with the consumer token 200 (and the admin token is accepted on `/v1/health` when given) | 12 |
| `trunks` | the consumer's trunks (all trunks with the admin token) are listed with `state`, `registration_state` and active channels; fails when one is `down`, a registration `failed`, or an `-expect-trunks` id is missing (the consumer has not re-pushed after the new boot id). `unknown` (no probe yet) passes. `-allow-trunk-down` reports without failing | 13 |
| `call` | only with `-call-to`: one real outbound call to that number on `-call-trunk`, streaming to `-call-stream-url`, from `-call-from`; it must be answered within `-call-timeout` (60 s), is held `-call-hold` (5 s), hung up with `DELETE` and must end `completed` | 14 |

Exit code 0 means every check passed; 2 is a usage error (bad flags, no token). Text output is
one `PASS`/`FAIL` line per check; `-json` prints one report (`ok`, `exit_code`, `boot_id`,
`version`, and `checks` with `name`, `ok`, `exit_code`, `detail` and `data`, for example each
trunk's state or the test call's id and outcome) for a deploy pipeline.

The test call is a real call: it costs money, rings a real phone and sends the consumer its
callbacks (`client_ref: "gossip-smoke"`) and a media WebSocket to the stream URL. Agree the
number and the stream URL with the consumer team (a test endpoint that accepts the stream);
the call carries `max_duration_s` so the edge ends it even if the checker dies half-way.

The checker itself is tested against the real binary in `test/smoke` (`make smoke`).

### Unplanned restart (crash, host failure)

A crash (SIGKILL, OOM kill, panic, host failure) cannot end live calls itself: no BYE leaves,
and the carrier would keep an answered leg up (and billing) until its own timers end it, which
without session timers can take hours. GosSIP therefore keeps a **crash-recovery journal** of
answered calls (ADR 0030, `GOSSIP_DIALOG_JOURNAL`, on by default): when a call is answered
(outbound: our ACK of the 200; inbound: the caller's ACK) it writes
`<spool>/journal/<call_id>.json` (mode `0600`, written atomically with fsync, off the call's hot
path) with what is needed to send a BYE later and to tell the consumer, and deletes it when the
call ends normally. At the next start, **before** the control API serves and before the
recording uploader resumes, the edge:

1. logs `recovering calls a previous run left answered` with the count;
2. sends each call a BYE with `Reason: Q.850;cause=41;text="edge_restart"` to the trunk address
   the call used, over its transport (up to 3 attempts of 2 s each, 32 calls at a time; the
   addresses are let through the SIP source filter for this, as no trunk is pushed yet). A
   `481` means the carrier had already ended the leg;
3. sends the consumer the call's `hangup` (outbound) or `inbound-status` (inbound) with
   `status: completed`, `reason: edge_restart`, `ended_by: system`, `ended_at` = the restart
   time (so `talk_ms`/`duration_s` include the downtime and are approximate), and
   `recording_pending: true` when the spool holds the call's recording, whose `recording`
   callback then follows with the next `sequence`. `GET /v1/calls/{id}` returns the outcome;
4. deletes the journal entry, and logs `recovered calls of the previous run` with `bye_ok`,
   `bye_refused`, `bye_failed` and `recordings_pending`. The whole recovery is bounded to 30 s;
   entries not reached stay for the next start. A `bye_failed` call may still be up at the
   carrier: check it with the carrier if it matters.

Limits:

* Only **answered** calls are journaled. Calls still ringing at the crash get no callback (the
  carrier's own INVITE timers end them); consumers should still time calls out on their side.
* A crash in the short window between the 200 OK and the journal write (the write is queued,
  then one fsync, about a millisecond) still orphans that leg.
* The spool must **survive the restart**: keep `GOSSIP_SPOOL_DIR` on a persistent volume (the
  compose file's `spool` volume), not on the container's own filesystem or a `tmpfs`. A host
  replaced with an empty disk recovers nothing.
* Refreshes that changed the carrier's Contact after the answer are not journaled: the BYE uses
  the Contact as it was at answer time (it always goes to the same pinned address). A BYE is
  never answered with digest credentials (the journal holds none); a carrier that challenges it
  shows up as `bye_failed`.
* If the restart happens long after the crash, the carrier has usually ended the leg already
  (`bye_refused`), and the consumer gets the `hangup` late.
* With `GOSSIP_DIALOG_JOURNAL=false` nothing new is journaled, but entries an earlier run left
  are still recovered at start-up.

Corrupt entries (a torn write, a disk error) are renamed to `<name>.corrupt`, logged at error
level and not recovered; delete them once looked at. The journal holds call ids, numbers and
callback URLs (which may carry consumer tokens): treat it like the rest of the spool.

Recordings already in the spool are uploaded after the restart (start-up scan), with their
`recording` callbacks. Idempotency keys are lost, so a consumer retry after a restart may dial
again.

## 6. Alerts

Metric names follow the brief and every metric has a `consumer` label. The authoritative list,
with types and labels, is generated into [`metrics.md`](metrics.md); adjust the queries below if
a name or label differs there. Thresholds are starting points: tune them after a few weeks.

| Alert | PromQL (starting point) | For | Severity | What to do |
|---|---|---|---|---|
| GosSIP down | `up{job="gossip"} == 0` | 1m | page | Check the container and host. Consumers cannot dial. |
| Trunk down | `sip_trunk_up == 0` | 2m | page if the consumer has no other trunk | Three OPTIONS probes failed; dials to it get `503 trunk_down`. Check the trunk's status page, the security group and `sngrep` for OPTIONS replies. |
| Register failures | `increase(sip_register_failures_total[15m]) > 3` | 0m | warn | Wrong credentials or realm (auth failures retry only every 10 min), or the registrar is down. Inbound calls on that trunk may stop. |
| Unknown-source drop spike | `sum(rate(sip_unknown_source_drops_total[5m])) > 20 and sum(rate(sip_unknown_source_drops_total[5m])) > 5 * sum(rate(sip_unknown_source_drops_total[1d]))` | 10m | warn | A scan or flood, or a trunk sending from an address nobody pushed. Compare source IPs in `sngrep`/`tcpdump` with the trunk's real IPs. |
| RTP loss | `sum by (consumer) (rate(sip_rtp_packets_lost_total[5m])) / (50 * sum by (consumer) (sip_calls_active)) > 0.02` | 10m | warn | More than about 2 % of expected packets lost (50 packets/s per active call). Check host UDP drops (`RcvbufErrors`), network, the trunk. |
| RTP jitter | `histogram_quantile(0.95, sum by (le, consumer) (rate(sip_rtp_jitter_seconds_bucket[5m]))) > 0.06` | 10m | warn | Jitter above the 60 ms buffer: audio will break up. Usually the trunk's network. |
| Media WebSocket drops | `sum by (consumer, direction) (rate(sip_media_ws_dropped_frames_total[5m])) > 5` | 5m | warn | `to_consumer`: the consumer reads its socket too slowly, or sockets drop and calls bridge on without one while reconnecting. `to_trunk`: the consumer sends more than 2 s ahead of real time. |
| Media WebSocket reconnects failing | `sum by (consumer) (rate(sip_media_ws_reconnects_total{result="failed"}[10m])) > 0` | 10m | warn | Sockets drop mid-call and the consumer does not accept a new one within `GOSSIP_STREAM_RECONNECT_WINDOW`: calls end `stream_lost`. A high `result="ok"` rate means the consumer's sockets are unstable (restarts, load balancer idle timeouts). |
| Recording upload failures | `increase(sip_recording_upload_failures_total[30m]) > 0` | 0m | warn; page after 2h | S3 permissions (IAM role, bucket policy, KMS key), the VPC endpoint, or the bucket name. Uploads retry from the spool until `GOSSIP_RECORDING_MAX_SPOOL_AGE`. |
| Spool backlog | `sum(sip_recording_spool_bytes) > 5e9` (set to about a quarter of the spool volume) | 30m | warn; page if it keeps growing for 2h | Recordings are waiting for upload (per consumer: `sum by (consumer) (sip_recording_spool_bytes)`, files in `sip_recording_spool_files`). Usually the upload failures above; otherwise S3 is slow or the uplink is saturated. Items that stay past `GOSSIP_RECORDING_MAX_SPOOL_AGE` are given up (next row). |
| Recordings given up | `increase(sip_recording_give_ups_total[1h]) > 0` | 0m | page | A recording was abandoned: its upload failed for `GOSSIP_RECORDING_MAX_SPOOL_AGE`, or its audio was lost. The consumer got a `recording` callback with `status: failed`. Fix the cause (as for upload failures, or the disk), then follow the `failed/` runbook below. |
| Spool disk filling | `node_filesystem_avail_bytes{mountpoint="/var/lib/docker"} / node_filesystem_size_bytes{mountpoint="/var/lib/docker"} < 0.2` (node_exporter) | 15m | page below 10 % | Uploads are failing (see above) or the disk is too small. Never delete `.wav` files by hand without their `.json`. |
| Global channels near ceiling | `sum(sip_calls_active) > 0.85 * <GOSSIP_GLOBAL_CHANNELS>` | 5m | warn | New calls will get `503 capacity_exceeded`. Raise the ceiling (and the RTP range) or add capacity. |
| Consumer near its maximum | `sum by (consumer) (sip_calls_active) > 0.9 * <consumer MAX_CHANNELS>` | 5m | info | The consumer will get `429 quota_exceeded`. Write the ceilings as recording rules so the query needs no constants. |
| Calls refused for capacity | `sum by (consumer, result) (rate(sip_invites_total{result=~"quota_exceeded\|capacity_exceeded\|trunk_down"}[5m])) > 0` (if `result` carries local refusals) | 5m | warn | Consumers are hitting limits. |
| Carrier failures | `sum by (consumer) (rate(sip_final_responses_total{code=~"5.."}[10m])) / sum by (consumer) (rate(sip_invites_total{direction="outbound"}[10m])) > 0.2` | 10m | warn | The trunk is congested or refusing calls (`carrier_congestion`). |
| Callback failures | `sum by (consumer, reason) (rate(sip_callbacks_dropped_total[5m])) > 0` | 10m | warn | `http_4xx` usually means a signing secret mismatch (consumer answers 401). Otherwise the consumer is down. |
| Codec rejections | `increase(sip_codec_rejections_total[1h]) > 0` | 0m | info | A trunk offered or accepted no G.711. |
| Foreign RTP | `sum(rate(sip_rtp_foreign_drops_total[5m])) > 10` | 10m | info | RTP from unlatched sources: a trunk moving media without a re-INVITE, or RTP bleed attempts. |

## 7. Logs

GosSIP writes JSON lines (`log/slog`) to standard output; Docker keeps them with rotation
(`json-file`, 5 × 50 MB in the compose file). Ship them to CloudWatch Logs or Loki with your
usual agent. `GOSSIP_LOG_LEVEL` sets the minimum level (`info` in production; `debug` is very
verbose and may include SIP traces).

Every line has `time`, `level` and `msg`. Fields to search on (the call-session code is still being finished, so check a live log before you build dashboards on them):

| Field | Where |
|---|---|
| `call_id` | every line about a call (`call_…`, the id consumers see) |
| `consumer` | every line about a call, trunk or DID |
| `trunk` | the trunk id on trunk registry, OPTIONS prober and REGISTER lines |
| `trunk_id` | the trunk id on call lines (session, inbound), matching the API field name |
| `sip_call_id` | SIP-level lines; matches the `Call-ID` header in `sngrep` |
| `request_id` | control API lines; also returned as `X-Request-Id` |
| `external_ip`, `sip_udp_port`, `sip_tcp_port`, `control_addr`, `consumers` | the `starting` line |
| `error` | the failure, on every warning or error line that has one |

Secrets (tokens, callback secrets, trunk passwords) never appear in logs: they are a type that
logs as `[REDACTED]`. Logs still contain telephone numbers and IP addresses, which are personal
data: limit who can read them and how long they are kept.

To follow one call: find its `call_id` in the consumer's records, search the logs for it, take
the `sip_call_id`, and look that up in `sngrep` or a pcap.

## 8. Secrets

| Secret | Where it lives | Rotation |
|---|---|---|
| Admin token (`GOSSIP_ADMIN_TOKEN`) | environment, from your secret store | change and restart (with drain) |
| Consumer control tokens (`…_TOKENS`) | environment | list old and new (two values), restart, let the consumer switch, remove the old one, restart |
| Callback secrets (`…_CALLBACK_SECRETS`) | environment | as in [`api/signing.md`](../api/signing.md) §7: add the new secret next to the old, consumer deploys it, remove the old |
| Trunk digest passwords | GosSIP memory only, pushed by consumers | consumers re-push the trunk |
| AWS credentials | instance role (IMDSv2), never in the environment | automatic |

Rules:

* Keep the real `gossip.env` out of git (the repository ignores `.env` files; only
  `gossip.env.example` with placeholders is committed). Render it at deploy time from AWS
  Secrets Manager or SSM Parameter Store, owned by root, mode `0600`.
* Every token and secret must be at least 32 characters, printable ASCII, no spaces, and every
  token must be unique (start-up refuses duplicates). Generate them with
  `openssl rand -hex 24` (48 characters).
* The instance role needs `s3:PutObject` (and `s3:GetObject` for presigned recording URLs) on
  each consumer's `bucket/prefix*`, plus `kms:GenerateDataKey` and `kms:Decrypt` if a bucket
  uses SSE-KMS. Each consumer's bucket policy must allow the role.
* With host networking the container reaches IMDSv2 with the default hop limit of 1.
* The recording spool holds secrets too: each `<call_id>.json` (and each crash-recovery journal
  entry in `journal/`) stores the call's callback URLs, which may carry a consumer's token in
  their query string. GosSIP creates spool files with
  mode `0600` in `0750` directories; keep the spool volume (and its backups, and anything
  copied out of `failed/`) as private as `gossip.env`.

DID ownership: operators do not assign number ranges to consumers (ADR 0002, update). Each
consumer claims the numbers it owns with `PUT /v1/dids/{number}`; the edge only enforces that a
number has exactly one owner at a time (the first claim wins, another consumer gets
`409 did_owned_by_other_consumer`) and caps each consumer at `GOSSIP_CONSUMER_<ID>_MAX_DIDS`.
A dispute over a number is settled between the consumers: the holder deletes its DID, then the
other claims it.

## 9. Capacity notes

These are estimates; confirm them with a SIPp load test before sizing production.

| Item | Per call | Notes |
|---|---|---|
| RTP ports | 2 (even RTP, odd RTCP) | 10000–19999 gives 5000 pairs; start-up refuses a range smaller than `GOSSIP_GLOBAL_CHANNELS` pairs |
| Trunk bandwidth | about 80 kbit/s each way | G.711 at 20 ms: 50 × (160 + 40 bytes of RTP/UDP/IP headers) |
| WebSocket bandwidth | about 110 kbit/s each way | JSON + base64 of 160 bytes, 50 frames/s, plus TLS |
| Packets | 100/s in, 100/s out | trunk and consumer side together, before TLS |
| Goroutines | about 7 | actor, RTP reader, pacer, WS reader, writer, pinger, callbacks |
| Recording | about 0.96 MB per minute | stereo 16-bit PCM, 8 kHz |

Examples:

* 200 concurrent calls: about 16 Mbit/s each way to trunks, 22 Mbit/s each way to consumers,
  40 000 packets per second through the host. A compute-optimised `large` instance with ENA
  should be enough; CPU is mostly syscalls and TLS, not media.
* Spool: if 100 recorded calls are live and S3 is unreachable for an hour, the backlog is about
  100 × 60 × 0.96 MB ≈ 5.8 GB. Size the disk for the longest S3 outage you want to survive.
* Channel ceilings: `GOSSIP_GLOBAL_CHANNELS` ≥ Σ reserved channels; trunk `max_channels` should
  match what the provider sold you.
* CPS: set each consumer's `CPS` and each trunk's `cps` to what the provider allows. Dials
  above the budget wait up to 1 s, then get `429 quota_exceeded` or `503 capacity_exceeded`.

### Recording spool and `failed/`

The spool (`GOSSIP_SPOOL_DIR`) holds, per recording, `<call_id>.wav` (the audio,
until it is uploaded) and `<call_id>.json` (its metadata, until its `recording` callback is
settled). Never delete one without the other while GosSIP runs. Recordings that GosSIP gave up
on end up in `<spool>/failed/`; they are counted by `sip_recording_give_ups_total` and the
consumer has already received a `recording` callback with `status: failed` (`failure_reason`
`upload_gave_up`, `audio_lost` or `spool_error`). Nothing in `failed/` is retried or deleted
automatically. Runbook for an alert or a non-empty `failed/`:

1. Find the cause in the logs: search for the `call_id` (`giving up`, `audio file missing`,
   `could not complete the recording file`). For `upload_gave_up`, fix S3 access first (see the
   upload-failures alert); for `audio_lost`, check the disk (full, read-only, I/O errors).
2. Each `failed/<call_id>.json` names the consumer, bucket, region and key, and `last_error`.
   A `failed/<call_id>.wav` next to it is the audio as recorded. If the consumer still wants
   it, copy it to the bucket and key by hand (`aws s3 cp … --checksum-algorithm SHA256`) and
   tell the consumer: GosSIP will not send another callback for it.
3. Files in `failed/` may be copied for that, but treat them as sensitive (call audio, and
   callback URLs that may carry tokens, see section 8). Delete them once handled: a `.json`
   with state `failed` in the spool root (not in `failed/`) is still waiting for its callback
   and must be left alone.
4. Items with unreadable metadata are also moved to `failed/` at start-up (logged); they could
   not be reported to the consumer.

### Load smoke

`make load` runs `test/load` (build tag `load`, skipped without `sipp` on PATH; install
`sip-tester`). It starts an edge in-process on 127.0.0.1 with a fake consumer that echoes
media, and drives it with SIPp 3.7:

* **Outbound**: SIPp is the trunk (`testdata/uas.xml`: 180, 200 with PCMA after 100 ms, RTP
  echo, waits for BYE). The test POSTs `/v1/calls` at a fixed rate, holds each answered call,
  then DELETEs it.
* **Inbound**: SIPp is the carrier (`testdata/uac.xml`) calling a DID at a fixed rate and
  hanging up after the hold; the consumer streams every offer.

Each run checks that every dial got 201 and every call ended `completed` (outbound
`ended_by: local`, inbound `remote`), that the fake consumer saw no signature or ordering
violation, that SIPp exited 0, that `sip_calls_active` returned to 0, that every RTP port is
free again and that no goroutine leaked. Tune it with `GOSSIP_LOAD_CALLS` (200),
`GOSSIP_LOAD_INBOUND_CALLS` (100), `GOSSIP_LOAD_CPS` (20) and `GOSSIP_LOAD_HOLD` (2s).

Reference figures (4 vCPU dev container, loopback, so no network latency):

| Profile | Result | POST → 201 p50 / p95 | POST → answer callback p50 / p95 |
|---|---|---|---|
| 200 outbound calls, 20 CPS, 2 s hold | 200/200, 0 RTP loss | 1.4 ms / 2.2 ms | 106 ms / 109 ms (100 ms is SIPp's ring) |
| 1000 outbound calls, 100 CPS (~210 concurrent) | 1000/1000 | 1.3 ms / 66 ms | 108 ms / 175 ms |
| 100 inbound calls, 20 CPS | 100/100 | offer → WebSocket start 1.2 ms / 4 ms | |
| 500 inbound calls, 100 CPS | 500/500 | offer → WebSocket start 1.5 ms / 4 ms | |

A second instance needs shared state first; see [`architecture.md`](architecture.md#9-state-and-what-a-second-instance-would-need).

## 10. Inbound fallback clips

A DID may name a `fallback_clip_id`. When the owning consumer gives no valid answer to the
inbound offer in time (timeout, non-2xx, invalid or unsigned answer), GosSIP answers the call,
plays the clip once and hangs up (`inbound-status`: `completed` / `fallback_played`). Without a
clip the caller gets 480 (`no_answer` / `offer_timeout`).

* Location: `<GOSSIP_CLIPS_DIR>/<clip_id>.wav`, where `clip_id` matches
  `^[a-z0-9][a-z0-9_-]{0,63}$`. Other files are ignored. No `GOSSIP_CLIPS_DIR` disables clips.
* Format: WAV, **mono, 8000 Hz**, either G.711 **A-law** (format tag 6, 8-bit) or linear
  **PCM 16-bit little-endian** (format tag 1; encoded to A-law at load). At most **60 s**.
  For example: `sox in.wav -r 8000 -c 1 -e a-law clip_id.wav`.
* Clips are read and checked once at start-up and kept in memory; a malformed clip stops the
  start with an error naming the file. Add or change clips with a restart (drain first).
* `PUT /v1/dids/{number}` refuses an unknown `fallback_clip_id` with 400 `invalid_request`.

## 11. Known SIP limitations

Behaviours GosSIP does not support in v1. None has been seen on the target trunks; the spike
checklist (section 3) says what to record. If a trunk needs one, write an ADR.

* **No strict routing.** Record-Route entries without `;lr` (RFC 2543 strict routers) are not
  supported; in-dialog requests are always loose-routed (RFC 3261 §16.12).
* **No failover to a trunk's second address.** A trunk host that resolves to several public
  addresses is pinned to all of them, and all are accepted as signalling and media sources, but
  INVITEs, OPTIONS and REGISTERs go to the first address only. A timeout or 503 there is not
  retried on the next address; the call fails with its normal mapping.
* **`a=rtcp` is ignored.** RTCP is sent to the RTP port + 1 until an SR/RR from the latched SSRC
  shows where the trunk's RTCP really comes from (ADR 0023). RTCP is informational only; nothing
  breaks if it is lost.
* **No `rport`.** Our Via carries no `rport` parameter (RFC 3581). With host networking and a
  1:1 Elastic IP (section 3) our source port is the Via port, so replies arrive either way.
* **No per-trunk media address list.** Media is only latched from the trusted addresses listed
  in section 2 ("RTP sources").
* **In-dialog challenges are answered once.** A BYE, re-INVITE or UPDATE that the trunk
  challenges (401/407) is sent again once with credentials; a second challenge, `stale=true`
  included, is not answered and the request fails. Only the initial INVITE answers a
  `stale=true` challenge once more with the new nonce.

## 12. SIP transport and session timers

**UDP message size.** SIP messages up to about 64 KB are sent over UDP; anything above the
path MTU (about 1500 bytes) leaves the host as IP fragments. This lets the edge answer large
INVITEs (long Via/Record-Route chains, big SDP) instead of failing them. A carrier or firewall
that drops IP fragments will lose such messages; push that trunk with `transport: tcp`.

**SIP over TCP.** Connections are bounded so a client cannot exhaust file descriptors:

| Variable | Default | Effect |
|---|---|---|
| `GOSSIP_SIP_TCP_IDLE_TIMEOUT` | `10m` | a connection, accepted or dialled, with nothing received for this long is closed |
| `GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT` | `30s` | an accepted connection that has not sent a complete SIP message by then is closed |
| `GOSSIP_SIP_TCP_MAX_CONNS_PER_IP` | `32` | more connections from one source IP are closed at accept |
| `GOSSIP_SIP_TCP_MAX_CONNS` | `4096` | more connections in total are closed at accept |

Connections refused by the caps are counted in
`sip_unknown_source_drops_total{transport="tcp",reason="too_many_connections"}`; a steady rate
from a trunk IP means the trunk opens more parallel connections than allowed (raise the per-IP
cap) or leaks them. Requests of a live dialog take no rate-limit token, so a flood from a
spoofed trunk address cannot cut its live calls (ADR 0007).

**Inbound TCP calls do not depend on the INVITE's connection.** Some SBCs close the connection
after the INVITE transaction. The call stays up: requests we send in the dialog (BYE,
re-INVITE, UPDATE) use the caller's connection while it is open and otherwise open a new one to
the caller's source IP at its Contact port (5060 when the Contact has none). Open TCP 5060
outbound to those addresses (section 1). Outbound TCP calls still end if their connection
fails.

**Session timers (ADR 0024, RFC 4028).** Outbound INVITEs ask the trunk to refresh
(`Session-Expires: 1800;refresher=uas`, `Min-SE: 90`). For every request from the trunk (the
initial INVITE and later re-INVITEs and UPDATEs) RFC 4028 §9 applies: a trunk that does not list
`timer` in `Supported` gets no `Require: timer` and `refresher=uas`, so the edge refreshes at
half the interval (UPDATE if the trunk allows it, else re-INVITE, same SDP); a refresh without
`Session-Expires` keeps the running timer and the edge echoes it in its 2xx. A call whose
refresh fails, or that is not refreshed in time, ends `completed` / `session_expired`.

