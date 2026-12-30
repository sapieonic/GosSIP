# Operating GosSIP

How to run GosSIP in production on AWS: ports, security groups, the Elastic IP, kernel tuning,
restarts with drain, alerts, logs, secrets and capacity. Configuration variables are listed in
the [README](../README.md#configuration); metrics in [`metrics.md`](metrics.md).

GosSIP runs as **one instance** (ADR 0013) on one EC2 host with an Elastic IP, in Docker with
**host networking** (ADR 0012). See [`../deploy/docker-compose.yml`](../deploy/docker-compose.yml)
and [`../deploy/gossip.env.example`](../deploy/gossip.env.example). Terraform that creates such a
host in AWS Mumbai, with everything in sections 1 to 5 and 8 set up, is in
[`../deploy/terraform`](../deploy/terraform/README.md).

Security: the threat model is [`security/threat-model.md`](security/threat-model.md), and the
2026-12 audit's hardening checklist (firewall, secrets, Caddy, test portal off) is in
[`security/audit-2026-12.md`](security/audit-2026-12.md#hardening-checklist). Changes an
operator must know about when upgrading are in §14.

## 1. Ports

| Purpose | Protocol / port | Bound to | Reached from |
|---|---|---|---|
| SIP signalling | UDP 5060 (`GOSSIP_SIP_UDP_PORT`) | `GOSSIP_BIND_IP` | trunk signalling IPs only |
| SIP signalling | TCP 5060 (`GOSSIP_SIP_TCP_PORT`) | `GOSSIP_BIND_IP` | trunk signalling IPs only |
| RTP and RTCP | UDP 10000–19999 (`GOSSIP_RTP_PORTS`; RTP on even ports, RTCP on the next odd port) | `GOSSIP_BIND_IP` | trunk media IPs |
| Control API | TCP 8080 (`GOSSIP_CONTROL_ADDR`) | private address only | consumers' services in the VPC |
| Ops: `/metrics`, `/healthz`, `/readyz` | TCP 9090 (`GOSSIP_OPS_ADDR`) | private address only | Prometheus, health checks and operators in the VPC |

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
| TCP 9090 | Prometheus security group, bastion | metrics, /healthz and /readyz |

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

A message from an allowed source that cannot be parsed is counted in `sip_parse_errors_total`
and logged as `failed to parse` at level `warn` with only its size (`bytes`), `kind` (request,
response, other) and a fixed `error` class, never its content (ADR 0040). These lines are
limited to a burst of 10, then 2 a second, across the process; `suppressed` on a line says how
many were dropped before it. A steady rate means a carrier sends something broken (capture it
with `sngrep` to see what); a burst can be a spoofer forging a trunk's address.

Two kinds of message from an allowed source are dropped before parsing and counted in
`sip_unknown_source_drops_total` (ADR 0042): a UDP response whose first Via has no RFC 3261
branch (`z9hG4bK`), which can match nothing the edge sent (`reason="stray_response"`; over TCP
such a response is parsed and ignored, and the connection is kept), and a UDP
datagram of 32 KiB (32 768 bytes) or more (`reason="too_large"`; see section 12). sipgo's
`Client tx failed to handle response` and `Server tx failed to handle request` lines are
logged at `warn` with a fixed `error` class and the `method` only, and limited like parse
failures.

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
  warning is logged at start-up).
* Three more development-only switches relax guards for a laptop or lab setup, and start-up
  refuses each of them (exit code 2) unless `GOSSIP_ALLOW_PRIVATE_EXTERNAL_IP=true` is also set,
  so a production configuration (a public external address) cannot turn them on:
  `GOSSIP_ALLOW_INSECURE_URLS=true` accepts `http://` and `ws://` consumer URLs (production
  consumers must use `https://` and `wss://`, see "Consumer TLS" in section 8);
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

**Test calls on staging.** Until the real consumers exist, the browser **test portal**
(`gossip-testportal`, ADR 0031) is the consumer for these test calls and for the spike: it
runs next to the staging edge in the compose profile `testing`, as an extra consumer
`testportal` with small quotas, behind Caddy with its own certificate. Set-up, the guided
checks, the export into the spike results table and the teardown (the same day) are in
[`test-portal.md`](test-portal.md). It is test-only: never run it beside production traffic.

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
* Core dumps: off. The compose file sets `core` to 0 (soft and hard) for the edge and the test
  portal, so a crash never writes process memory (tokens, callback secrets, call audio) through
  the host's `core_pattern`. Leave it so; do not set `GOTRACEBACK=crash`.
* Clock: keep chrony on Amazon Time Sync. Consumers reject signatures more than 300 s off.
* Disk: the spool needs room for the recording backlog (section 9). Put Docker's volume
  directory on a volume with free-space alarms.
* Use a current kernel and an instance type with enhanced networking (ENA).

### Listening ports and capabilities

The container runs as the distroless `nonroot` user (uid 65532) with `cap_drop: [ALL]` and
host networking. Every default port (SIP 5060, RTP 10000–19999, control 8080, ops 9090) is
at or above 1024, so no capability is needed and none is granted.

If you move a listener below 1024 (for example `GOSSIP_SIP_UDP_PORT=506` or a control port
of 443), the bind fails with `permission denied` and the edge exits at start, and
`cap_add: [NET_BIND_SERVICE]` does **not** fix it: Docker puts added capabilities in the
bounding, permitted and effective sets but not the ambient set, so a non-root process loses
them when the entrypoint is executed. Use one of these instead:

* Lower the host's limit (host networking shares the host's network namespace, so the
  compose `sysctls:` key cannot set it). In `/etc/sysctl.d/90-gossip.conf`, at or below
  the lowest port GosSIP binds:

  ```
  net.ipv4.ip_unprivileged_port_start = 506
  ```

  This lets every unprivileged process on the host bind ports from that value up.
* Or keep the defaults and let the carrier send to 5060, which is what trunks expect anyway.

## 5. Drain and restart

GosSIP keeps trunks, DIDs, calls and idempotency keys in memory only. A restart loses them, and
a new **boot id** (`boot_…`) tells consumers to push trunks and DIDs again (ADR 0003). Each start
announces it to every consumer with an `edge-started` callback (ADR 0044, below). Drain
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

1. Pick a quiet time. With one instance a deploy is a **full outage for new calls in both
   directions** for the whole drain (up to `GOSSIP_DRAIN_DEADLINE`, 10 minutes by default) plus
   the restart: the new container cannot bind the SIP and RTP ports until the old one has
   exited. Dials get `503 draining`, inbound callers get `503` (trunks with a second route may
   fail over). Shorten the drain with `deadline_s` when live calls matter less than the gap.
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
6. Check `GET /v1/health`: new `boot_id`, `status: ok`. Within seconds consumers should have
   pushed their trunks and DIDs; with the admin token every trunk should be listed, `state: up`,
   and `registration_state: registered` for registering trunks. `gossip-smoke` (below) checks
   all of it, including `/readyz`, with `-wait-trunks-up 2m`.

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

### The `edge-started` callback

