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
callbacks. On SIGTERM the edge:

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

Live calls are lost and consumers get no `hangup` for them; they should time calls out on their
side. Recordings already in the spool are uploaded after the restart (start-up scan), with their
`recording` callbacks. Idempotency keys are lost, so a consumer retry after a restart may dial
again.

What a crash does to the calls that were live (`test/e2e/chaos_crash_test.go:TestChaosCrashRestart`
SIGKILLs an edge process mid-call and checks each point):

* **Recordings** of those calls are repaired from the half-written file and uploaded, and their
  `recording` callback is sent **without a `hangup` before it** (its schema says it always follows
  the hangup; that does not hold across a crash).
* **Trunk legs are orphaned.** The edge keeps no dialog state across a restart, so it cannot send
  BYE for them, and the carrier keeps the leg up (and bills it) until one of its own timers fires:
  * a trunk that made the edge the session-timer refresher BYEs when the refresh is overdue (at
    most the negotiated `Session-Expires`);
  * a trunk that refreshes itself (our outbound INVITEs ask for `Session-Expires: 1800;refresher=uas`)
    sends its refresh at the latest after 900 s, gets 481 once the consumer has re-pushed the trunk
    (before that it is dropped as an unknown source and times out), and should then end the leg;
  * a trunk without session timers relies on its RTP inactivity timer (the edge's RTP ports are
    closed, so no media flows) or its maximum call duration, which may be hours.
  The BYE a carrier sends for such a leg is answered 481 (or dropped until the trunk is re-pushed).
  Watch the carrier's CDRs after a crash. Mitigation, not implemented: persist each confirmed
  dialog's Call-ID, tags, route set, remote target and CSeq next to the spool and BYE them all at
  start-up.
* **Pending call callbacks** are lost unless a durable `callbacks.Store` is wired in (above); with
  one, they are re-sent with their original `event_id` and `sequence`.

## 6. Alerts

The alerts are shipped as a Prometheus rules file,
[`deploy/prometheus/gossip-alerts.yml`](../deploy/prometheus/gossip-alerts.yml): load it with
`rule_files`, name the scrape job of the ops address `gossip`, and run node_exporter on the host
for the host rows. The table below repeats each rule. Every metric and label they use is in
[`metrics.md`](metrics.md) (generated from the code), and `TestAlertRulesUseRealMetrics`
(`go test ./internal/telemetry -run TestAlertRules`, part of the default suite) fails when a rule
reads a metric or label the code does not expose, when a rule is missing from this table, or when
this table's PromQL differs from the file's. Thresholds are starting points: tune them after a few
weeks, and induce each alert once in staging before go-live.

How the rules are written so they can fire:

* Rare events that matter one at a time (a dropped callback, a failed media reconnect, a
  REGISTER failure, a given-up recording) use `increase(...[window]) > 0` with `for: 0m`, so one
  event fires once; `rate(...) > 0` with a `for` would need the event to repeat for the whole
  `for` period.
* Absent series do not fire: `sip_trunk_up` exists only once a trunk's OPTIONS state changed,
  so the trunk rows also use `sip_trunks{consumer,state}`, which has series for every configured
  consumer from start-up.
* Ratios are normalised by the right denominator: RTP loss by packets expected
  (lost + received), carrier failures by outbound INVITEs on the same trunk.
* Labels: `trunk` (on INVITE, final-response, RTP and trunk metrics) tells which trunk fails;
  `direction` on `sip_final_responses_total` separates what trunks answer us (`outbound`) from
  what we answer them (`inbound`).

