# Test portal runbook

How to set up, use and remove the GosSIP **test portal** (`gossip-testportal`, ADR 0031). It is
written for the tester or operator who runs the phase-0 checks on a real trunk
([`spike-checklist.md`](spike-checklist.md)). The design is in
[`test-portal-design.md`](test-portal-design.md).

Words used here: the **edge** is the `gossip` process; the **portal** is `gossip-testportal`;
the **tester** is the person in the browser with a phone in hand; the **domain** is the
portal's public name, for example `portal.example.com`.

## 1. What it is

The portal is a small web application that acts as one more **consumer** of the edge, with
the consumer id `testportal`. From a browser, a tester can:

* push trunks (from the templates in [`deploy/trunks/`](../deploy/trunks/)) and DIDs;
* dial out, choose what the portal does with the call's audio (echo, tone, silence, a clip,
  or the tester's own microphone and speakers), hang up, send `clear` and `mark`;
* answer inbound calls with a policy per DID (stream, reject, no answer);
* see every signed callback, offer and media WebSocket event of a call, with its signature
  check, as a timeline;
* run the guided spike checks and export the results as the §5 results table.

> **Test only. Tear it down after the test.**
> The portal can place real, paid calls through a real trunk. It is reachable from the
> internet, it holds the `testportal` consumer's token and signing secret, and it has a single
> login. Run it only for the duration of a test, only from the testers' addresses, and
> follow [section 15, Teardown](#15-teardown) the same day. Never run it next to production
> traffic. It refuses to start unless `GOSSIP_TESTPORTAL_ENABLED=true`, and it refuses to start
> without a list of allowed destination prefixes.

How the pieces fit on one host (all with host networking):

```
 tester's browser ──443──► Caddy ──► portal (unix socket) ──► edge control API (private IP:8080)
                            ▲                                   edge ops (private IP:9090)
 edge ──443 (callbacks, offers, media WebSocket) to the EIP ────┘
 trunk ◄──SIP 5060 / RTP──► edge (unchanged)
```

Caddy gets a Let's Encrypt certificate for the domain, lets the edge's addresses reach only
`/gossip/*` (callbacks, offers, media), lets the testers' addresses reach the rest (the web
pages), and answers `403 forbidden` to everyone else.

## 2. The host

Use **the existing staging edge host** (an EC2 instance with an Elastic IP, set up as in
[`operations.md`](operations.md)). The compose file runs the portal and Caddy next to the
edge, and the portal reaches the edge's control API on its private address.

If you need a new host, build it exactly like a staging edge host first (Elastic IP,
`GOSSIP_BIND_IP` = private address, `GOSSIP_EXTERNAL_IP` = EIP, security groups, kernel
tuning, `deploy/gossip.env`, the edge running and healthy), then come back here.

You need on the host: Docker with the compose plugin, `curl`, `openssl`, and a copy of
`deploy/` from the same commit as the images.

Write down these values; the examples below use them:

| Value | Example |
|---|---|
| Elastic IP (EIP) | `203.0.113.10` |
| Private address of the host | `10.0.1.20` |
| Domain | `portal.example.com` |
| Testers' public addresses | `198.51.100.7/32` |
| Trunk signalling and media IPs | from the provider (spike checklist §1) |

## 3. Security groups

The edge's existing rules stay as they are ([`operations.md`](operations.md#2-aws-security-groups)):
SIP (UDP and TCP 5060) and RTP (UDP 10000–19999) **only from the trunk's IPs**; control and
ops only from inside the VPC. Check the trunk under test is in that list.

Add only these inbound rules for the portal, and note them so you can remove them afterwards:

| Rule | Source | Why |
|---|---|---|
| TCP 443 | each tester's address, `/32` | the web pages |
| TCP 443 | the EIP, `203.0.113.10/32` | the edge reaches the portal through its own EIP (callbacks, offers, media WebSocket) |
| TCP 80 | `0.0.0.0/0` | Let's Encrypt HTTP-01 challenge only (Caddy answers nothing else there but a redirect) |

Nothing else is opened. The portal has no TCP port at all: it listens on the unix socket
`/run/gossip-testportal/portal.sock` in the `testportal-run` volume, which only the portal and
Caddy containers mount (`GOSSIP_TESTPORTAL_LISTEN_ADDR=unix:/run/gossip-testportal/portal.sock`).
With host networking, a loopback port would let any process on the host reach the portal
around Caddy's address lists and forge `X-Forwarded-For`; the socket does not. The socket is
mode 0666 in a 0755 directory owned by the portal's user (65532): Caddy runs as root but
without `CAP_DAC_OVERRIDE`, so it needs the "other" bits. On the host the volume lies under
`/var/lib/docker`, which only root can enter.