Between the restart and the consumers' re-push, dials to unknown trunks get `404 not_found` and
inbound INVITEs are dropped, or get 404 once the trunk is back without its DIDs. To keep this
window short, the last step of every successful start sends each consumer one signed
`edge-started` callback with the boot id, at its `CALLBACK_URL`. The consumer confirms with
`GET /v1/health` and pushes
([`consumer-guide.md`](consumer-guide.md#5-push-trunks-and-dids-on-every-new-boot-id)). There is
nothing to configure.

* It goes out after crash recovery and once the control API serves. A process that fails to
  start sends none.
* It is retried for up to 10 minutes, apart from the calls' callbacks: a full callback queue does
  not hold it back, and one consumer that is down does not delay another.
* A shutdown gives up on one still being retried at once. It counts as
  `sip_callbacks_dropped_total{event="edge-started",reason="shutdown"}`, but it is not a lost
  callback: no `callbacks dropped at shutdown` line, exit code 0. The next start sends its own.
* A consumer that does not know the event may answer 4xx. That costs one attempt per start, one
  `callback dropped` line at warn level and one count with `reason="http_4xx"`. It raises no alert
  (`GossipCallbacksDropped` leaves the event out). Such a consumer re-pushes when its own check of
  the boot id notices the restart; ask it to answer 2xx and act on the event.
* To see whether consumers were told after a deploy:
  `sip_callbacks_delivered_total{event="edge-started"}` is 1 per consumer. If it is not, look at
  `sip_callbacks_retried_total` (endpoint down; the `callback retry` lines that give the reason of
  each attempt are at debug level, `GOSSIP_LOG_LEVEL=debug`) or the drop above (a `401` there means
  the signing secret does not match). `GossipConsumerHasNoTrunks` pages when a
  consumer has pushed no trunk after 5 minutes.

### Liveness and readiness (`/healthz`, `/readyz`)

Both live on the ops listener (`GOSSIP_OPS_ADDR`), without a token.

* `GET /healthz` is **liveness**: 200 while the process serves HTTP. A draining edge is alive;
  never restart on a failing readiness check.
* `GET /readyz` is **readiness**: `200` only when the edge can take new calls, else `503`, with
  a JSON body `{"ready": …, "checks": {…}}` naming each check as `"ok"` or the reason:

  | Check | Fails when |
  |---|---|
  | `sip` | the SIP UDP/TCP listeners are not bound and served (not started yet, or stopping) |
  | `spool` | a file cannot be created and written in `GOSSIP_SPOOL_DIR` (read-only or full disk, wrong ownership); recordings would be lost |
  | `draining` | the edge is draining (admin drain or SIGTERM): it refuses new calls |
  | `trunks` | only with `?min_trunks=N`: fewer than N trunks (of all consumers) are stored, for example right after a restart before the consumers re-push |

What readiness means here: SIP is **not** load-balanced. Trunks send to the Elastic IP whatever
any load balancer thinks, and there is only one instance (ADR 0013). `/readyz` is for whatever
sends new **work** through the control API or watches the deploy: a deploy pipeline (wait for
`200` before declaring the deploy done; `gossip-smoke` does), an orchestrator health check, or a
consumer-side gate before starting a campaign. A `503 draining` tells them to stop sending; it
does not move SIP traffic anywhere. Docker Compose has no healthcheck for it: the distroless image
has no shell or curl, so check from outside the container.

### Host stop timeouts and maintenance

`stop_grace_period: 12m` only applies to `docker compose stop`/`down`. Stops that come from the
host bypass it:

* **Docker daemon restart** (a `docker-ce` package upgrade, `systemctl restart docker`): without
  `live-restore` every container is stopped, and systemd kills what is left after the
  `docker.service` stop timeout (90 s by default on most distributions). Set in
  `/etc/docker/daemon.json`:

  ```json
  { "live-restore": true }
  ```

  so containers keep running while the daemon restarts (`systemctl reload docker` applies it).
* **Host shutdown or reboot**: systemd stops `docker.service` with its `TimeoutStopSec`. Add a
  drop-in so a drain can finish (it must exceed `stop_grace_period`):

  ```ini
  # /etc/systemd/system/docker.service.d/gossip-stop-timeout.conf
  [Service]
  TimeoutStopSec=13min
  ```

  then `systemctl daemon-reload`. Check the value on the AMI with
  `systemctl show docker -p TimeoutStopUSec`.
* **Any planned host maintenance** (kernel patching, instance type change, AWS scheduled
  events): drain through the admin API first and stop the container (planned restart above,
  steps 2 to 4) before touching the host. EC2 stop/terminate gives the OS only a short shutdown
  window, and an AWS hardware retirement may give none: treat those as a crash (below).

### Post-deploy smoke check

`gossip-smoke` (`cmd/gossip-smoke`, built by `make build` into `bin/gossip-smoke` and shipped in
the image as `/usr/local/bin/gossip-smoke`) checks a running edge from the outside right after a
deploy. It needs only HTTP access to the control and ops addresses: run it on the host, inside
the VPC, or in the container (`docker exec`; the image has no shell, curl or jq). It reads a
consumer token from `$GOSSIP_SMOKE_TOKEN` or `-token-file`, and optionally the admin token from
`$GOSSIP_SMOKE_ADMIN_TOKEN` or `-admin-token-file` (to see every consumer's trunks); tokens are
never taken from flags, so they do not show in the process list, and never printed.

```sh
# PREVIOUS_BOOT_ID: the boot id before the deploy (GET /v1/health)
docker exec -e GOSSIP_SMOKE_TOKEN="$AGENCY_TOKEN" gossip-gossip-1 gossip-smoke \
  -control http://10.0.1.20:8080 -ops http://10.0.1.20:9090 \
  -previous-boot-id "$PREVIOUS_BOOT_ID" \
  -expect-version "$GOSSIP_VERSION" -expect-trunks vobiz-mumbai-1,vobiz-mumbai-2 \
  -wait-trunks-up 2m
```

(No comment may follow a `\` line continuation: the shell would end the command there.)
`gossip-smoke -version` prints the checker's own version, stamped at build like the edge's.

Checks, in order, each with its own exit code (the run exits with the first failure's code;
every check still runs and is reported):

| Check | Passes when | Exit code on failure |
|---|---|---|
| `health` | `GET /v1/health` answers 200 with `status: ok`, a `boot_…` id equal to `X-Gossip-Boot-Id`, `draining: false`; the version matches `-expect-version` and the boot id differs from `-previous-boot-id` when given | 10 |
| `ops` | `GET /healthz` is 200, `GET /readyz` is 200 (SIP served, spool writable, not draining) and `GET /metrics` exports the families in `-metrics` (default `sip_drain_state`, `sip_recording_spool_files`, `sip_recording_spool_bytes`, which exist from start-up) | 11 |
| `auth` | `GET /v1/trunks` without a token and with a wrong token get `401 unauthorized`, with the consumer token 200 (and the admin token is accepted on `/v1/health` when given) | 12 |
| `trunks` | the consumer's trunks (all trunks with the admin token) are listed with `state`, `registration_state` and active channels; fails when one is `down`, a registration `failed`, or an `-expect-trunks` id is missing (the consumer has not re-pushed after the new boot id). `unknown` (no probe yet) passes, unless `-wait-trunks-up D`: then the check polls `/v1/health` for up to `D` until every listed and expected trunk is `up` and, where registration is enabled, `registered`, and fails on any still `unknown` or `registering`. `-allow-trunk-down` reports down trunks and failed registrations without failing | 13 |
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

### Edge crash (unplanned restart: crash, panic, OOM kill, SIGKILL, host failure)

A crash (SIGKILL, OOM kill, panic, host failure) cannot end live calls itself: no BYE leaves,
and the carrier would keep an answered leg up (and billing) until its own timers end it, which
without session timers can take hours. GosSIP therefore keeps a **crash-recovery journal** of
answered calls (ADR 0030, `GOSSIP_DIALOG_JOURNAL`, on by default): when a call is answered
(outbound: our ACK of the 200; inbound: our 200, before the caller's ACK) it writes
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
   `bye_refused`, `bye_challenged`, `bye_failed`, `bye_skipped` and `recordings_pending`. The whole recovery is bounded to 30 s;
   entries not reached stay for the next start. A `bye_failed` or `bye_challenged` call may
   still be up at the carrier: check it with the carrier if it matters.

Limits:

* Only **answered** calls are journaled. Calls still ringing at the crash get no callback (the
  carrier's own INVITE timers end them); consumers should still time calls out on their side.
* A crash in the short window between the 200 OK and the journal write (the write is queued,
  then one fsync, about a millisecond) still orphans that leg.
* The spool must **survive the restart**: keep `GOSSIP_SPOOL_DIR` on a persistent volume (the
  compose file's `spool` volume), not on the container's own filesystem or a `tmpfs`. A host
  replaced with an empty disk recovers nothing.
* Refreshes that changed the carrier's Contact after the answer are not journaled: the BYE uses
  the Contact as it was at answer time (it always goes to the same pinned address).
* **Digest-challenged BYEs are outside the guarantee.** The recovery BYE is never answered with
  digest credentials: it runs before the control API serves, when no trunk is configured (the
  consumers re-push trunks, credentials included, only after the restart), and the journal
  never stores trunk passwords. A carrier that answers it `401`/`407` (possible on a digest
  trunk such as `deploy/trunks/vobiz-digest.json`) keeps the leg up until its own timers end
  it; the edge logs `recovered call: BYE challenged for digest credentials` (level `warn`)
  and counts it as `bye_challenged`. The consumer still gets its `hangup`/`inbound-status`
  with `edge_restart`. Session timers (below) are the backstop; record in spike check 2.18
  whether each digest trunk challenges BYE.
* If the restart happens long after the crash, the carrier has usually ended the leg already
  (`bye_refused`), and the consumer gets the `hangup` late.
* With `GOSSIP_DIALOG_JOURNAL=false` nothing new is journaled, but entries an earlier run left
  are still recovered at start-up.

Entries are trusted for their shape only, and the call-time rules are applied again before
anything is sent (ADR 0042): a BYE destination that is not an address a trunk can have
(not public, or one of the edge's own addresses; loopback and private addresses only with
`GOSSIP_ALLOW_PRIVATE_TRUNK_HOSTS`) gets no BYE and is not let through the source filter
(`recovered call: journal BYE destination is not an address a trunk can have`, counted as
`bye_skipped`), and a stored per-call callback URL that the consumer's current
`ALLOWED_URL_PREFIXES` no longer accept is dropped, so that event goes to the consumer's
configured `CALLBACK_URL` (`stored callback URL outside the consumer's allowed prefixes`). A
trunk deleted or a consumer removed since the crash does not stop the BYE; a removed
consumer's callback is dropped by the dispatcher as usual.

Corrupt entries (a torn write, a disk error) are renamed to `<name>.corrupt`, logged at error
level and not recovered; delete them once looked at. The journal holds call ids, numbers and
callback URLs (which may carry consumer tokens): treat it like the rest of the spool.

Recordings already in the spool are uploaded after the restart (start-up scan), with their
`recording` callbacks. A per-call callback URL stored in a spool item is checked again against
the consumer's current `ALLOWED_URL_PREFIXES`, as for journal entries: one that no longer
passes is dropped (`recording spool: stored callback URL outside the consumer's allowed
prefixes`), and that recording callback goes to the consumer's configured `CALLBACK_URL`.
Idempotency keys are lost, so a consumer retry after a restart dials again unless it carries
`X-Gossip-Expected-Boot-Id` (ADR 0046); then it gets `409 boot_id_mismatch`, counted in
`sip_control_idempotency_hits_total{outcome="boot_id_mismatch"}`.

**Backstop: session timers.** The journal cannot help when the host does not come back, or for
legs orphaned in the short window above. On outbound calls the edge asks for
`Session-Expires: GOSSIP_SESSION_EXPIRES;refresher=uas` (default 600 s): a trunk that honours
RFC 4028 refreshes by half the interval, the restarted edge answers `481` (or drops it until the
trunk is re-pushed), and the trunk tears the leg down. Values of 300–600 s are recommended. A
trunk without session timers relies on its own RTP-inactivity or maximum-duration timer; record
which each trunk has in the spike checklist. Inbound legs depend on the Session-Expires the
caller's INVITE carries.

Runbook after a crash (`sip_*` series reset, `process_start_time_seconds` changed outside a
deploy, a new boot id, or `docker inspect` showing `OOMKilled: true` / exit code 137):

1. Find the cause first: `docker logs --since 30m gossip-gossip-1` for a `panic:` stack or the
   last lines, `dmesg | grep -i oom` for an OOM kill, the host's system log for a dockerd restart
   or reboot. Keep the logs.
2. Check the recovery line `recovered calls of the previous run`: `bye_failed` and
   `bye_challenged` calls may still be up at the carrier; ask the carrier (or check its
   portal/CDRs) to clear them.
3. Check the edge is back: `gossip-smoke -wait-trunks-up 2m` (consumers re-push when the
   `edge-started` callback tells them).
4. Tell the consumers the crash time and both boot ids: answered calls got a `hangup` with
   `reason: edge_restart`, but calls that were still ringing got none.
5. If the cause was memory, check `mem_limit`/`GOMEMLIMIT` against the measured RSS (section 9)
   and the live calls at the time.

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
| `GossipPanics` | `sum by (instance, consumer, component) (increase(sip_panics_total[15m])) > 0` | 0m | page | A bug: a goroutine panicked and was recovered, a per-call one or, with `consumer="none"`, one that serves no single call (see "Recovered panics" below for what each `component` means). The process and every other call carried on. Find the `panic ...` log line (level `error`, with `component`, the `stack` and, for a call, `call_id`) and report it with the stack; a burst on one `component` after a deploy calls for a rollback. |
| `GossipTrunkDown` | `sip_trunk_up == 0` | 2m | page | Three OPTIONS probes failed; dials to it get `503 trunk_down` (counted in `sip_limit_refusals_total{limit="trunk_down"}`). Check the trunk's status page, the security group and `sngrep` for OPTIONS replies. Page only if the consumer has no other trunk. |
| `GossipConsumerHasNoTrunks` | `sum by (instance, consumer) (sip_trunks) == 0` | 5m | page | `sip_trunks` has series for every configured consumer from start-up, so this catches the case `sip_trunk_up` cannot: trunks never (re-)pushed after a restart have no `sip_trunk_up` series at all. Ask the consumer to re-push (it should on a new boot id). |
| `GossipTrunkCountDropped` | `sum by (instance, consumer) (sip_trunks) < sum by (instance, consumer) (sip_trunks offset 1h)` | 10m | warn | Fewer trunks than an hour ago: a consumer deleted trunks, or re-pushed only some after a restart. Silence it if the deletion was intended. |
| `GossipTrunkHealthUnknown` | `sum by (instance, consumer) (sip_trunks{state="unknown"}) > 0` | 15m | info | Trunks with OPTIONS disabled (or not answered yet) have no `sip_trunk_up` series, so `GossipTrunkDown` cannot fire for them. Enable OPTIONS on every production trunk. |
| `GossipRegisterFailures` | `sum by (instance, consumer, trunk, reason) (increase(sip_register_failures_total[30m])) > 0` | 0m | warn | Wrong credentials or realm (`reason="auth"`, retried only every 10 min), or the registrar is down or refusing (`timeout`, `rejected`, `error`). One failure in 30 min is enough: retries are too sparse for a higher threshold. |
| `GossipNotRegistered` | `sip_registration_state < 2` | 10m | page | `sip_registration_state` is 0 (failed) or stuck at 1 (registering): the trunk will not route inbound calls to us once its binding expires. See `GossipRegisterFailures` for the reason and `GET /v1/trunks/{id}` for `last_sip_status` and `last_error`. |
| `GossipCallsRefusedByLimits` | `sum by (instance, consumer, limit) (rate(sip_limit_refusals_total[5m])) > 0` | 5m | warn | Calls keep being refused by `limit`: `consumer_channels`/`consumer_cps` (the consumer's quota), `trunk_channels`/`trunk_cps` (the trunk's), `global_channels` (the host's ceiling), `rtp_ports`/`system_resources` (the host ran out of RTP ports or file descriptors; see `GossipOutOfRTPPortsOrFileDescriptors`), `trunk_down`, or for inbound INVITEs `inbound_trunk_cps`/`inbound_unconfirmed_trunk`/`inbound_unconfirmed_consumer` (see "Channel quotas", inbound admission: a sustained rate with no answered calls suggests spoofed INVITEs). Raise the limit, or the consumer must slow down. |
| `GossipOutOfRTPPortsOrFileDescriptors` | `sum by (instance, consumer, limit) (increase(sip_limit_refusals_total{limit=~"rtp_ports\|system_resources"}[5m])) > 0` | 0m | page | Calls are refused `503 capacity_exceeded` (outbound dials and inbound INVITEs) because the RTP port range is used up (`rtp_ports`: `GOSSIP_RTP_PORTS` must hold at least `GOSSIP_GLOBAL_CHANNELS` pairs, so ports leaked or another process holds them) or the process is out of file descriptors or socket buffers (`system_resources`: see `GossipFileDescriptorsNearLimit`, raise `ulimit -n`, look for leaked sockets). |
| `GossipDialsRefused` | `sum by (instance, consumer, code) (rate(sip_control_requests_total{route="POST /v1/calls",code=~"429\|503"}[5m])) > 0` | 5m | warn | What consumers see: `POST /v1/calls` answered 429 (quota, CPS) or 503 (capacity, draining, trunk down). Read with `GossipCallsRefusedByLimits` for the reason. |
| `GossipCarrierFailures` | `( sum by (instance, consumer, trunk) (rate(sip_final_responses_total{direction="outbound",code=~"5.."}[10m])) / sum by (instance, consumer, trunk) (rate(sip_invites_total{direction="outbound"}[10m])) ) > 0.2 and sum by (instance, consumer, trunk) (rate(sip_invites_total{direction="outbound"}[10m])) > 0.05` | 10m | warn | Over 20 % of our INVITEs on a trunk get a 5xx from it (congestion, `carrier_congestion`; or the trunk refusing calls), with at least one call every 20 s so a few failures do not page. `direction="outbound"` counts only responses the trunk sent; responses we send to inbound calls are `direction="inbound"`. |
| `GossipInboundOfferTimeouts` | `sum by (instance, consumer) (increase(sip_inbound_offer_timeouts_total[15m])) > 0` | 0m | warn | The consumer's inbound offer endpoint did not answer within `GOSSIP_OFFER_BUDGET`: callers got the DID's fallback clip or 480. Check the consumer's offer service and its latency. |
| `GossipCodecRejections` | `sum by (instance, consumer, direction) (increase(sip_codec_rejections_total[1h])) > 0` | 0m | info | A trunk offered or accepted no G.711. |
| `GossipControlAuthFailures` | `sum by (instance, consumer, reason) (rate(sip_control_auth_failures_total[5m])) > 0.1` | 10m | warn | A consumer is using a stale token or callback secret after a rotation, or someone is probing the control API (`consumer="none"`/`unknown`). `reason="throttled"` means a source address used its failed-token budget (20 in a row, then one every 3 s) and its failing requests are answered 429 instead of 401 (valid tokens from that address are still accepted, ADR 0041); find the client by its address and fix its token. |
| `GossipUnknownSourceDropSpike` | `sum by (instance) (rate(sip_unknown_source_drops_total[5m])) > 20 and sum by (instance) (rate(sip_unknown_source_drops_total[5m])) > 5 * sum by (instance) (rate(sip_unknown_source_drops_total[1d]))` | 10m | warn | A scan or flood, or a trunk sending from an address nobody pushed. Compare source IPs in `sngrep`/`tcpdump` with the trunk's real IPs. |
| `GossipRTPLoss` | `sum by (instance, consumer, trunk) (rate(sip_rtp_packets_lost_total[5m])) / ( sum by (instance, consumer, trunk) (rate(sip_rtp_packets_lost_total[5m])) + sum by (instance, consumer, trunk) (rate(sip_rtp_packets_received_total[5m])) ) > 0.02` | 10m | warn | Over 2 % of the packets a trunk should have sent were lost (lost / (lost + received)). Check host UDP drops (`GossipUDPReceiveBufferErrors`), the network path, then the trunk. RTP counters are reported when a call ends, so long calls show up late. |
| `GossipRTPJitter` | `histogram_quantile(0.95, sum by (instance, consumer, trunk, le) (rate(sip_rtp_jitter_seconds_bucket[5m]))) > 0.06` | 10m | warn | Jitter above the 60 ms jitter buffer: audio breaks up. Usually the trunk's network. One sample per call, taken at the call's end. |
| `GossipMediaWebSocketDrops` | `sum by (instance, consumer, direction) (rate(sip_media_ws_dropped_frames_total[5m])) > 5` | 5m | warn | `to_consumer`: the consumer reads its socket too slowly, or sockets drop and calls bridge on without one while reconnecting. `to_trunk`: the consumer sends more than 2 s ahead of real time. |
| `GossipMediaWebSocketReconnectsFailing` | `sum by (instance, consumer) (increase(sip_media_ws_reconnects_total{result="failed"}[15m])) > 0` | 0m | warn | A media socket dropped mid-call and the consumer did not accept a new one within `GOSSIP_STREAM_RECONNECT_WINDOW`: the call ended `stream_lost`. A high `result="ok"` rate means the consumer's sockets are unstable (restarts, load balancer idle timeouts). |
| `GossipForeignRTP` | `sum by (instance) (rate(sip_rtp_foreign_drops_total[5m])) > 10` | 10m | info | RTP from unlatched sources: a trunk moving media without a re-INVITE, or RTP bleed attempts. |
| `GossipCallbacksRetrying` | `sum by (instance, consumer) (rate(sip_callbacks_retried_total[5m])) > 0.2` | 5m | warn | Callbacks to the consumer fail and are being retried: its endpoint is down or answers 5xx. Catches the outage before callbacks are dropped (after 10 minutes of retries). |
| `GossipCallbacksDropped` | `sum by (instance, consumer, reason) (increase(sip_callbacks_dropped_total{event!="edge-started"}[15m])) > 0` | 0m | warn | A single drop fires (a lost `hangup` matters). `http_4xx` usually means a signing secret mismatch (the consumer answers 401); `retries_exhausted`/`expired` that the consumer was down for over 10 minutes. `edge-started` is left out: a consumer that does not know the event may refuse it at every deploy, and a lost one loses no call data (section 5). |
| `GossipRecordingUploadFailures` | `sum by (instance, consumer) (increase(sip_recording_upload_failures_total[30m])) > 0` | 0m | warn | S3 permissions (IAM role, bucket policy, KMS key), the VPC endpoint, or the bucket name. Uploads retry from the spool until `GOSSIP_RECORDING_MAX_SPOOL_AGE`. Page if it lasts 2 h. |
| `GossipRecordingsGivenUp` | `sum by (instance, consumer) (increase(sip_recording_give_ups_total[1h])) > 0` | 0m | page | A recording was abandoned: its upload failed for `GOSSIP_RECORDING_MAX_SPOOL_AGE`, or its audio was lost. The consumer got a `recording` callback with `status: failed`. Fix the cause (as for upload failures, or the disk), then follow the `failed/` runbook in §9. |
| `GossipRecordingsTruncated` | `sum by (instance, consumer) (increase(sip_recording_truncated_total[1h])) > 0` | 0m | warn | A spool write failed mid-call (disk full or I/O error), or the process stopped mid-call and the start-up scan repaired the file: the recording was uploaded with only the audio written until then, and the consumer got `truncated: true`. Free the spool disk (`GossipSpoolDiskFilling`) and check the kernel log for I/O errors. |
| `GossipSpoolBacklog` | `sum by (instance) (sip_recording_spool_bytes) > 5e9` | 30m | warn | Recordings are waiting for upload (files in `sip_recording_spool_files`). Usually the upload failures above; otherwise S3 is slow or the uplink is saturated. Set the threshold to about a quarter of the spool volume. |
| `GossipTelemetryExportFailing` | `sum by (instance, component, reason) (rate(gossip_otel_export_failures_total[5m])) > 0` | 15m | warn | OTLP export requests to `OTEL_EXPORTER_OTLP_ENDPOINT` fail after the exporter's retries (only while `OTEL_ENABLED=true`). `rejected`: a 4xx, usually a wrong or expired token in `OTEL_EXPORTER_OTLP_HEADERS` (401) or a wrong endpoint path (404); `unavailable`: 429, 5xx or no connection (the stack, the network or the security group); `timeout`: the endpoint is slow or black-holed. Calls are not affected. The `telemetry export failing` log line has the error. |
| `GossipTelemetryDropping` | `sum by (instance, component, reason) (increase(gossip_otel_dropped_total[15m])) > 0` | 0m | warn | Spans, log records or metric points were lost: `queue_full` (the batcher's bounded queue filled, usually because export is failing or too slow), `export_failed` (a batch failed for good) or `shutdown` (not flushed within the stop budget). Grafana Cloud misses that data; stdout logs are unaffected. Fix export first (`GossipTelemetryExportFailing`). |
| `GossipUDPReceiveBufferErrors` | `rate(node_netstat_Udp_RcvbufErrors[5m]) > 0` | 5m | warn | The kernel dropped UDP datagrams (SIP or RTP) because a socket buffer was full: one-way or choppy audio. Check the sysctls in §4 and CPU. node_exporter (netstat collector). |
| `GossipClockOffset` | `abs(node_timex_offset_seconds) > 1` | 5m | warn | The host clock drifts: callbacks and offer answers are signed with a ±300 s window. Check chrony and the Amazon Time Sync source. node_exporter (timex collector). |
| `GossipSpoolDiskFilling` | `node_filesystem_avail_bytes{mountpoint="/var/lib/docker"} / node_filesystem_size_bytes{mountpoint="/var/lib/docker"} < 0.2` | 15m | page | Uploads are failing (see above) or the disk is too small. Never delete `.wav` files by hand without their `.json`. Page below 10 %. node_exporter. |

Not in the rules file, because they need per-deployment constants or logs:

| Alert | Query | For | Severity | What to do |
|---|---|---|---|---|
| Global channels near ceiling | `sum(sip_calls_active) > 0.85 * <GOSSIP_GLOBAL_CHANNELS>` | 5m | warn | New calls will get `503 capacity_exceeded`. Raise the ceiling (and the RTP range) or add capacity. Write the ceiling as a recording rule so the query needs no constant. |
| Consumer near its maximum | `sum by (consumer) (sip_calls_active) > 0.9 * <consumer MAX_CHANNELS>` | 5m | info | The consumer will get `429 quota_exceeded`. |
| Unclean shutdown (exit code 3) | logs: `msg` is `unclean shutdown` or `callbacks dropped at shutdown; they are not persisted and will not be retried` (level `error`); in Loki for example `sum(count_over_time({container="gossip"} \| json \| msg=~"unclean shutdown\|callbacks dropped at shutdown.*" [15m])) > 0` | 0m | warn | The process stopped with calls still live or callbacks unsent (exit code 3 is only visible in logs and `docker inspect`). The callbacks named in the log line were lost: tell the consumer which calls to reconcile with `GET /v1/calls/{id}`. |

### Recovered panics (decision record)

**Context.** Every call runs in its own goroutines (the call actor, the SIP dialog's state
machine, transaction readers and sender, the RTP reader, RTCP reader and pacer, the media socket's reader, writer and pinger, the media bridge, the socket dial, the
inbound offer, the callback delivery worker and the recording writer). An unrecovered panic in
any of them used to kill the process and every live call with it (readiness review S3).

**Decision.** Each of these goroutines recovers a panic at its entry, logs it once at level
`error` with the stack, `call_id` and `component`, and counts it in
`sip_panics_total{consumer,component}`. What happens next depends on whether the component
carries the call:

| `component` | Effect on the call |
|---|---|
| `session`, `dialog`, `media`, `rtp`, `ws`, `inbound` | The call ends `internal_error`, ended by `system`, as on any other edge failure: CANCEL before answer, BYE after (Q.850 41), `500` to an inbound caller not yet answered; one `hangup` (or `inbound-status`) callback goes out and its resources are released. A media socket that failed after a panic is not reconnected. |
| `callbacks` | Only the event being delivered is lost (dropped with reason `internal_error`, counted in `sip_callbacks_dropped_total`). The call, and its later callbacks, carry on. |
| `recorder` | The recording is handled as after a disk write error: it stops taking audio, is kept with what reached the disk, and is reported truncated or failed. The call carries on. |

**Why callbacks and recorder panics do not end the call.** Callback delivery and recording
are side services of a call; their other failures (an unreachable endpoint, a full disk, an S3
outage) never end calls either, and a bug there should not cut a conversation that is working.
The consumer still learns of the loss (a dropped-callback metric, a failed or truncated
`recording` callback).

**Consequences.** A panic costs at most one call (or one event, or one recording), not the
host. A second panic while a call is being ended after the first one aborts the call: every
release step runs guarded and the call is retired, so nothing leaks.

**Outside a call** (ADR 0042), panics on goroutines that read network or disk input are
contained too and counted with `consumer="none"`: `sip` (the read filter drops that datagram
or TCP connection; a request handler's request gets `500`; an unmatched response is ignored),
`inbound` (routing a new call: the caller gets `500`), `trunks` (the probe counts as an error),
`register` (the attempt is retried), `recovery` (that crashed call's BYE counts as failed) and
`uploader` (the attempt is retried). A panic elsewhere (start-up, sipgo's own parser, the
control API's server outside its handlers) still stops the process, and the crash journal
(section 5) recovers its calls.

**Panic lines are limited** (ADR 0042, red team RT-03): a packet that trips a bug could be
sent at line rate, and each line carries a full stack. Across the process at most 10 panic
lines are written at once, then 1 a second; the next line written carries `suppressed`, the
number dropped since the last one. `sip_panics_total` still counts every panic, so the
`GossipPanics` alert is unaffected; when it fires with few lines, read `suppressed`.

## 7. Logs

GosSIP writes JSON lines (`log/slog`) to standard output; Docker keeps them with rotation
(`json-file`, 5 × 50 MB in the compose file). Ship them to CloudWatch Logs or Loki with your
usual agent. `GOSSIP_LOG_LEVEL` sets the minimum level (`info` in production; `debug` is very
verbose and may include SIP traces).

With OpenTelemetry export on (§13), the same records also go to the OTLP endpoint (Grafana
Cloud Loki) with the trace context set on each record (ADR 0033). Two switches choose the
sinks; the level applies to both:

| Variable | Default | Effect |
|---|---|---|
| `GOSSIP_LOG_STDOUT` | `true` | `false`: nothing is written to standard output. Refused at start-up unless OTLP logs are on. |
| `OTEL_LOGS_EXPORTER` | `otlp` | `none`: no records over OTLP, even with `OTEL_ENABLED=true`. |

If a host agent already ships standard output to the same Loki, turn one path off, or every
line is stored twice. Records sent over OTLP carry the same attributes as the JSON line (groups
as nested maps, durations as `10m0s`); the severity number follows the level (`DEBUG` 5,
`INFO` 9, `WARN` 13, `ERROR` 17).

Every line has `time`, `level`, `msg` and `version`: the build version, the same value as
`gossip_build_info{version}`, `GET /v1/health` and the OTLP resource's `service.version`. A
release is `vX.Y.Z`; a build of a later commit reads like `v1.2.3-4-g02a831b` (`git describe`,
`-dirty` with uncommitted changes); a binary built without `make` reports what the Go
toolchain recorded from the checkout, or `dev` outside one. Filter by release on either path
(`| json | version="v1.2.3"` on stdout lines, the `version` attribute on OTLP records).
Fields to search on:

| Field | Where |
|---|---|
| `call_id` | every line about a call (`call_…`, the id consumers see) |
| `consumer` | every line about a call, trunk or DID |
| `trunk` | the trunk id on trunk registry, OPTIONS prober and REGISTER lines |
| `trunk_id` | the trunk id on call lines (session, inbound), matching the API field name |
| `sip_call_id` | every call line once the Call-ID is known (outbound: from the first line; inbound: from `inbound call routed`), and SIP-level lines; matches the `Call-ID` header in `sngrep` |
| `request_id` | control API lines; also returned as `X-Request-Id` |
| `external_ip`, `sip_udp_port`, `sip_tcp_port`, `rtp_ports`, `control_addr`, `ops_addr`, `global_channels`, `session_expires`, `allowed_destination_prefixes`, `consumers` (each with `reserved_channels`, `max_channels`, `cps`) | the `starting` line; risky settings follow as `WARN` lines (development switches, no destination allowlist, a consumer that can take every channel) |
| `error` | the failure, on every warning or error line that has one |
| `trace_id`, `span_id` | every line made inside a span (lower-case hex, sampled or not): the request's span on control API lines, the call's span on every call line. Absent when OpenTelemetry is off. Over OTLP they are the record's own trace fields |

Call lines worth a dashboard (all at `info`):

| `msg` | When | Fields besides `call_id`, `consumer`, `trunk_id`, `sip_call_id` |
|---|---|---|
| `call ended` | once per call that got a 1xx (outbound) or was routed (inbound) | `direction`, `status`, `reason` (empty when none), `ended_by`, `answered`, `ending` (the internal end path), `sip_status` and `q850` (as received from the trunk, or as we sent inbound; 0 for none), `ring_ms`, `talk_ms`; `pdd_ms` (outbound: INVITE to first 18x), `answer_delay_ms`, `first_audio_ms`, `rtp_packets_in`, `rtp_packets_out`, `rtp_loss_ratio`, `rtp_max_jitter_ms`, `media_ws_losses`, `media_ws_reconnects`; `trace_id` and `span_id` of the call span when tracing is on |
| `call failed before any provisional response` | once per outbound call that ended before any 1xx (the dial got `auth_rejected`, `refused`, `rate_limited` or `not_sent`) | `code` (the API error code), `sip_status` (0 when nothing was received), `q850`, `status`, `reason`, `transport` (`response`, `transport_error`, `no_response`, ...) |
| `inbound call routed` | once per inbound INVITE matched to a DID | `did` (this line has no `call_id` yet: match it on `sip_call_id`) |
| `inbound INVITE cancelled before it was routed` | the caller's CANCEL was there before the edge had taken the INVITE: the trunk got 487, and there is no call, no offer, no callback and no count in `sip_invites_total` | `source` (none of the call fields but `sip_call_id`) |
| `ending call` | when the edge or the consumer ends a call | `ending` |

The same outcomes are counted in `sip_calls_ended_total{consumer,direction,status,reason}`.

Secrets (tokens, callback secrets, trunk passwords) never appear in logs, on standard output
or over OTLP: they are a type that logs as `[REDACTED]`. Logs still contain telephone numbers and IP addresses, which are personal
data: limit who can read them and how long they are kept.

To follow one call: find its `call_id` in the consumer's records, search the logs for it, take
the `sip_call_id`, and look that up in `sngrep` or a pcap. With tracing on, the `trace_id` of
any of its lines opens the call's trace, and the trace's id finds every line of the call.

## 8. Secrets

| Secret | Where it lives | Rotation |
|---|---|---|
| Admin token (`GOSSIP_ADMIN_TOKEN`) | a file named by `GOSSIP_ADMIN_TOKEN_FILE` (Docker secret), from your secret store | change and restart (with drain) |
| Consumer control tokens (`…_TOKENS`) | a file named by `…_TOKENS_FILE` | list old and new (two values), restart, let the consumer switch, remove the old one, restart |
| Callback secrets (`…_CALLBACK_SECRETS`) | a file named by `…_CALLBACK_SECRETS_FILE` | as in [`api/signing.md`](../api/signing.md) §7: add the new secret next to the old, consumer deploys it, remove the old |
| Trunk digest passwords | GosSIP memory only, pushed by consumers | consumers re-push the trunk |
| AWS credentials | instance role (IMDSv2), never in the environment | automatic |

Rules:

* Every secret variable has a `_FILE` variant (`GOSSIP_ADMIN_TOKEN_FILE`,
  `GOSSIP_CONSUMER_<ID>_TOKENS_FILE`, `GOSSIP_CONSUMER_<ID>_CALLBACK_SECRETS_FILE`): the edge reads
  the value from that file (surrounding white space, such as a final newline, is trimmed; two
  values are comma-separated as usual). Setting both a variable and its `_FILE` is refused at
  start-up. Use the files: a secret in the environment is visible to anyone who can run
  `docker inspect` or read `/proc/<pid>/environ`. Trunk passwords never touch the environment;
  they arrive through the API.
* The compose file mounts the files as Docker secrets under `/run/secrets/`, from
  `deploy/secrets/` on the host (ignored by git). Compose bind-mounts them with their host owner
  and mode, and the edge runs as uid 65532, so write them at deploy time from AWS Secrets Manager
  or SSM Parameter Store with `chown 65532:65532` and `chmod 0400`, in a directory of mode
  `0700`. `gossip.env` then holds no secrets (as `gossip.env.example` shows) but keep it out of
  git all the same (the repository ignores `.env` files).
* Every token and secret must be at least 32 characters, printable ASCII, no spaces, and every
  value must be unique: no token or callback secret may equal another token, the admin token or
  another consumer's callback secret (start-up refuses duplicates and names only the
  variables, ADR 0041). Generate them with
  `openssl rand -hex 24` (48 characters).
* The instance role needs `s3:PutObject` (and `s3:GetObject` for presigned recording URLs) on
  each consumer's `bucket/prefix*`, plus `kms:GenerateDataKey` and `kms:Decrypt` if a bucket
  uses SSE-KMS. Each consumer's bucket policy must allow the role.
* Bucket names are global and the ARN in the role policy does not name the account, so a
  bucket that is deleted (or a name that is mistyped) can be created by anyone, who could then
  receive recordings. Guard against it twice:
  * set `GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER` to the 12-digit account id that owns the
    bucket. It is stored with each recording when the recording starts, next to its bucket,
    region and key, and every upload of that recording sends it as `ExpectedBucketOwner`, even
    after the consumer's bucket or owner has changed; S3 answers 403 if another account owns
    the bucket (the upload is retried and alerts like any failed upload). Recordings spooled
    by a version before this rule have no stored owner: they are sent with the owner
    configured now for their bucket, if any, and the start-up scan logs a warning for each
    (`no stored bucket owner`). A bucket without an owner draws a start-up warning.
    Presigned download URLs do not carry it (see ADR 0041 and ADR 0042);
  * add an `s3:ResourceAccount` condition to the instance role's S3 statement, listing the
    accounts that own the recording buckets, for example
    `"Condition": {"StringEquals": {"s3:ResourceAccount": ["111122223333"]}}`. Treat it as
    required, not optional: it is the guard that still holds when an owner was never set.
* Changing a consumer's recording bucket. Recordings already in the spool keep the bucket,
  region, key and owner they started with; they are never moved to the new bucket. So:
  1. Create the new bucket and its bucket policy, and add it to the instance role (and to the
     `s3:ResourceAccount` list if it is in another account) before changing
     `GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET` (and `_REGION`, `_PREFIX`, `_BUCKET_OWNER`).
  2. Keep the old bucket, its bucket policy and the role's grant for it until the consumer's
     spool is empty: no `<call_id>.json` for that consumer in the spool root
     (`grep -l '"consumer":"<id>"' <spool>/*.json`), and `sip_recording_spool_files` has come
     down. A recording can stay in the spool up to `GOSSIP_RECORDING_MAX_SPOOL_AGE`
     (default 168 h) while uploads fail.
  3. Only then delete the old bucket and remove its grant. Deleting it earlier sends the
     remaining recordings to a name anyone can re-create; with the owner stored and
     `s3:ResourceAccount` set they are refused (403) and end in `failed/` with a `recording`
     callback `status: failed`, instead of reaching another account.
* With host networking the container reaches IMDSv2 with the default hop limit of 1.
* The recording spool holds secrets too: each `<call_id>.json` (and each crash-recovery journal
  entry in `journal/`) stores the call's callback URLs, which may carry a consumer's token in
  their query string. GosSIP creates spool files with
  mode `0600` in `0750` directories; keep the spool volume (and its backups, and anything
  copied out of `failed/`) as private as `gossip.env`.

### Consumer TLS

Consumer URLs (callbacks, inbound offers, media WebSockets) must be `https://` and `wss://` in
production (`GOSSIP_ALLOW_INSECURE_URLS` is refused on a production configuration). The edge
verifies the consumer's certificate against:

* the **system roots** of the image (distroless ships Debian's `ca-certificates`), which is
  enough when the consumers sit behind a certificate from a public CA, for example an internal
  ALB with an ACM certificate. This is the simplest option;
* plus a **private CA** when the consumers use one: put its PEM bundle on the host, mount it
  read-only and set `GOSSIP_CONSUMER_CA_FILE` (see the commented lines in
  `deploy/docker-compose.yml`). The certificates are **added** to the system roots for consumer
  connections only; start-up refuses a file that cannot be read or holds no PEM certificate.

Go also honours `SSL_CERT_FILE` and `SSL_CERT_DIR` on Linux, and the edge's consumer client uses
them (tested). Prefer `GOSSIP_CONSUMER_CA_FILE`: `SSL_CERT_FILE` **replaces** the system bundle
for the whole process, including S3 uploads, so it must then hold the public roots too;
`SSL_CERT_DIR=/etc/ssl/certs:/etc/gossip/ca` adds a directory but needs the files named by
their subject hash. A certificate error shows up as callbacks retried and dropped
(`sip_callbacks_dropped_total`), offers timing out, and calls ending `stream_unavailable`, with
`x509: certificate signed by unknown authority` in the logs.

### Toll fraud controls

A leaked consumer token can dial any number the trunk accepts, up to the trunk's CPS and
channels, for up to `max_duration_s` (4 h) per call. Limit what can be dialled:

* `GOSSIP_ALLOWED_DESTINATION_PREFIXES` (for example `+91`): an edge-wide allowlist checked on
  every outbound dial **in addition to** each trunk's `allowed_prefixes`. A number must match
  both, else `403 destination_not_allowed` and nothing is sent; the error's
  `details.allowed_prefixes` is the effective list. Empty allows any destination and logs a
  warning at start-up.
* Each trunk's `allowed_prefixes` (pushed by the consumer): ask consumers to push them with
  the destinations they need, for example `["+91"]`.
* Each trunk's `allowed_caller_ids` (pushed by the consumer): the E.164 prefixes allowed in
  `from`, for example the numbers the carrier assigned (Indian CLI rules). A dial with another
  caller id gets `400 invalid_request` (`details.field: from`,
  `details.problem: caller_id_not_allowed`) and nothing is sent. Empty allows any caller id.
* Watch `sip_control_requests_total{route="POST /v1/calls",code="403"}` and the trunk
  provider's spend alerts.

DID ownership: each consumer claims the numbers it owns with `PUT /v1/dids/{number}`; the edge
enforces that a number has exactly one owner at a time (the first claim wins, another consumer
gets `409 did_owned_by_other_consumer`) and caps each consumer at
`GOSSIP_CONSUMER_<ID>_MAX_DIDS`. A dispute over a number is settled between the consumers: the
holder deletes its DID, then the other claims it.

DID tables are empty after every start (ADR 0003), so without more the first consumer to
re-push after a restart wins every number it claims, including the other's, and takes their
inbound calls. With two or more consumers, set `GOSSIP_CONSUMER_<ID>_DID_PREFIXES` for each
(the E.164 ranges the consumer owns, comma-separated; ADR 0039): a claim outside them gets
`403 destination_not_allowed` (`details.reason: did_outside_consumer_prefixes`, counted in
`sip_did_puts_total{result="not_allowed"}`), whatever the push order. A start-up warning names
each consumer without it. Add a range when a consumer buys or ports numbers outside its ranges;
until then its PUTs for those numbers are refused.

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
  The default of 5 CPS is low for a predictive dialler; set it per contract.
* Memory: measure the binary's RSS under SIPp at expected peak in staging (with wss and
  recording on), then set the compose `mem_limit` with headroom and `GOMEMLIMIT` to about 90 %
  of it. An OOM kill is a crash (section 5, "Edge crash").

### Channel quotas

With two or more consumers, `GOSSIP_CONSUMER_<ID>_RESERVED_CHANNELS` defaults to 0 and
`MAX_CHANNELS` to `GOSSIP_GLOBAL_CHANNELS`, so **one consumer can take every channel** and starve
the others (a start-up warning names each consumer in that state). Give every consumer either a
reservation or a ceiling below the global one; usually both:

| Setting | Recommended |
|---|---|
| `GOSSIP_GLOBAL_CHANNELS` | the capacity sold by the trunks (and sized for the host) |
| `…_RESERVED_CHANNELS` | what the consumer must always get, for example its committed peak; the sum over consumers ≤ `GOSSIP_GLOBAL_CHANNELS` (start-up refuses more) |
| `…_MAX_CHANNELS` | `GOSSIP_GLOBAL_CHANNELS` minus the other consumers' reservations, or lower to cap a campaign |
| `…_CPS` | the consumer's contract; the trunk's own `cps` still applies |

For example, 200 channels shared by a dialler and a voice bot: `AGENCY_RESERVED_CHANNELS=60`,
`AGENCY_MAX_CHANNELS=150`, `VOICE_CORE_RESERVED_CHANNELS=40`, `VOICE_CORE_MAX_CHANNELS=140`
(as in `gossip.env.example`): each always gets its reservation, and the 100 unreserved channels
are shared up to each ceiling.

**Inbound admission (ADR 0038).** An inbound call takes its channel at the INVITE, before the
caller has shown it can receive our replies: a spoofer who forges a carrier's address can send
INVITEs for a public DID and never ACK our 200, and each would hold a channel for the offer and
up to 32 s of ACK wait. Three edge-wide limits bound this; they refuse with SIP 503 and
`Retry-After: 1`, counted in `sip_limit_refusals_total{limit}`:

| Setting | Default | Limit label |
|---|---|---|
| `GOSSIP_INBOUND_CPS_PER_TRUNK` | 10 new inbound calls per second per trunk (burst 10), separate from the trunk's outbound `cps` | `inbound_trunk_cps` |
| `GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK` | 20 calls per trunk between INVITE and ACK | `inbound_unconfirmed_trunk` |
| `GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER` | 50 such calls per consumer over all its trunks | `inbound_unconfirmed_consumer` |

A real call is unconfirmed only from its INVITE to the ACK of our 200, normally well under the
offer budget (`GOSSIP_OFFER_BUDGET`, 4 s), so the defaults leave room for about 5 inbound calls
per second per trunk even with a slow consumer. Raise them for a trunk with more inbound
traffic than that; do not set them to 0 on an edge reachable from the internet. The caps apply
on top of reservations: a consumer below its reservation can still be refused by them, so a
flood aimed at one consumer's DIDs does not reach the other consumer's channels.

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

**UDP receive limit: 32 KiB.** The edge reads each UDP datagram into a 32 KiB buffer
(sipgo's), so a datagram of 32 768 bytes or more is dropped before parsing and counted as
`sip_unknown_source_drops_total{transport="udp",reason="too_large"}` (ADR 0042). The edge itself
may send larger UDP messages; a trunk that sends SIP messages over 32 KiB (very long
Record-Route chains, huge SDP) must use `transport: tcp`.

**Control and ops HTTP servers.** Each keeps at most `GOSSIP_HTTP_MAX_CONNS` (1024) connections
and `GOSSIP_HTTP_MAX_CONNS_PER_IP` (256) from one client IP; more are closed at accept. Request
headers are limited to 64 KiB. A `401` (and the `429` of the failed-authentication throttle)
closes the connection. Raise the per-IP cap if a consumer keeps more connections open (about
its calls per second times `GOSSIP_DIAL_RESPONSE_TIMEOUT`, plus its keep-alive pool).
Connections closed at accept are counted in `sip_http_connections_refused_total` (`component`
control or ops, `reason` per_ip or total); any per_ip count on the control server means a
consumer, or two consumers behind one NAT address, needs the per-IP cap raised.

**SIP over TCP.** Connections are bounded so a client cannot exhaust file descriptors:

| Variable | Default | Effect |
|---|---|---|
| `GOSSIP_SIP_TCP_IDLE_TIMEOUT` | `10m` | a connection, accepted or dialled, with nothing received for this long is closed |
| `GOSSIP_SIP_TCP_FIRST_MESSAGE_TIMEOUT` | `30s` | an accepted connection that has not sent a complete SIP message by then is closed |
| `GOSSIP_SIP_TCP_MAX_CONNS_PER_IP` | `32` | more connections from one source IP are closed at accept |
| `GOSSIP_SIP_TCP_MAX_CONNS` | `4096` | more connections in total are closed at accept |

A TCP connection that carries a live dialog is never closed by the idle timeout: while any
call uses it (outbound or inbound, with the trunk on the other end), the edge keeps pushing
its idle deadline forward, so a call longer than `GOSSIP_SIP_TCP_IDLE_TIMEOUT` with no SIP
traffic (no re-INVITE, no session-timer refresh) is not cut with `transport_error`. The
timeout applies again once the connection's last call has ended. Connections that are opened
again to a caller's Contact port after it closed its own (below) are not covered.

Connections refused by the caps are counted in
`sip_unknown_source_drops_total{transport="tcp",reason="too_many_connections"}`; a steady rate
from a trunk IP means the trunk opens more parallel connections than allowed (raise the per-IP
cap) or leaks them. Requests of a live dialog, named by its Call-ID and the edge's own tag,
take from a bucket of their own that a spoofer without that tag cannot reach, so a flood from a
spoofed trunk address cannot cut its live calls (ADRs 0007, 0042).

**Inbound TCP calls do not depend on the INVITE's connection.** Some SBCs close the connection
after the INVITE transaction. The call stays up: requests we send in the dialog (BYE,
re-INVITE, UPDATE) use the caller's connection while it is open and otherwise open a new one to
the caller's source IP at its Contact port (5060 when the Contact has none). Open TCP 5060
outbound to those addresses (section 1). Outbound TCP calls still end if their connection
fails.

**Media liveness.** An answered call with no RTP from the trunk for `GOSSIP_NO_RTP_TIMEOUT`
(default 30 s) ends `media_timeout`. Every packet from the latched source counts, including
comfort noise (payload type 13, RFC 3389) and payload types the edge does not decode: a trunk
with silence suppression that sends only comfort noise while the callee is quiet keeps the
call up. Comfort noise from the exact SDP address also latches, like a first audio packet, so a
peer that silence-suppresses from its first packet (muted caller, IVR waiting) stays up;
comfort noise from any other address never latches. Comfort noise is not played to the consumer; it hears silence frames instead. The
edge does not offer comfort noise in its SDP.

**Session timers (ADR 0024, RFC 4028).** Outbound INVITEs ask the trunk to refresh
(`Session-Expires: <GOSSIP_SESSION_EXPIRES>;refresher=uas`, default 600 s, `Min-SE: 90`). The
interval also bounds how long a trunk keeps a leg up after an edge crash (section 5). For every request from the trunk (the
initial INVITE and later re-INVITEs and UPDATEs) RFC 4028 §9 applies: a trunk that does not list
`timer` in `Supported` gets no `Require: timer` and `refresher=uas`, so the edge refreshes at
half the interval (UPDATE if the trunk allows it, else re-INVITE, same SDP); a refresh without
`Session-Expires` keeps the running timer and the edge echoes it in its 2xx. A call whose
refresh fails, or that is not refreshed in time, ends `completed` / `session_expired`.


## 13. OpenTelemetry (Grafana Cloud)

GosSIP can export traces, metrics and logs over OTLP/HTTP to Grafana Cloud (or any OTLP
collector), next to the Prometheus page and the stdout logs, which do not change. Decisions:
ADRs 0032 (export), 0033 (logs), 0034 (spans), 0035 (sampling) and 0036 (number masking);
detail in [`telemetry-design.md`](telemetry-design.md).

### 13.1 Variables and set-up

Nothing is exported unless `OTEL_ENABLED=true`. With it, the edge refuses to start (exit 2,
one line per variable) unless `OTEL_EXPORTER_OTLP_ENDPOINT` and `OTEL_SERVICE_NAME` are set
and valid. The other `OTEL_*` values are checked even while the switch is off, so a typo shows
up before it matters; while it is off, any of them that is set draws a start-up warning naming
it. Any `OTEL_*` variable not listed here is ignored: the SDK's own environment handling is
overridden.

| Variable | Default | Notes |
|---|---|---|
| `OTEL_ENABLED` | `false` | the switch |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | — | base URL; `/v1/traces`, `/v1/metrics` and `/v1/logs` are appended to its path. `https://`, or `http://` only to `127.0.0.1`, `::1` or `localhost` (a local collector or Alloy). No credentials, query or fragment |
| `OTEL_EXPORTER_OTLP_HEADERS` (`_FILE`) | — | `name=value` pairs, comma-separated, values percent-decoded. A secret: use the `_FILE` variant with a Docker secret. Never logged, never in an error, never on any page |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | the only value accepted; `grpc` and `http/json` are refused |
| `OTEL_SERVICE_NAME` | — | `gossip` (production), `gossip-Staging`, `gossip-Dedicated`; any other name is a development deployment that the Grafana rules do not select |
| `OTEL_RESOURCE_ATTRIBUTES` | — | extra resource attributes, `key=value,…`; `service.name`, `service.version` and `service.instance.id` are refused. `deployment.environment.name=…` here overrides the environment derived from the service name |
| `OTEL_METRIC_EXPORT_INTERVAL` | `60000` | milliseconds (or a duration such as `60s`), 5 s to 10 min |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `parentbased_traceidratio`, `1.0` | ADR 0035; `jaeger_remote` and `xray` are refused |
| `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER` | `otlp` | `otlp` or `none`, per signal |
| `GOSSIP_LOG_STDOUT` | `true` | `false` only with OTLP logs on (section 13.2) |

Every signal carries one resource: `service.name`; `service.version` (the build version);
`service.instance.id` (the boot id, a new value at each restart, the same as in the `ready` and
`stopped` lines); `deployment.environment.name` and `deployment.environment` (`production`,
`staging`, `dedicated` or `development` from the service name, unless set in
`OTEL_RESOURCE_ATTRIBUTES`); `host.name`, `host.arch`, `os.type`; `telemetry.sdk.*`.

**Grafana Cloud.** In the Grafana Cloud portal, open the stack's *OpenTelemetry* tile: it
shows the OTLP endpoint (`https://otlp-gateway-prod-<region>.grafana.net/otlp`) and the
instance id, and creates an access policy token with the `metrics:write`, `logs:write` and
`traces:write` scopes. Then, on the edge host:

```sh
# The header value is "Basic " + base64("<instance id>:<token>"), the space percent-encoded.
printf 'Authorization=Basic%%20%s\n' "$(printf '%s:%s' "$INSTANCE_ID" "$TOKEN" | base64 -w0)" \
  > deploy/secrets/otel_headers
chown 65532:65532 deploy/secrets/otel_headers && chmod 0400 deploy/secrets/otel_headers
```

uncomment the `otel_headers` secret in [`docker-compose.yml`](../deploy/docker-compose.yml)
and the OpenTelemetry block in `gossip.env`:

```sh
OTEL_ENABLED=true
OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp-gateway-prod-ap-south-1.grafana.net/otlp
OTEL_EXPORTER_OTLP_HEADERS_FILE=/run/secrets/otel_headers
OTEL_SERVICE_NAME=gossip
```

and restart with the usual drain (section 5). The host needs outbound TCP 443 to the
endpoint's host; the exporters use the system roots and honour `HTTPS_PROXY`. The `starting`
line shows `otel_enabled`, `otel_endpoint_host` (scheme and host only), `otel_service_name`,
`otel_signals` and `otel_sampler`, never the headers. Rotate the token by rewriting the secret
file and restarting.

### 13.2 Logs: stdout and OTLP

Logs go to standard output, to OTLP, or both (ADR 0033); section 7 lists the variables
(`GOSSIP_LOG_STDOUT`, `OTEL_LOGS_EXPORTER`) and the fields. In short: keep both on where nothing
collects the container's standard output; where a host agent (Alloy, Promtail) already ships
standard output to Loki, set either `GOSSIP_LOG_STDOUT=false` or `OTEL_LOGS_EXPORTER=none`, so
that each line is stored once. Severity maps to OTLP as `DEBUG`→5, `INFO`→9, `WARN`→13,
`ERROR`→17. Secrets are `[REDACTED]` on both paths, and every line made inside a span carries
`trace_id` and `span_id`, so Loki's derived field links a line to its trace.

### 13.3 Traces and trace ids

**Calls.** Every call is one `call` span from the moment the edge takes it on (outbound: `Dial`, after
limits, as a child of the `POST /v1/calls` span and so of the consumer's `traceparent`;
inbound: a new trace at the routed INVITE) to its teardown. Its children are short:
`sip.invite` around the INVITE transaction (with `sip.provisional`, `sip.challenge` and
`sip.final` events), `inbound.offer`, `media_ws.connect`, `callback.deliver`,
`recording.finalise` and `recording.upload`; they reach Tempo within seconds, while the `call`
span itself arrives only when the call ends (up to `max_duration` later). Its events mark the
milestones (`sip.ringing`, `sip.answered`, `sip.ack`, `rtp.started`, `media_ws.open`,
`rtp.first_in`, `rtp.first_out` (the consumer's first audio towards the trunk), `media_ws.lost`/`resumed`, `recording.started`, `sip.cancel.*`, `sip.bye.*`,
`call.ended`) and its end attributes the outcome and media summary (`status`, `reason`,
`pdd_ms`, `answer_delay_ms`, `first_audio_ms`, `rtp_loss_ratio`, `rtp_max_jitter_ms`,
`media_ws_losses`, ...). Find a call with TraceQL `{ span.call_id = "call_…" }`. Numbers appear
only masked (`to_masked`, `from_masked`, `did_masked`: country code and last two digits, ADR
0036), and no IP address: span `sip_call_id` is, for an outbound call, our Call-ID's local
part (before the `@`, at most 64 bytes); for an inbound call it is a fingerprint (`h-` and 16
letters, new at every start) because the trunk's Call-ID can carry the caller's number or the
carrier's address (ADR 0040). About 1 outbound call in 200 gets a fingerprint too: its
local part holds a run of seven digits, which could read as a number. Log lines keep the
full Call-ID. To go from a trace to the
packets, take the full value from the call's log lines by `trace_id` and filter `sngrep` on
it; for an outbound call the local part on the span is enough (its filters match a
substring). An INVITE refused before a call exists (no DID, draining, a limit) is a lone root
`sip.invite` span with `result`. The traceparent is stored with the journal entry, the
recording spool item and the callback outbox, so an upload or recording callback after a
restart, and the `call.recover` span of a crash recovery (linked to the start-up's
`journal.recover`), stay in the call's trace. Every log line of a call carries its
`trace_id` whether or not the trace was sampled.

**Control API and consumer HTTP.** Every control API request (except `GET /v1/health`, which
monitors poll) is a SERVER span named after its route (`POST /v1/calls`, `GET /v1/trunks/{trunk_id}`,
`unmatched` for no route), continuing the consumer's `traceparent` when it sent one. The
response carries `X-Gossip-Trace-Id` next to `X-Request-Id`: when a consumer reports a problem,
ask for both and open the trace by id in Tempo. Spans record method, route, status,
`request_id`, `consumer` and the API error code (`error.type`), never the path, query, client
address or headers. Each callback attempt is a `callback.deliver` span (`event`, `attempt`,
`outcome` delivered/retry/dropped, `reason`, status), each inbound offer attempt an
`inbound.offer` span (`outcome` answered/invalid/refused/timeout/error), and each media socket
upgrade a `media_ws.connect` span (`reconnect`, `outcome` open/refused/timeout/error); all three
carry `traceparent` to the consumer and sit under the call's span. Callbacks restored from the
outbox after a restart keep the call's trace. Attempts of the `edge-started` callback belong to no
call: each is a root span without `call_id`. TraceQL: `{ name = "callback.deliver" && span.outcome = "dropped" }`.

### 13.4 Metrics in Mimir


With `OTEL_ENABLED=true` (and `OTEL_METRICS_EXPORTER` not `none`) every metric of
[`metrics.md`](metrics.md) is also pushed over OTLP every `OTEL_METRIC_EXPORT_INTERVAL`
(default 60 s); the Prometheus page at `GET /metrics` is unchanged. Grafana Cloud's Mimir
names OTLP metrics with `prometheus/otlptranslator` (`UnderscoreEscapingWithSuffixes`):
counters end in `_total`, unit `s` adds `_seconds`, `By` adds `_bytes`, a gauge with unit `1`
gets `_ratio`. GosSIP picks names and units so that **the Mimir name equals the Prometheus
name** for every metric (the "OTLP name" column of `metrics.md`; a test fails on any
difference), so a query works on both paths. What differs:

* Mimir adds `service_name` (`gossip`, `gossip-Staging`, `gossip-Dedicated`, …),
  `deployment_environment`, `job` (= `service_name`) and `instance` (= the boot id, new at
  every start) to every series. Select a deployment with `service_name`, never with `instance`;
  `sum by (service_name, …)` survives restarts.
* The Prometheus client's `process_*` and `go_*` collectors do not reach OTLP. Use
  `gossip_process_start_time_seconds`, `gossip_process_open_fds`, `gossip_process_max_fds`,
  `gossip_go_goroutines` and `gossip_go_memory_heap_bytes` (on both paths, `consumer="none"`).
* `up` does not exist; a deployment that stopped reporting is one whose `gossip_build_info`
  disappeared.
* Histograms arrive as classic histograms (`_bucket`, `_sum`, `_count`). A histogram sample
  recorded inside a sampled call (call setup, media summary, offer, callback and upload
  attempts) carries the call's trace id as an exemplar: Grafana shows it as a point that links
  to the trace in Tempo.
* The `gossip_otel_*` families (export health) exist only while OTLP is on. Each process sends
  them with its other metrics, so a process that cannot export at all shows the failure only in
  its `telemetry export failing` log lines and on its Prometheus page; the alerts
  `GossipTelemetryExportFailing` and `GossipTelemetryDropping` (§6) read them.

Labels are a closed set (`consumer`, `direction`, `trunk`, `result`, `outcome`, `event`,
`reason`, `limit`, `component`, …; `metrics.md`): never a call id, phone number, IP address
or URL. The meter refuses to start with any other label key, so series counts stay bounded by
consumers × trunks (`MAX_TRUNKS`) × closed enums.

### 13.5 Grafana alert rules and dashboard

The Grafana Cloud side is code in [`grafana/`](../grafana/README.md): a Terraform root module
with its own S3 state key (`gossip/grafana/terraform.tfstate`), the rules as data in
`grafana/rules/gossip-rules.yaml`, and the dashboard **GosSIP — Overview** (`/d/gossip-overview`).
Every alert of §6 has a Grafana-managed counterpart with the same name, `for` and threshold, on
the OTLP (Mimir) metric names and selecting `service_name=~"gossip(-.+)?"`; `GossipDown` becomes
`GossipNotReporting` (no export for 10 minutes), the restart and fd rules read
`gossip_build_info` and `gossip_process_*`, and the host rules need node_exporter series from a
host agent (`host_rules_enabled`). Alerts carry `severity` (critical/warning), `deployment`
(from the `-Staging`/`-Dedicated` suffix), `service = gossip` and `component`, so the consumer's
notification policy routes them on a shared stack; `manage_routing = true` creates GosSIP's own
Slack routing on a stack of its own. Apply by hand (`grafana/README.md`, "Apply"); CI only runs
`terraform fmt`/`validate`, `go test ./grafana` and `promtool check rules`. To find a call:
paste its `call_id` (or a `trace_id` from a log line or the test portal) into the dashboard's
**Find a call** row.

### 13.6 Triage: trace, then logs, then sngrep

When a consumer reports a call, or an alert points at calls, work from the widest view to the
narrowest: the trace says what happened and where the time went, the log lines say why, and
`sngrep` shows the SIP exactly as it crossed the wire. The dashboard's **Find a call** row
(section 13.5) does steps 1 and 2 from one `call_id` or `trace_id`.

1. **Trace, in Tempo.** Ask the consumer for the call's `call_id` and, for an outbound call,
   the `X-Gossip-Trace-Id` of its `POST /v1/calls` response (a consumer that sends
   `traceparent` already has it: it is its own trace id). Open the trace by id, or search
   TraceQL `{ span.call_id = "call_…" }` (an inbound call has no consumer trace: search by
   `call_id`, or find the call's log lines by the carrier's Call-ID and take their
   `trace_id`: span `sip_call_id` of an inbound call is a fingerprint, ADR 0040). Read the `call`
   span first: its end attributes give the outcome (`status`, `reason`, `ended_by`,
   `sip_status`, `q850`) and the measurements (`pdd_ms`, `answer_delay_ms`, `first_audio_ms`,
   `rtp_loss_ratio`, `rtp_max_jitter_ms`, `media_ws_losses`); its events give the timeline
   (`sip.ringing` → `sip.answered` → `sip.ack` → `media_ws.open` → `rtp.first_in` → …
   → `call.ended`). Then the child that failed or took the time:

   | Symptom | Look at |
   |---|---|
   | dial refused or slow to ring | `sip.invite`: `sip.provisional`, `sip.challenge` and `sip.final` events, `sip_status`, `q850`, `transport` |
   | answered but silent | `call` events `rtp.first_out` / `rtp.first_in` / `media.first_consumer_audio` (which one is missing), `rtp_packets_in` / `_out` |
   | stream dropped | `media_ws.connect` (`outcome`, `reconnect`, status), `call` events `media_ws.lost` / `media_ws.resumed` |
   | callback missing or late | `callback.deliver` per attempt (`outcome`, `reason`, status, `attempt`) |
   | inbound not offered or declined | `inbound.offer` (`outcome`); a refused INVITE is a lone root `sip.invite` with `result` |
   | recording missing | `recording.finalise` (`bytes`, `truncated`), `recording.upload` per attempt (`error.type`) |

   No trace? Calls may be sampled out (`OTEL_TRACES_SAMPLER_ARG` below 1, ADR 0035) or the
   spans dropped while the collector was down (`gossip_otel_dropped_total`, section 13.7);
   the `call` span also arrives only when the call ends. Go to step 2 by `call_id`: every log
   line of a call carries its `call_id`, and its `trace_id` whether or not it was sampled.

2. **Logs by `trace_id`, in Loki.** From a span, *Logs for this span* (the Tempo datasource's
   trace-to-logs link), or in Explore:
   `{service_name="gossip"} | trace_id="<trace id>"` (OTLP logs keep it as structured
   metadata; for standard output shipped by an agent, add `| json` before the filter), or
   `| call_id="call_…"`. Look for `warn` and `error` lines (`severity_number >= 13`), the
   `call ended` line (section 7: the same outcome and measurements as the span), and take the
   `sip_call_id` (on every call line once known, and on `inbound call routed`).

3. **SIP, with `sngrep` on the edge host, by `sip_call_id`.** It matches the `Call-ID`
   header. Live: `sngrep -d any -c '<sip_call_id>' port 5060` (the match expression filters on
   the message text; `-c` shows only dialogs). From a capture:
   `sngrep -I /var/tmp/gossip.pcap '<sip_call_id>'`. Compare the INVITE, its responses and the
   BYE with what the trace recorded: Via, Contact and `c=` must show the EIP (section 3), a
   `q850` comes from the `Reason` header, and a 401/407 followed by a second INVITE is the
   digest challenge (`sip.challenge`). Media problems that SIP does not explain need a pcap of
   the RTP ports (`tcpdump -i any -w rtp.pcap udp portrange 10000-19999`, the `GOSSIP_RTP_PORTS` range) for the
   duration of a test call.

### 13.7 Export health and when the collector is down

Telemetry never waits for the collector. Spans and log records go through a bounded queue
per signal (4096 items); adding to it never blocks a call, and what does not fit is dropped
and counted. Batches of up to 512 leave every 5 s (spans) or 2 s (logs), one request in flight
per signal, each bounded by 10 s including the exporter's retries; metrics are collected and
sent every `OTEL_METRIC_EXPORT_INTERVAL`, bounded by 30 s. With the collector down, memory
stays bounded by the two queues (about 10 MB) and the edge sends one failing request per batch
interval and signal. Calls, callbacks and recordings are unaffected.

Every loss is counted (`gossip_otel_*` metrics on the Prometheus page, section 13.4, which
keeps working when OTLP does not):

| Reason | Meaning |
|---|---|
| `queue_full` | the queue was full when the item was made (collector slow or down for a while) |
| `export_failed` | the batch's request failed after its retries |
| `shutdown` | still queued when the stop budget ended |

Failed requests are classified as `timeout` (no answer in time: a black-holed endpoint, a
firewall), `rejected` (a 4xx other than 429: usually a wrong token or instance id, 401/403),
`unavailable` (429, 5xx, connection refused or reset) or `other`.

The edge logs `telemetry export failing` (`warn`, with `component` = `traces`, `metrics` or
`logs`, `reason`, the `failures` and `dropped` since the previous line, and the `error` with
any header value removed, for a `Basic` header the decoded instance id and token as well, URLs
cut to their scheme and host, and the collector's answer cut to 200 bytes) at most once a
minute per signal, and `telemetry export recovered` (`info`) after the next success. Items lost without a failed request (`queue_full`, or
`shutdown`) raise `telemetry dropping` (`warn`, with `component`, the `reason` of the drop that
raised it and the items `dropped` since the previous line), within the same limit of one
warning a minute per signal. With `GOSSIP_LOG_STDOUT=false` these lines also go to stderr,
since the OTLP log path may be the one failing (ADR 0033). What to do:

- `rejected`: check the token and the instance id in the headers secret (Grafana Cloud answers
  401 or 403), and the endpoint path (`…/otlp`; a 404 means the path is wrong).
- `timeout` or `unavailable`: check outbound 443 to the endpoint's host from the edge host (a
  security group, a proxy), and the Grafana Cloud status page. Nothing needs restarting: export
  resumes on its own.
- Steady `queue_full` with no failures: the volume outgrows the batches (more than about 800
  spans or 2000 log records a second); lower the sampling ratio (section 13.3) or raise
  `GOSSIP_LOG_LEVEL`.

On SIGTERM the edge logs `stopped`, then flushes the logs, the spans and a final metric
collection, in that order, within what is left of the stop's last step (`HTTPShutdownTimeout`,
5 s), each signal with an equal share of it; the restart is never longer because of telemetry,
and what cannot be sent by then is counted as `shutdown` (the final metric collection, sent
last, carries the drops of the logs and spans).

## 14. Release notes for operators

What to check before you deploy a release that changes configuration. Every variable is also
listed in the [README](../README.md#configuration). A start-up error is printed with the
variable's name (never a secret's value) and the edge exits with status 2, so a deploy that
trips one fails its post-deploy smoke check (section 5): fix the variable, or roll back.

### 14.1 Security audit release (2026-12)

**New variables.**

| Variable | Default | What it does | Can stop start-up? |
|---|---|---|---|
| `GOSSIP_HTTP_MAX_CONNS` | `1024` | Most connections the control server, and separately the ops server, keeps open (ADR 0042). | Only a value outside 1–16384 (two servers at the cap use half of the 65536 descriptors). |
| `GOSSIP_HTTP_MAX_CONNS_PER_IP` | `256` | Most connections from one client IP on each server. Two consumers behind one NAT share it. | Only a value outside 1–16384. |
| `GOSSIP_INBOUND_CPS_PER_TRUNK` | `10` | New inbound calls per second per trunk; above it 503 (ADR 0038). `0` disables. | Only a value outside 0–10000. |
| `GOSSIP_INBOUND_UNCONFIRMED_PER_TRUNK` | `20` | Inbound calls per trunk holding a channel before the ACK. `0` disables. | Only a value outside 0–100000. |
| `GOSSIP_INBOUND_UNCONFIRMED_PER_CONSUMER` | `50` | The same, per consumer over all its trunks. `0` disables; with both at `0` start-up warns. | Only a value outside 0–100000. |
| `GOSSIP_CONSUMER_<ID>_RECORDING_BUCKET_OWNER` | empty | 12-digit AWS account id stored with each recording when it starts and sent as the expected bucket owner on every upload of it (section 8). Empty draws a start-up warning. | Yes: not exactly 12 digits; set without `RECORDING_BUCKET`; two consumers that share a bucket name different owners. |
| `GOSSIP_CONSUMER_<ID>_DID_PREFIXES` | empty (any number) | E.164 prefixes of the DIDs the consumer may claim (ADR 0039). With two or more consumers, each one without it draws a start-up warning. | Yes: an item that is not `+` and 1 to 15 digits. |

**Changed variables.**

| Variable | Change | Can stop start-up? |
|---|---|---|
| `GOSSIP_DIAL_RESPONSE_TIMEOUT` | Now at most `60s` (default `4s`). | Yes, above the maximum. |
| `GOSSIP_OFFER_BUDGET` | Now at most `30s` (default `4s`). | Yes, above the maximum. |
| `GOSSIP_NO_RTP_TIMEOUT` | Now at most `3600s` (default `30s`). | Yes, above the maximum. |
| `GOSSIP_RECORDING_MAX_SPOOL_AGE` | Now at most `720h` (default `168h`). | Yes, above the maximum. |
| `GOSSIP_CALL_RETENTION` | Now at most `168h` (default `24h`). | Yes, above the maximum. |
| `GOSSIP_RECORDING_PRESIGN_TTL` | Maximum `168h` unchanged; now stated in its description. | As before. |
| `GOSSIP_CONSUMER_<ID>_TOKENS`, `GOSSIP_CONSUMER_<ID>_CALLBACK_SECRETS`, `GOSSIP_ADMIN_TOKEN` | Every secret value must be unique: no token or callback secret may equal another token, the admin token or another consumer's callback secret (ADR 0041). | Yes, on any reuse; the error names the two variables. Generate a new value for one of them. |
| `GOSSIP_CONSUMER_<ID>_ALLOWED_URL_PREFIXES`, `_CALLBACK_URL`, `_INBOUND_OFFER_URL` | URLs must be in canonical form: percent-encoded as sent, no `.` or `..` segments, no `;`, backslash, `%2F`, `%2E` or `%5C` in the path (ADR 0041). | Yes; the error shows the URL without userinfo, query or fragment. Rewrite it in canonical form. |
| `GOSSIP_CONSUMER_<ID>_ALLOWED_URL_PREFIXES` | No two consumers may list the same host and port (see below). | Yes. |

**BREAKING for deployments: two consumers on one host and port now stop start-up.** If two consumers' allowed URL
prefixes name the same host and port, for example both behind
`https://gateway.internal:443/…`, the edge refuses to start with

```
GOSSIP_CONSUMER_VOICE_CORE_ALLOWED_URL_PREFIXES: gateway.internal:443 is also allowed for GOSSIP_CONSUMER_AGENCY_ALLOWED_URL_PREFIXES; consumers must not share a host and port
```

The allowlist compares paths, but the server behind a shared host routes paths its own way, so
one consumer could be handed a URL that reaches the other consumer's endpoint, signed by the
edge (ADR 0041). There is no override. Give each consumer its own host name (for example
`agency-hooks.internal` and `voice-core-hooks.internal`, both pointing at the same gateway
if it routes by host) or its own port, update the consumers' callback, offer and stream URLs
to match, then deploy. Hosts are compared without regard to case, with the scheme's default
port filled in, so `host` and `HOST:443` are the same for `https`.

**BREAKING for some URLs: stricter path rule.** Since the second code review of the audit, a
URL path segment that ends in a dot or encoded white space (`a.`, `..%20`, `x%09`), an
encoded NUL (`%00`) or a full-width `.`, `/` or `\` (`%EF%BC%8E`, `%EF%BC%8F`, `%EF%BC%BC`) is
refused (ADR 0041; Windows and IIS servers trim or map them, so the allowlist could be
bypassed). Operators: check every `CALLBACK_URL`, `INBOUND_OFFER_URL` and
`ALLOWED_URL_PREFIXES` before deploying; such a value stops start-up (exit 2). Consumers: a
stream, callback or offer URL of that shape is now `422 url_not_allowed`; tell them before the
release (`docs/consumer-guide.md` §1).

**New start-up warnings** (the edge starts; fix them before go-live): a recording bucket
without `RECORDING_BUCKET_OWNER`; with two or more consumers, a consumer without
`DID_PREFIXES`; both inbound unconfirmed caps at `0`; a consumer named `testportal` on an edge
that does not allow a private external IP.

**Behaviour an operator may notice.** A source that keeps failing bearer authentication gets
429 for its failing requests (valid tokens from the same address are still accepted;
`sip_control_auth_failures_total{reason="throttled"}`). Numbers whose national part starts
with 0 (Italy +39 0…, Côte d'Ivoire +225 0…) are refused on `national` and `national_0`
trunks (ADR 0037); a trunk to such a country needs an `e164_*` format.