| Alert | PromQL | For | Severity | What to do |
|---|---|---|---|---|
| `GossipDown` | `up{job="gossip"} == 0` | 1m | page | Check the container and host. Consumers cannot dial. |
| `GossipUnplannedRestart` | `(changes(process_start_time_seconds{job="gossip"}[30m]) > 0) unless on (instance, job) (count by (instance, job) (count_over_time(gossip_build_info{job="gossip"}[30m])) > 1)` | 0m | warn | The process restarted without a new `gossip_build_info` version: crash, OOM kill, or host reboot (a planned restart with the same version also matches; ignore it inside a deploy window). Live calls were lost and their trunk legs may stay up until the trunk's session timer ends them; consumers got no `hangup`. Check `docker inspect` (exit code, `OOMKilled`), the last log lines before the restart, and `dmesg`. Consumers must re-push trunks and DIDs (new boot id). |
| `GossipDrainingTooLong` | `max by (instance) (sip_drain_state{job="gossip"}) == 1` | 20m | warn | A drain normally ends when the last call does (or at the drain deadline). Check `GET /v1/health` and whether a deploy got stuck; new calls get `503 draining` meanwhile. |
| `GossipFileDescriptorsNearLimit` | `process_open_fds{job="gossip"} / process_max_fds{job="gossip"} > 0.8` | 5m | page | Each call uses RTP sockets and a media WebSocket. Look for a leak (fds growing with no calls), or raise `ulimit -n` in the compose file. Needs the process collector (on in the service). |
| `GossipTrunkDown` | `sip_trunk_up == 0` | 2m | page | Three OPTIONS probes failed; dials to it get `503 trunk_down` (counted in `sip_limit_refusals_total{limit="trunk_down"}`). Check the trunk's status page, the security group and `sngrep` for OPTIONS replies. Page only if the consumer has no other trunk. |
| `GossipConsumerHasNoTrunks` | `sum by (instance, consumer) (sip_trunks) == 0` | 5m | page | `sip_trunks` has series for every configured consumer from start-up, so this catches the case `sip_trunk_up` cannot: trunks never (re-)pushed after a restart have no `sip_trunk_up` series at all. Ask the consumer to re-push (it should on a new boot id). |
| `GossipTrunkCountDropped` | `sum by (instance, consumer) (sip_trunks) < sum by (instance, consumer) (sip_trunks offset 1h)` | 10m | warn | Fewer trunks than an hour ago: a consumer deleted trunks, or re-pushed only some after a restart. Silence it if the deletion was intended. |
| `GossipTrunkHealthUnknown` | `sum by (instance, consumer) (sip_trunks{state="unknown"}) > 0` | 15m | info | Trunks with OPTIONS disabled (or not answered yet) have no `sip_trunk_up` series, so `GossipTrunkDown` cannot fire for them. Enable OPTIONS on every production trunk. |
| `GossipRegisterFailures` | `sum by (instance, consumer, trunk, reason) (increase(sip_register_failures_total[30m])) > 0` | 0m | warn | Wrong credentials or realm (`reason="auth"`, retried only every 10 min), or the registrar is down or refusing (`timeout`, `rejected`, `error`). One failure in 30 min is enough: retries are too sparse for a higher threshold. |
| `GossipNotRegistered` | `sip_registration_state < 2` | 10m | page | `sip_registration_state` is 0 (failed) or stuck at 1 (registering): the trunk will not route inbound calls to us once its binding expires. See `GossipRegisterFailures` for the reason and `GET /v1/trunks/{id}` for `last_sip_status` and `last_error`. |
| `GossipCallsRefusedByLimits` | `sum by (instance, consumer, limit) (rate(sip_limit_refusals_total[5m])) > 0` | 5m | warn | Calls keep being refused by `limit`: `consumer_channels`/`consumer_cps` (the consumer's quota), `trunk_channels`/`trunk_cps` (the trunk's), `global_channels` (the host's ceiling) or `trunk_down`. Raise the limit, or the consumer must slow down. |
| `GossipDialsRefused` | `sum by (instance, consumer, code) (rate(sip_control_requests_total{route="POST /v1/calls",code=~"429\|503"}[5m])) > 0` | 5m | warn | What consumers see: `POST /v1/calls` answered 429 (quota, CPS) or 503 (capacity, draining, trunk down). Read with `GossipCallsRefusedByLimits` for the reason. |
| `GossipCarrierFailures` | `( sum by (instance, consumer, trunk) (rate(sip_final_responses_total{direction="outbound",code=~"5.."}[10m])) / sum by (instance, consumer, trunk) (rate(sip_invites_total{direction="outbound"}[10m])) ) > 0.2 and sum by (instance, consumer, trunk) (rate(sip_invites_total{direction="outbound"}[10m])) > 0.05` | 10m | warn | Over 20 % of our INVITEs on a trunk get a 5xx from it (congestion, `carrier_congestion`; or the trunk refusing calls), with at least one call every 20 s so a few failures do not page. `direction="outbound"` counts only responses the trunk sent; responses we send to inbound calls are `direction="inbound"`. |
| `GossipInboundOfferTimeouts` | `sum by (instance, consumer) (increase(sip_inbound_offer_timeouts_total[15m])) > 0` | 0m | warn | The consumer's inbound offer endpoint did not answer within `GOSSIP_OFFER_BUDGET`: callers got the DID's fallback clip or 480. Check the consumer's offer service and its latency. |
| `GossipCodecRejections` | `sum by (instance, consumer, direction) (increase(sip_codec_rejections_total[1h])) > 0` | 0m | info | A trunk offered or accepted no G.711. |
| `GossipControlAuthFailures` | `sum by (instance, consumer, reason) (rate(sip_control_auth_failures_total[5m])) > 0.1` | 10m | warn | A consumer is using a stale token or callback secret after a rotation, or someone is probing the control API (`consumer="none"`/`unknown`). |
| `GossipUnknownSourceDropSpike` | `sum by (instance) (rate(sip_unknown_source_drops_total[5m])) > 20 and sum by (instance) (rate(sip_unknown_source_drops_total[5m])) > 5 * sum by (instance) (rate(sip_unknown_source_drops_total[1d]))` | 10m | warn | A scan or flood, or a trunk sending from an address nobody pushed. Compare source IPs in `sngrep`/`tcpdump` with the trunk's real IPs. |
| `GossipRTPLoss` | `sum by (instance, consumer, trunk) (rate(sip_rtp_packets_lost_total[5m])) / ( sum by (instance, consumer, trunk) (rate(sip_rtp_packets_lost_total[5m])) + sum by (instance, consumer, trunk) (rate(sip_rtp_packets_received_total[5m])) ) > 0.02` | 10m | warn | Over 2 % of the packets a trunk should have sent were lost (lost / (lost + received)). Check host UDP drops (`GossipUDPReceiveBufferErrors`), the network path, then the trunk. RTP counters are reported when a call ends, so long calls show up late. |
| `GossipRTPJitter` | `histogram_quantile(0.95, sum by (instance, consumer, trunk, le) (rate(sip_rtp_jitter_seconds_bucket[5m]))) > 0.06` | 10m | warn | Jitter above the 60 ms jitter buffer: audio breaks up. Usually the trunk's network. One sample per call, taken at the call's end. |
| `GossipMediaWebSocketDrops` | `sum by (instance, consumer, direction) (rate(sip_media_ws_dropped_frames_total[5m])) > 5` | 5m | warn | `to_consumer`: the consumer reads its socket too slowly, or sockets drop and calls bridge on without one while reconnecting. `to_trunk`: the consumer sends more than 2 s ahead of real time. |
| `GossipMediaWebSocketReconnectsFailing` | `sum by (instance, consumer) (increase(sip_media_ws_reconnects_total{result="failed"}[15m])) > 0` | 0m | warn | A media socket dropped mid-call and the consumer did not accept a new one within `GOSSIP_STREAM_RECONNECT_WINDOW`: the call ended `stream_lost`. A high `result="ok"` rate means the consumer's sockets are unstable (restarts, load balancer idle timeouts). |
| `GossipForeignRTP` | `sum by (instance) (rate(sip_rtp_foreign_drops_total[5m])) > 10` | 10m | info | RTP from unlatched sources: a trunk moving media without a re-INVITE, or RTP bleed attempts. |
| `GossipCallbacksRetrying` | `sum by (instance, consumer) (rate(sip_callbacks_retried_total[5m])) > 0.2` | 5m | warn | Callbacks to the consumer fail and are being retried: its endpoint is down or answers 5xx. Catches the outage before callbacks are dropped (after 10 minutes of retries). |
| `GossipCallbacksDropped` | `sum by (instance, consumer, reason) (increase(sip_callbacks_dropped_total[15m])) > 0` | 0m | warn | A single drop fires (a lost `hangup` matters). `http_4xx` usually means a signing secret mismatch (the consumer answers 401); `retries_exhausted`/`expired` that the consumer was down for over 10 minutes. |
| `GossipRecordingUploadFailures` | `sum by (instance, consumer) (increase(sip_recording_upload_failures_total[30m])) > 0` | 0m | warn | S3 permissions (IAM role, bucket policy, KMS key), the VPC endpoint, or the bucket name. Uploads retry from the spool until `GOSSIP_RECORDING_MAX_SPOOL_AGE`. Page if it lasts 2 h. |
| `GossipRecordingsGivenUp` | `sum by (instance, consumer) (increase(sip_recording_give_ups_total[1h])) > 0` | 0m | page | A recording was abandoned: its upload failed for `GOSSIP_RECORDING_MAX_SPOOL_AGE`, or its audio was lost. The consumer got a `recording` callback with `status: failed`. Fix the cause (as for upload failures, or the disk), then follow the `failed/` runbook in §9. |
| `GossipSpoolBacklog` | `sum by (instance) (sip_recording_spool_bytes) > 5e9` | 30m | warn | Recordings are waiting for upload (files in `sip_recording_spool_files`). Usually the upload failures above; otherwise S3 is slow or the uplink is saturated. Set the threshold to about a quarter of the spool volume. |
| `GossipUDPReceiveBufferErrors` | `rate(node_netstat_Udp_RcvbufErrors[5m]) > 0` | 5m | warn | The kernel dropped UDP datagrams (SIP or RTP) because a socket buffer was full: one-way or choppy audio. Check the sysctls in §4 and CPU. node_exporter (netstat collector). |
| `GossipClockOffset` | `abs(node_timex_offset_seconds) > 1` | 5m | warn | The host clock drifts: callbacks and offer answers are signed with a ±300 s window. Check chrony and the Amazon Time Sync source. node_exporter (timex collector). |
| `GossipSpoolDiskFilling` | `node_filesystem_avail_bytes{mountpoint="/var/lib/docker"} / node_filesystem_size_bytes{mountpoint="/var/lib/docker"} < 0.2` | 15m | page | Uploads are failing (see above) or the disk is too small. Never delete `.wav` files by hand without their `.json`. Page below 10 %. node_exporter. |

Not in the rules file, because they need per-deployment constants or logs:

| Alert | Query | For | Severity | What to do |
|---|---|---|---|---|
| Global channels near ceiling | `sum(sip_calls_active) > 0.85 * <GOSSIP_GLOBAL_CHANNELS>` | 5m | warn | New calls will get `503 capacity_exceeded`. Raise the ceiling (and the RTP range) or add capacity. Write the ceiling as a recording rule so the query needs no constant. |
| Consumer near its maximum | `sum by (consumer) (sip_calls_active) > 0.9 * <consumer MAX_CHANNELS>` | 5m | info | The consumer will get `429 quota_exceeded`. |
| Unclean shutdown (exit code 3) | logs: `msg` is `unclean shutdown` or `callbacks dropped at shutdown; they are not persisted and will not be retried` (level `error`); in Loki for example `sum(count_over_time({container="gossip"} \| json \| msg=~"unclean shutdown\|callbacks dropped at shutdown.*" [15m])) > 0` | 0m | warn | The process stopped with calls still live or callbacks unsent (exit code 3 is only visible in logs and `docker inspect`). The callbacks named in the log line were lost: tell the consumer which calls to reconcile with `GET /v1/calls/{id}`. |

Two rules are written but commented out in the rules file until the metrics they read are merged:
recovered panics (`sip_panics_total`) and truncated recordings (`sip_recording_truncated_total`).

## 7. Logs

GosSIP writes JSON lines (`log/slog`) to standard output; Docker keeps them with rotation
(`json-file`, 5 × 50 MB in the compose file). Ship them to CloudWatch Logs or Loki with your
usual agent. `GOSSIP_LOG_LEVEL` sets the minimum level (`info` in production; `debug` is very
verbose and may include SIP traces).

Every line has `time`, `level` and `msg`. Fields to search on:

| Field | Where |
|---|---|
| `call_id` | every line about a call (`call_…`, the id consumers see) |
| `consumer` | every line about a call, trunk or DID |
| `trunk` | the trunk id on trunk registry, OPTIONS prober and REGISTER lines |
| `trunk_id` | the trunk id on call lines (session, inbound), matching the API field name |
| `sip_call_id` | every call line once the Call-ID is known (outbound: from the first line; inbound: from `inbound call routed`), and SIP-level lines; matches the `Call-ID` header in `sngrep` |
| `request_id` | control API lines; also returned as `X-Request-Id` |
| `external_ip`, `sip_udp_port`, `sip_tcp_port`, `control_addr`, `consumers` | the `starting` line |
| `error` | the failure, on every warning or error line that has one |

Call lines worth a dashboard (all at `info`):

| `msg` | When | Fields besides `call_id`, `consumer`, `trunk_id`, `sip_call_id` |
|---|---|---|
| `call ended` | once per call that got a 1xx (outbound) or was routed (inbound) | `direction`, `status`, `reason` (empty when none), `ended_by`, `answered`, `ending` (the internal end path), `sip_status` and `q850` (as received from the trunk, or as we sent inbound; 0 for none), `ring_ms`, `talk_ms` |
| `call failed before any provisional response` | once per outbound call that ended before any 1xx (the dial got `auth_rejected`, `refused`, `rate_limited` or `not_sent`) | `code` (the API error code), `sip_status` (0 when nothing was received), `q850`, `status`, `reason`, `transport` (`response`, `transport_error`, `no_response`, ...) |
| `inbound call routed` | once per inbound INVITE matched to a DID | `did` (this line has no `call_id` yet: match it on `sip_call_id`) |
| `ending call` | when the edge or the consumer ends a call | `ending` |

The same outcomes are counted in `sip_calls_ended_total{consumer,direction,status,reason}`.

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
* The recording spool holds secrets too: each `<call_id>.json` stores the call's callback URLs,
  which may carry a consumer's token in their query string. GosSIP creates spool files with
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