## 4. DNS

Create an **A record** for the domain pointing at the EIP, with a short TTL (300 s):

```
portal.example.com.  300  IN  A  203.0.113.10
```

Check it from your machine and from the host before you go on:

```sh
dig +short portal.example.com      # must print 203.0.113.10
```

## 5. Configuration and secret files

On the host, in the `deploy/` directory:

```sh
cp testportal.env.example testportal.env               # the portal
cp testportal-caddy.env.example testportal-caddy.env   # Caddy
```

The two services get separate files: Caddy's environment holds only the domain, the ACME
settings and the address lists, never anything of the portal's.

Edit `testportal.env` (the portal) and set at least:

| Variable | Value |
|---|---|
| `GOSSIP_TESTPORTAL_PUBLIC_URL` | `https://portal.example.com` (no path, no trailing slash) |
| `GOSSIP_TESTPORTAL_USERNAME` | the login name, for example `tester` |
| `GOSSIP_TESTPORTAL_EDGE_CONTROL_URL` | `http://10.0.1.20:8080` (the edge's `GOSSIP_CONTROL_ADDR`) |
| `GOSSIP_TESTPORTAL_EDGE_OPS_URL` | `http://10.0.1.20:9090` (the edge's `GOSSIP_OPS_ADDR`) |
| `GOSSIP_TESTPORTAL_ALLOWED_DESTINATION_PREFIXES` | as narrow as the test allows, for example `+91` |

Optional: `GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE` links the trace id on the call page to your
trace viewer (section 10).

Edit `testportal-caddy.env` (Caddy) and set:

| Variable | Value |
|---|---|
| `GOSSIP_TESTPORTAL_DOMAIN` | `portal.example.com`: exactly the host name of `GOSSIP_TESTPORTAL_PUBLIC_URL` (nothing checks this) |
| `GOSSIP_TESTPORTAL_ACME_EMAIL` | an address that reads Let's Encrypt mail |
| `GOSSIP_TESTPORTAL_EDGE_SOURCE_CIDRS` | `203.0.113.10/32 10.0.1.20/32` (EIP and private address, space-separated) |
| `GOSSIP_TESTPORTAL_TESTER_CIDRS` | `198.51.100.7/32` (space-separated) |

While you try the set-up for the first time, uncomment
`GOSSIP_TESTPORTAL_ACME_CA=https://acme-staging-v02.api.letsencrypt.org/directory` in
`testportal-caddy.env` to avoid
Let's Encrypt rate limits; see [Troubleshooting](#17-troubleshooting) before the real test.

Write the secret files the same way as the edge's ([`operations.md`](operations.md#8-secrets)):
one file per secret, owned by uid 65532 (the distroless `nonroot` user that both the edge and
the portal run as), mode `0400`, in `deploy/secrets` (mode `0700`):

```sh
cd deploy
sudo install -d -m 0700 secrets
for f in testportal_password testportal_edge_token testportal_callback_secrets; do
  openssl rand -hex 24 | sudo tee "secrets/$f" >/dev/null     # 48 characters
  sudo chown 65532:65532 "secrets/$f"
  sudo chmod 0400 "secrets/$f"
done
```

* `testportal_password` is the login password (at least 16 characters). Store it in your
  password manager; you need it in section 8.
* `testportal_edge_token` and `testportal_callback_secrets` are read by **both** the edge and
  the portal: they must be the same files.
* The admin view (all trunks, optional drain) needs the edge's admin token: uncomment
  `GOSSIP_TESTPORTAL_ADMIN_TOKEN_FILE` in `testportal.env` and the `admin_token` secret of the
  `testportal` service in `docker-compose.yml`. **Leave it unset unless the test needs it.**
  It puts the edge-wide admin token (drain, every consumer's health) on this
  internet-facing host, and the Admin page then shows every consumer's trunks and their
  health to anyone logged in to the portal. Leave `GOSSIP_TESTPORTAL_ALLOW_DRAIN` off on a
  shared staging edge.

Give every portal secret by its `_FILE` variable. The portal also reads the plain forms
(`GOSSIP_TESTPORTAL_PASSWORD`, `_EDGE_TOKEN`, `_CALLBACK_SECRETS`, `_ADMIN_TOKEN`), but a
value in an env file is in the container's environment and in `docker inspect`. Never put a
secret in `testportal.env`, `testportal-caddy.env` or `gossip.env`, and never commit any of
these files.

## 6. Add the `testportal` consumer to the edge

The portal is an ordinary consumer, so the edge must know it. Copy the commented block at the
end of `testportal.env.example` into `deploy/gossip.env`, uncomment it, and replace the
domain. Keep the quotas small: the portal shares the edge's channels with every other
consumer on the host. While `testportal` is in `GOSSIP_CONSUMERS` the edge logs a start-up
warning (ADR 0041), so an edge that still carries the portal after a test day is visible in
its logs; remove the block when testing ends.

```sh
GOSSIP_CONSUMERS=agency,voice-core,testportal      # the existing list, plus testportal
GOSSIP_CONSUMER_TESTPORTAL_TOKENS_FILE=/run/secrets/testportal_edge_token
GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_SECRETS_FILE=/run/secrets/testportal_callback_secrets
GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL=https://portal.example.com/gossip/callbacks
GOSSIP_CONSUMER_TESTPORTAL_INBOUND_OFFER_URL=https://portal.example.com/gossip/offers
GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES=https://portal.example.com/gossip/,wss://portal.example.com/gossip/media/
GOSSIP_CONSUMER_TESTPORTAL_RESERVED_CHANNELS=0
GOSSIP_CONSUMER_TESTPORTAL_MAX_CHANNELS=4
GOSSIP_CONSUMER_TESTPORTAL_CPS=1
GOSSIP_CONSUMER_TESTPORTAL_MAX_TRUNKS=4
GOSSIP_CONSUMER_TESTPORTAL_MAX_DIDS=10
# Only to test recording (section 14): a bucket the edge's instance role may write to.
# GOSSIP_CONSUMER_TESTPORTAL_RECORDING_BUCKET=gossip-test-recordings
# GOSSIP_CONSUMER_TESTPORTAL_RECORDING_REGION=ap-south-1
# GOSSIP_CONSUMER_TESTPORTAL_RECORDING_PREFIX=testportal/
```

The three URLs must start with exactly the `GOSSIP_TESTPORTAL_PUBLIC_URL` you set in
`testportal.env`. Once the portal runs, its **Status** page (`/`) prints the three lines the
edge needs, worked out from its own public URL: compare them with `gossip.env` character by
character.

In `deploy/docker-compose.yml`, uncomment the two secrets of the `gossip` service:

```yaml
      - testportal_edge_token
      - testportal_callback_secrets
```

Then restart the edge **with a drain** ([`operations.md`](operations.md#planned-restart-deploy)).
This is a short outage for new calls of every consumer on this edge, so agree the time with
them first:

```sh
export GOSSIP_ADMIN_TOKEN="$(sudo cat secrets/admin_token)"
curl -sS -X POST "http://10.0.1.20:8080/v1/admin/drain" \
  -H "Authorization: Bearer $GOSSIP_ADMIN_TOKEN" \
  -H "Content-Type: application/json" -d '{"deadline_s": 120}'
# wait until active_calls is 0
curl -sS "http://10.0.1.20:8080/v1/health" -H "Authorization: Bearer $GOSSIP_ADMIN_TOKEN" | jq .drain
docker compose -f docker-compose.yml stop gossip
docker compose -f docker-compose.yml up -d gossip
curl -sS "http://10.0.1.20:8080/v1/health" -H "Authorization: Bearer $GOSSIP_ADMIN_TOKEN" | jq '{status, boot_id}'
```

A bad consumer block stops the edge with exit code 2 and one line naming the variable:
`docker compose logs gossip`. The new boot id makes every consumer push its trunks and DIDs
again; the portal will do the same once it runs.

## 7. Start the portal and check the certificate

The portal image is built from the same `deploy/Dockerfile` with its own target (the edge
image never contains it). Build and push it as you do the edge image, or, for a short test,
build it from the root of a checkout of the same commit on the host:

```sh
docker build -f deploy/Dockerfile --target testportal \
  --build-arg VERSION="$(git describe --tags --always)" -t gossip-testportal:test .
export GOSSIP_TESTPORTAL_IMAGE=gossip-testportal:test      # or <registry>/gossip-testportal@sha256:<digest>
```

Start the two test-only services (the profile keeps them out of a plain `docker compose up`):

```sh
cd deploy
docker compose -f docker-compose.yml --profile testing up -d
docker compose -f docker-compose.yml --profile testing ps
docker compose -f docker-compose.yml logs testportal caddy
```

The portal logs one line and exits with code 2 if its configuration is wrong (it names the
variable, never a secret value). Caddy logs `certificate obtained successfully` within a
minute.

Check the certificate and the path the edge uses, **from the host**:

```sh
# Issuer and dates (production: an R1x or E-series Let's Encrypt issuer, not "(STAGING)").
echo | openssl s_client -connect portal.example.com:443 -servername portal.example.com 2>/dev/null \
  | openssl x509 -noout -issuer -dates

# The edge's way in: from the host the source is the EIP, so this reaches the portal.
# 401 means the portal answered (the request is unsigned). Caddy's "forbidden" (403) means
# the EIP is missing from GOSSIP_TESTPORTAL_EDGE_SOURCE_CIDRS; a time-out means the security
# group or the hairpin (see Troubleshooting, stream_unavailable).
curl -sS -o /dev/null -w '%{http_code}\n' -X POST https://portal.example.com/gossip/callbacks -d '{}'
```

And from the tester's machine:

```sh
curl -sS https://portal.example.com/healthz     # ok
```

## 8. First login

Open `https://portal.example.com/` in Chrome, Edge or Firefox on the tester's machine. Log
in with `GOSSIP_TESTPORTAL_USERNAME` and the password from `secrets/testportal_password`.
After five wrong passwords from one address within 10 minutes, logins from that address
are locked for five minutes. 100 failures within a minute from all addresses together
lock every login for a minute.

Every page shows the red banner **"Test portal: not for production"**, the edge's version and
boot id, and who is logged in. The **Status** page (`/`) shows:

* the edge's health (status, version, boot id, start time, drain) and `/readyz`;
* the trunks of the `testportal` consumer and their states;
* the last sync: boot ids seen and the result of the last re-push;
* the edge settings the portal expects (the three URL lines of section 6).

Sessions end after 30 minutes idle or 8 hours in all. Press **Sign out** (at the end of the
navigation bar) when you finish.

## 9. Push a trunk

Open **Trunks** (`/trunks`) and start a new trunk from a template
(`/trunks/new?template=<name>`). The form is filled from [`deploy/trunks/`](../deploy/trunks/);
replace every `REPLACE-ME` value with the provider's data (spike checklist §1) and give the
trunk an id, for example `vobiz-1`.

**VoBiz (digest, template `vobiz-digest`):**

* `host` and `port` of the VoBiz trunk domain, `transport` `udp`;
* `auth.mode` `digest`, `username` and `password` from VoBiz; set `realm` only if VoBiz asks;
* `register.enabled` true only if VoBiz requires REGISTER (spike check 2.2), with the contact
  user they give;
* `inbound_source_cidrs`: VoBiz's signalling IPs; `allowed_prefixes`: `+91`.

**Direct telco, IP authentication (template `telco-ip-auth`):**

* `host` is the telco's signalling IP, `auth.mode` `ip`, no register;
* `number_format` and `caller_id_header` as the telco requires (spike check 2.4);
* `inbound_source_cidrs`: every signalling IP the telco sends from.

The portal checks the body against the API schema before it sends it, then shows the edge's
answer verbatim (including typed errors such as `422`). The trunk password is write-only: it
is never shown again, and the edit form leaves it empty ("leave empty to keep"). After an
edge restart the portal pushes its trunks and DIDs again by itself. After a **portal**
restart, the portal no longer holds its trunks (the passwords were in memory only): push
again, from the Trunks page, every trunk the test still needs, then its DIDs.

Then press the check action on the trunk (`POST /v1/trunks/{id}/check`: OPTIONS, or one
REGISTER for registering trunks) and wait for the trunk to show `up` (and `registered`).

## 10. First call: echo

Open **Dial** (`/dial`):

* **to**: a mobile you hold, inside the allowed prefixes;
* **from**: a caller id the trunk allows;
* **trunk**: the trunk you pushed;
* **media mode**: `echo`.

Send it. The portal goes to the call's page (`/calls/{id}`). Answer the phone and speak: you
hear yourself with a short delay. The timeline shows the control request and response,
`ringing`, `answer`, the media WebSocket `start`, and each callback with its signature check
(`valid`). Hang up from the portal. The final `hangup` shows `completed` / `local`.

You can change the media mode during the call (echo, tone, silence, clip, browser), send
`clear` and `mark`, and start a recording (it stops when the call ends; there is no stop
action). These actions do not reload the page, so listening in the browser carries on.
**Browser** mode, and listening in the browser, use the tester's microphone and speakers:
use a headset. The browser asks for microphone permission once.

The **Calls** page (`/calls`) lists the calls the portal knows (there is no list in the
edge API). Each event's raw JSON opens from the timeline.

Every control request the portal makes carries a fresh `traceparent`, so when the edge exports
traces (`OTEL_ENABLED=true`) each request, and each dialled call, is one trace. The call page
shows the call's **trace id** under the summary: the edge's `X-Gossip-Trace-Id` for a dialled
call, the trace id of the offer's `traceparent` for an inbound one. While the edge has tracing
off, a dialled call shows the trace id the portal sent, which leads nowhere. Set
`GOSSIP_TESTPORTAL_TRACE_URL_TEMPLATE` to make it a link to your trace viewer: an `http(s)` URL
in which `{trace_id}` is replaced, for example a Grafana Explore URL on the Tempo data source
(see `deploy/testportal.env.example`). From the trace, the edge's logs of the call are one
click away by `trace_id` ([`operations.md`](operations.md)).

## 11. DIDs and inbound calls

Open **DIDs** (`/dids`). Add each DID the provider delivers to you, on the trunk you pushed.
The portal sets the DID's `offer_url` to `https://portal.example.com/gossip/offers` itself.

Each DID has an **offer policy**, kept by the portal (no edge call when you change only the
policy):

| Policy | What the portal answers to the edge's offer |
|---|---|
| stream | `stream` with a media mode (echo, tone, silence, clip, browser), optional recording and maximum duration |
| reject | `reject` with a SIP status: 403, 404, 480, 486, 503 or 603 |
| no answer | nothing, so the edge's 4 s offer budget runs out (480 `offer_timeout`, or the DID's fallback clip) |
| invalid | a malformed answer, which the edge treats as no answer |

A DID without a policy is rejected with 480. Call the DID from a phone to test.

## 12. Guided checks

Open **Checks** (`/checks`). There is one row per check, each with a number field, a run
action, the expected outcome from [`api/failure-mapping.md`](../api/failure-mapping.md), what
actually happened, a verdict and notes. First fill the header (trunk, provider, tester name,
date): it goes at the top of the export.

For each check: enter the number from your test-number list (spike checklist §1), run it, do
what the table says on the phone, and wait for the call to end. The portal then compares what
the edge reported with the expected set and shows **match**, **differs** (with the field) or
**pending**. It never decides for you: you mark the verdict **pass**, **fail**, **setting** or
**action** and write notes (what you heard, anything odd). A check can be run several times;
the export uses the latest run with a verdict.

| Check | Spike row | What you do | What to expect |
|---|---|---|---|
| `answer` | 2.12 Two-way audio | Dial the answering mobile (mode echo). Answer, speak, hear yourself; hang up from the portal. | `ringing`, `answer`, `start`; media both ways; `hangup` `completed` / `local`, answered |
| `busy` | 2.14 Busy | Dial the busy mobile; reject the call on it (or be on another call). | `busy` / `remote`, SIP 486 or 600, or Q.850 17; or `502 refused` with `call_status: busy` before ringing |
| `no_answer` | 2.14 No answer | Dial the ring-out mobile; let it ring, do not answer. | `no_answer` (trunk 480/408, Q.850 18/19/20), or `no_answer` / `ring_timeout` after the ring timeout (default 60 s) |
| `switched_off` | 2.14 Switched off | Dial the switched-off mobile (flight mode or off). | `no_answer` or `failed`; write down the code and Q.850 verbatim |
| `invalid_number` | 2.14 Invalid number | Dial the unallocated number. | `failed` / `invalid_number`, or `502 refused` with `call_reason: invalid_number` |
| `cancel` | 2.7 CANCEL → 487 | Dial the ring-out mobile; once it rings, press Hang up on the run (on the checks page or the call page). Do not answer. | `canceled` / `local`, not answered; no media WebSocket |
| `far_end_bye` | 2.14 Far-end BYE | Dial, answer on the phone, then hang up **on the phone**. | `completed` / `remote`, with the Q.850 cause the network sent |
| `long_call` | 2.9 Session timers | Dial (mode tone), answer, keep the call up for 11 minutes (the run shows when it was answered and the talk time so far), then press Hang up on the run. | still up after the 600 s session timer; `completed` / `local`; never `session_expired` |
| `muted` | 2.10 Hold | Dial (mode echo), answer, mute or hold for 45 s, then speak again. | the call survives (no `media_timeout`); echo comes back after un-muting |
| `dtmf` | 2.13 DTMF | Dial, answer, press `0`–`9`, `*`, `#`; type the same digits in the field on the page. | one `dtmf` frame per digit, matching what you typed |
| `inbound_routed` | 2.16 Inbound | The run arms the DID with `stream` (echo). Call the DID from a phone, speak, hang up the phone. | a signed offer, answer `stream`, `start` with the DID, `inbound-status` `completed` / `remote` |
| `inbound_rejected` | 2.16 Inbound | The run arms the DID with `reject` (default 486). Call the DID. | the phone hears busy (or the chosen status); `inbound-status` `canceled` / `declined` / `local` with that SIP status |
| `inbound_timeout` | 2.16 Inbound | The run arms the DID with no answer. Call the DID and wait. | `no_answer` / `offer_timeout`, SIP 480; or, with a fallback clip, the clip plays and `completed` / `fallback_played` |

Keep `sngrep` or `tcpdump` running on the host during the checks (spike checklist §1): the
portal shows what the edge reported, not the SIP on the wire.

## 13. Export the results

From **Checks**, download:

* **Markdown** (`/checks/export.md`): the header line and all 26 rows of the results table in
  [`spike-checklist.md`](spike-checklist.md#5-results-table-one-per-trunk) §5, with the rows
  the portal filled (2.7, 2.9, 2.10, 2.12, 2.13, 2.14, 2.16) and the others empty, followed
  by the trunk settings the portal last pushed (password redacted). Paste it as that trunk's
  results table in your spike record, then fill the empty rows (2.1–2.6, 2.8, 2.11, 2.15,
  2.17, 2.18 and congestion) by hand from `sngrep`, the pcap and the provider.
* **JSON** (`/checks/export.json`): every run with every field. Keep it with the pcaps as
  evidence; do not edit it.

Verdicts and notes survive a portal restart (from the data volume) for seven days, but export
before teardown: [section 15](#15-teardown) deletes the volume.

## 14. Recordings

Dial with **record** on (or start a recording during the call). When the edge has uploaded
it, a `recording` callback arrives; **Recordings** (`/recordings`) lists them with status,
duration, size and any failure reason. Opening one asks the edge for the recording; the edge
answers with a short-lived presigned S3 link and the portal sends your browser straight to
it (the portal never fetches or stores the audio). A `409` means the upload is still pending
(try again after `retry_after_s`); a `404` means there is no recording.

Recording needs a bucket for the `testportal` consumer on the edge, like any consumer:
`GOSSIP_CONSUMER_TESTPORTAL_RECORDING_BUCKET` and `GOSSIP_CONSUMER_TESTPORTAL_RECORDING_REGION`
(required with the bucket), and optionally `GOSSIP_CONSUMER_TESTPORTAL_RECORDING_PREFIX`, in
the consumer block of section 6. Without a bucket the edge refuses to record: a dial with
**record** gets `400 invalid_request` (`details.problem` `no_recording_bucket`), **Start
recording** gets `409 conflict` (`details.reason` `no_recording_bucket`), and a DID policy
with record makes the portal's offer answer invalid, which the edge treats as no answer. The portal
shows the edge's answer with a hint. The development stack has no bucket.

## 15. Teardown

Do all of it on the day of the test.

1. **Export** the results (section 13) and copy any JSONL evidence you want out of the
   volume first, for example
   `docker compose -f docker-compose.yml --profile testing cp testportal:/var/lib/gossip-testportal ./testportal-evidence`.
2. **Stop the portal and Caddy, and delete their volumes** (the JSONL evidence, the check
   results and the certificate):

   ```sh
   cd deploy
   docker compose -f docker-compose.yml --profile testing stop testportal caddy
   docker compose -f docker-compose.yml --profile testing rm -f testportal caddy
   docker volume rm gossip_testportal-data gossip_testportal-run gossip_caddy-data gossip_caddy-config
   ```

   Do not use `docker compose down -v` without naming services: it would also remove the
   edge's `spool` volume (recordings not yet uploaded).
3. **Remove the consumer from the edge**: delete the `testportal` block from `gossip.env`
   (and `testportal` from `GOSSIP_CONSUMERS`), comment out the two `testportal_*` secrets of
   the `gossip` service again, then restart the edge with a drain, as in section 6. Check
   `GET /v1/health` shows a new boot id and `status: ok`.
4. **Remove DNS**: delete the A record of the domain.
5. **Remove the security-group rules** of section 3 (443 from the testers and the EIP, 80
   from anywhere).
6. **Delete and rotate the secrets**: `sudo rm deploy/secrets/testportal_*`,
   `deploy/testportal.env` and `deploy/testportal-caddy.env`. If the admin token was given to the portal, rotate it
   ([`operations.md`](operations.md#8-secrets)). Change any trunk password that was typed
   into the portal if the trunk will be used in production (ask the provider), since the
   test host and the browser had it.
7. Remove the image from the host: `docker image rm "$GOSSIP_TESTPORTAL_IMAGE"`.

## 16. Run it locally against the simulated trunk

No trunk, no AWS: the whole stack runs on loopback with the simulated trunk
(`test/simtrunk`) playing scripted outcomes.

```sh
make testportal-dev
```

This builds `bin/gossip`, `bin/gossip-simtrunk` and `bin/gossip-testportal`, then runs
[`scripts/testportal-dev.sh`](../scripts/testportal-dev.sh), which:

* writes random secrets to a new temporary directory (mode 0700);
* starts the simulated trunk on `127.0.0.2:5070` (UDP and TCP) with its control hook on
  `http://127.0.0.1:8099`;
* starts the edge on `127.0.0.1` (SIP 5060, control 18080, ops 19090) with its development
  switches and the single consumer `testportal`;
* starts the portal on `http://127.0.0.1:8088` in dev mode (plain HTTP, banner says
  "(dev mode)"), with the check numbers filled in;
* prints the URL, user and password. Ctrl-C stops all three. `TESTPORTAL_DEV_KEEP=1` keeps
  the temporary directory (logs and secrets) after exit.

The dev portal listens on TCP `127.0.0.1:8088` and, with the default
`GOSSIP_TESTPORTAL_TRUSTED_PROXIES` (loopback), believes `X-Forwarded-For` from any local
process: anything on the machine can claim any client address (logins, lockouts, the audit
log). That is fine on your own machine; on a shared host use the unix socket, as the
deployment does.

In the portal, push a trunk pointing at the simulated trunk: on Trunks, "from simtrunk-dev"
(offered only in dev mode) fills in host `127.0.0.2`, port `5070`, `auth.mode` `ip`,
`inbound_source_cidrs` `["127.0.0.2/32"]`, `number_format` `e164_plus`, `caller_id_header`
`from` and `allowed_prefixes` `["+91"]`; give it an id and save.
Then dial `+919990000001` in echo mode.

The numbering plan ([`test/simtrunk/plan`](../test/simtrunk/plan/plan.go)):

| Number | What the simulated trunk does | Guided check |
|---|---|---|
| `+919990000001` | rings (180), answers after 1 s, echoes your audio | `answer` |
| `+919990000002` | rings, then 486 Busy Here, Q.850 17 | `busy` |
| `+919990000003` | rings, then 480 with Q.850 19 after 8 s | `no_answer` |
| `+919990000004` | 183 with early media, then 480 with Q.850 20 after 2 s | `switched_off` |
| `+919990000005` | rings, then 404 with Q.850 1 | `invalid_number` |
| `+919990000015` | 404 with Q.850 1 at once, no 100 Trying (the dial gets `502 refused`) | (`invalid_number`, before any 1xx) |
| `+919990000006` | rings until cancelled | `cancel` |
| `+919990000007` | answers after 1 s, hangs up 5 s later with Q.850 16 | `far_end_bye` |
| `+919990000008` | answers after 1 s, sends a tone, refreshes the session timer, never hangs up | `long_call` |
| `+919990000009` | answers after 1 s, sends A-law silence (RTP keeps flowing, like a muted phone) | `muted` |
| `+919990000019` | answers after 1 s, sends no RTP at all (the edge ends it as `media_timeout`) | (contrast to `muted`) |
| `+919990000010` | answers after 1 s, sends DTMF `1 2 3 #` from 1 s, 300 ms apart | `dtmf` |
| `+919990000012` | answers after 1 s, echoes, is on hold from 1 s to 5 s after that | (hold) |
| `+919990000011` | rings, then 503 with Q.850 34 | (congestion) |
| any other `+91…` | answers after 1 s and echoes | |

Inbound DIDs of the dev stack (add them on the DIDs page, then arm their policies):

| DID | Use for |
|---|---|
| `+918000000001` | `inbound_routed` |
| `+918000000002` | `inbound_rejected` |
| `+918000000003` | `inbound_timeout` |

In dev mode the DIDs page has a "place simulated inbound call" form, which asks the simulated
trunk to call a DID (from `+919990009999` by default).

**Linux** works as is. **macOS** has only `127.0.0.1` on the loopback interface; add the
second address once (until the next reboot) before `make testportal-dev`:

```sh
sudo ifconfig lo0 alias 127.0.0.2
```

The end-to-end tests use the same stack: `make testportal-e2e` runs the Go tests and then,
when `node` and `playwright` are installed, the browser tests (see
[`test-matrix.md`](test-matrix.md#test-portal)).

## 17. Troubleshooting

**Callbacks show `invalid (…)` or the edge logs 401 from the portal.** The edge and the portal
disagree about the secret or the URL being signed.

* `invalid (signature_mismatch)`: `testportal_callback_secrets` is not the same file (or the
  same value) for both. Both read it at start-up: after changing it, restart both (the edge
  with a drain).
* The portal checks the signature against `GOSSIP_TESTPORTAL_PUBLIC_URL` plus the request
  path, never the `Host` header. If the edge's `CALLBACK_URL` or `INBOUND_OFFER_URL` uses a
  different scheme, host, port or case (for example `https://Portal.example.com` or
  `:443`), every signature fails. Copy the lines from the portal's Status page.
* `stale`: the host clock is off by more than 300 s. Check `chronyc tracking`.

**`GOSSIP_TESTPORTAL_DOMAIN` and `GOSSIP_TESTPORTAL_PUBLIC_URL` disagree.** Nothing checks
that the domain in `testportal-caddy.env` is the host of the public URL in `testportal.env`.
If they differ, Caddy gets a certificate for one name while the edge and the browsers use
the other: TLS errors (`x509: certificate is valid for …` in the edge's logs, a browser
warning), or every callback answered by Caddy's site for no host. Make both the same name,
restart both services, and copy the edge lines from the Status page again.

**`422 url_not_allowed` on a dial or a DID push.** The stream URL or offer URL the portal sent
does not start with any of the edge's `GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES`.
Both prefixes must be there, `https://<domain>/gossip/` and `wss://<domain>/gossip/media/`,
with the same host as `GOSSIP_TESTPORTAL_PUBLIC_URL`. Fix `gossip.env` and restart the edge
with a drain.

**Calls end at once with `stream_unavailable` (no audio, the call is answered then hung up).**
The edge could not open the media WebSocket to `wss://<domain>/gossip/media/…`.

* Run the two `curl` checks of section 7 from the host. A time-out means the edge cannot reach
  the EIP on 443: the security group lacks `443` from the EIP `/32`, or the network does not
  allow hairpin traffic to its own public address.
* `403 forbidden` from Caddy: the source address is missing from
  `GOSSIP_TESTPORTAL_EDGE_SOURCE_CIDRS`.
* `x509: certificate signed by unknown authority` in the edge's logs: Caddy is still using the
  Let's Encrypt **staging** certificate (see below), or has none yet (`docker compose logs
  caddy`).
* **Hairpin fallback.** If the host cannot reach its own EIP, make the edge resolve the domain
  to the private address instead. Add to the `gossip` service in `docker-compose.yml`, then
  restart the edge with a drain:

  ```yaml
      extra_hosts:
        - "portal.example.com:10.0.1.20"
  ```

  The edge allows private consumer addresses, Caddy listens on all addresses, and the private
  address is already in `GOSSIP_TESTPORTAL_EDGE_SOURCE_CIDRS`. Remove it at teardown.

**No microphone, or "Talk" does nothing.** Browsers give the microphone only to secure pages:
the page must be `https://` with a trusted certificate (or `http://127.0.0.1` in dev mode).
Check the address bar shows a valid certificate, then allow the microphone for the site in
the browser's site settings and reload. Talk works only in `browser` media mode; listening
works in every mode.

**Let's Encrypt staging CA.** With `GOSSIP_TESTPORTAL_ACME_CA` set to the staging directory the
certificate says "(STAGING)" and is trusted by nobody: browsers warn, the microphone is
refused, and the edge refuses the callbacks and the media WebSocket. Use it only to try the
set-up, then comment the line out, delete the old certificate and restart Caddy:

```sh
docker compose -f docker-compose.yml --profile testing rm -sf caddy
docker volume rm gossip_caddy-data
docker compose -f docker-compose.yml --profile testing up -d caddy
```

If Caddy cannot get a certificate at all: the A record does not point at the EIP yet (DNS
cache), port 80 is not open from anywhere, or the production rate limit was hit after many
rebuilds (wait, or use staging while trying).

**The portal does not start.** `docker compose logs testportal` shows one line naming the
problem: `GOSSIP_TESTPORTAL_ENABLED` not `true`, a password shorter than 16 characters, an
empty destination prefix list, a secret file that cannot be read (owner or mode), or a
public listen address.

**Trunks or DIDs are missing after a restart.** After an edge restart the portal re-pushes
them when the edge's `edge-started` callback arrives, or a few seconds later when its own check
sees the new boot id (the Status page shows the last re-push and its result). After a portal restart the portal holds no trunks: push again the trunks the
test needs (with their passwords), then their DIDs.
