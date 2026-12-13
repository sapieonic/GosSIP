# Phase-0 spike checklist: two real trunks

Before GosSIP carries production traffic, run these checks on **two real trunks** (to be named
by the owner; called *Trunk A* and *Trunk B* below). Each check confirms an assumption in the
code or the ADRs, or records a per-trunk setting that consumers must push. Copy the results
table (section 5) once per trunk and keep the captures.

The recommended pair is **VoBiz** (aggregator, digest) and **a direct Indian telco trunk with IP
authentication**, with **Plivo Zentrunk** as the fallback for the second; section 6 lists, per
provider, what to request, which example in [`deploy/trunks/`](../deploy/trunks/README.md) to
fill in, and which checks matter most.

Open questions this spike closes: digest `uri=` form, session-timer roles and UPDATE versus
re-INVITE, Reason header formats, `Require: 100rel`, how many 18x responses arrive, media moving
without a re-INVITE (LE §8, ADR 0023, ADR 0024). The G.711 table entries once listed here are
resolved (section 4). Known GosSIP limitations a trunk could trip over are listed at the end of
section 3.

## 1. Before you start

**Per trunk, from the provider:**

* Signalling IPs and port, transport (UDP/TCP), media IP ranges.
* IP authentication or digest (username, password, realm), and whether REGISTER is needed.
* Numbers you may use as caller ID, and the DIDs delivered to you.
* Channel and CPS limits.
* Give them the Elastic IP (`GOSSIP_EXTERNAL_IP`) for their allowlist.

**Test numbers** (write them down, with operator and circle):

| Purpose | Number |
|---|---|
| Mobile that answers (Jio, Airtel, Vi, BSNL if possible) | |
| Landline that answers | |
| Mobile set to busy (reject the call, or already on a call) | |
| Mobile that rings out without answer | |
| Mobile switched off / out of coverage | |
| Unallocated or invalid number | |
| A phone that can send DTMF and put a call on hold | |

**Set-up:**

* A staging GosSIP on its own EC2 host with an EIP, configured as in
  [`operations.md`](operations.md) (security groups opened to the trunk's IPs only).
* A test consumer: the real Agency or voice-core adapter if ready, otherwise a small stub that
  verifies signatures, logs callbacks and runs an echo/tone on the WebSocket. Allowed URL
  prefixes must cover it.
* Tools on the host: `sngrep`, `tcpdump`, `jq`, `curl`; Wireshark on a laptop for RTP analysis;
  optionally `sipp` for CPS tests.

**Helpers** (adapt addresses and ids):

```sh
API=http://10.0.1.20:8080
TOKEN=...          # the test consumer's control token
ADMIN=...          # admin token

push_trunk() {     # $1 = trunk id, $2 = JSON file with the trunk body
  curl -sS -X PUT "$API/v1/trunks/$1" -H "Authorization: Bearer $TOKEN" \
    -H 'Content-Type: application/json' --data @"$2" | jq .
}
dial() {           # $1 = trunk id, $2 = to, $3 = from
  curl -sS -X POST "$API/v1/calls" -H "Authorization: Bearer $TOKEN" \
    -H "Idempotency-Key: spike-$(date +%s%N)" -H 'Content-Type: application/json' \
    -d "{\"to\":\"$2\",\"from\":\"$3\",\"trunk_id\":\"$1\",\"stream_url\":\"wss://stub.internal.example/media/spike\",\"record\":true}" | jq .
}
hangup() { curl -sS -X DELETE "$API/v1/calls/$1" -H "Authorization: Bearer $TOKEN" | jq .; }
call()   { curl -sS "$API/v1/calls/$1" -H "Authorization: Bearer $TOKEN" | jq .; }
check()  { curl -sS -X POST "$API/v1/trunks/$1/check" -H "Authorization: Bearer $TOKEN" | jq .; }
```

**Capture everything** for each session:

```sh
# Signalling and media for one trunk (replace the addresses):
sudo tcpdump -i any -s 0 -w "trunkA-$(date +%Y%m%d-%H%M).pcap" \
  'host 198.51.100.20 or (udp portrange 10000-19999 and net 198.51.100.0/24)'

# Live view of SIP dialogs:
sudo sngrep -d any port 5060
# Later, from the file:
sngrep -I trunkA-20261208-1015.pcap

# GosSIP logs for one call:
docker logs gossip 2>&1 | jq -c 'select(.call_id == "call_01...")'
docker logs gossip 2>&1 | jq -c 'select(.sip_call_id == "6f1c2b3a-...@203.0.113.10")'
```

In `sngrep`, select a dialog and press Enter for the ladder, `F2` to save, and view raw
messages to copy headers verbatim. In Wireshark use *Telephony → VoIP Calls* (play both sides)
and *Telephony → RTP → RTP Streams → Analyse* (loss, jitter, sequence errors, payload type).

## 2. Checks

Each check says what to do, what to record and what GosSIP assumes. "Record" means: copy the
exact header lines into the results table and note the pcap file and time.

### 2.1 Authentication

* **Do:** push the trunk with `auth.mode` `ip` or `digest`; `check` it; dial the answering mobile.
* **Record:** IP auth or digest; 401 or 407; `realm`; `algorithm` (MD5, SHA-256); `qop`; whether
  the trunk accepts our `Authorization` with `uri=` set to the Request-URI **without URI
  parameters** (LE §2.5); whether the challenge comes on INVITE only or also on OPTIONS,
  REGISTER and BYE.
* **GosSIP assumes:** one challenge answered per transaction, retried with CSeq + 1; only the
  configured realm answered (if set); a second 401/407 → `auth_rejected`.

### 2.2 Registration

* **Do:** if the provider requires it, push with `register.enabled: true`; watch
  `GET /v1/trunks/{id}` (`registration`) and the REGISTER ladder for one refresh.
* **Record:** REGISTER needed (yes/no); requested and granted `Expires`; `Min-Expires` / 423;
  which Contact user they expect (`register.contact_user`); whether inbound INVITEs come to the
  registered Contact and from which IPs; behaviour of `Expires: 0` on trunk delete.
* **GosSIP assumes:** refresh at half the granted expiry (at most expiry − 30 s); auth failures
  retried every 10 minutes.

### 2.3 OPTIONS

* **Do:** `check` the trunk with options enabled; leave it for 5 minutes.
* **Record:** response code to OPTIONS (200, 404, 405, 403, or nothing); whether it is
  challenged; whether frequent OPTIONS bother the provider.
* **GosSIP assumes:** any final response except 408 and 503 means alive; three failures mark the
  trunk down and dials get `trunk_down`. If the trunk ignores OPTIONS entirely, push it with
  `options.enabled: false`.

### 2.4 Number format and caller ID

* **Do:** dial the answering mobile with each `number_format` (`e164_plus`, `e164_digits`,
  `national_0`, `national`) and each `caller_id_header` (`from`, `p_asserted_identity`,
  `p_preferred_identity`) until one works. Note what the callee's phone shows.
* **Record:** the format that connects; the header and format that shows the right caller ID;
  whether the trunk requires the From host to be its domain or our EIP; whether it rejects
  unknown caller IDs (and with which code).
* **GosSIP assumes:** these four formats and three headers cover Indian trunks.

### 2.5 Addresses from behind the EIP

* **Do:** in `sngrep`, open our INVITE and the 200 OK.
* **Record:** our Via `sent-by`, Contact, SDP `o=` and `c=`: all must be the EIP, never the
  private address. Whether the trunk replies to our source port (rport) and sends in-dialog
  requests (BYE, re-INVITE) to our Contact.
* **GosSIP assumes:** `GOSSIP_EXTERNAL_IP` everywhere; replies go to the request's source.
  GosSIP does not add `rport` to its Via (RFC 3581): behind a 1:1 EIP its source port is the
  Via port, so the trunk's replies reach it either way. Record whether the trunk insists on
  `rport` anyway.

### 2.6 Ringing, early media and 100rel

* **Do:** dial the mobile and let it ring for 20 s before answering.
* **Record:** how many 180/183 arrive and how often (LE §2.6 item 1); whether 183 carries SDP
  and whether early RTP flows (ring-back, operator announcements in Hindi/English); whether 18x
  has `Require: 100rel` or `Supported: 100rel`; whether the 200's SDP differs from the 183's.
* **GosSIP assumes:** the first 18x fires `ringing`; early RTP is dropped and not latched; the
  200's SDP wins; PRACK only when `Require: 100rel`.

### 2.7 CANCEL → 487

* **Do:** dial, wait for ringing, then `hangup` after 5 s. Repeat with a `hangup` sent before any
  1xx arrives (dial an unallocated number or a slow route and hang up at once).
* **Record:** time from our CANCEL to the 200 (CANCEL) and to the 487; whether the trunk sends
  487 at all; what happens to a CANCEL sent before any 1xx (GosSIP defers it until a 1xx).
* **GosSIP assumes:** `canceled` / `ended_by: local`; a CANCEL with no final response within 32 s
  still ends the call.

### 2.8 200 OK crossing CANCEL

* **Do:** answer on the mobile and call `hangup` at the same moment. Repeat 10 times; some
  attempts should cross.
* **Record:** the ladder when the 200 arrives after our CANCEL: our ACK then BYE, the trunk's
  replies; the `hangup` callback (`canceled`, `answered: false`); no WebSocket opened; how the
  callee's phone behaves.
* **GosSIP assumes:** RFC 3261 §9.1 handling, ACK then BYE inside the dialog layer.

### 2.9 Session timers

* **Do:** answer and keep a call up longer than the negotiated `Session-Expires` (for example
  11 minutes with the default `GOSSIP_SESSION_EXPIRES=600s`). Play audio both ways.
* **Record:** `Session-Expires` and `refresher` in the 200 OK; `Min-SE`; any 422; who refreshes
  (uac = trunk, uas = us on outbound); whether refreshes use **UPDATE or re-INVITE**; the
  interval; for inbound calls, what the trunk's INVITE asks for.
* **GosSIP assumes:** we ask `refresher=uas` (trunk refreshes); if the trunk makes us refresh we
  send UPDATE (if the trunk allows it) or re-INVITE at SE/2 with the same SDP (ADR 0024). A
  trunk request (INVITE or refresh) without `Supported: timer` gets no `Require: timer` and
  `refresher=uas` (we refresh, RFC 4028 §9); a refresh without `Session-Expires` keeps the
  running timer, echoed in our 2xx. **Record** whether the trunk's requests carry
  `Supported: timer`.

### 2.10 re-INVITE and hold

* **Do:** during an answered call, put the mobile on hold for 40 s (longer than the 30 s no-RTP
  timer), then resume. Also try a transfer or call-waiting if the provider supports it.
* **Record:** whether the trunk sends re-INVITE or UPDATE; the SDP direction (`sendonly`,
  `inactive`) or `c=0.0.0.0`; whether RTP stops during hold; whether media IP/port change on
  resume; our 200 answer (same SDP, direction mirrored).
* **GosSIP assumes:** hold suspends the no-RTP timer; the call survives the 40 s hold.

### 2.11 Codec: A-law negotiated

* **Do:** dial and answer; open the INVITE SDP and the 200 SDP.
* **Record:** the chosen payload type (8 = PCMA, 0 = PCMU); the payload types in RTP; whether
  the trunk ever offers G.729 or others first; what happens if the trunk is pushed with
  `codecs: ["pcmu"]` only.
* **GosSIP assumes:** PCMA preferred, PCMU converted; no G.711 → 488 / `media_not_acceptable`.

### 2.12 No one-way audio (latching and NAT)

* **Do:** answer; speak on the mobile and check the consumer receives it; play a tone from the
  consumer and check the mobile hears it. Do this on both trunks and from at least two
  operators. Keep one call up for 30+ minutes.
* **Record:** the RTP source address and port compared with the SDP `c=`/`m=` of the 200 (same
  or different); signalling IP compared with media IP; time from 200 to the first RTP packet;
  any change of RTP source in mid-call **without** a re-INVITE; RTCP source; loss and jitter
  from Wireshark; `sip_rtp_foreign_drops_total` after the call.
* **GosSIP assumes:** strict latching (ADR 0023). The exact SDP address and port latches at
  once. Another source can latch only if its IP is trusted (the SDP IP on another port, the
  trunk's pinned signalling addresses, or the inbound INVITE's source IP) and it sends four
  valid consecutive packets; media from any other host is never latched, inside or after the
  5 s window. After the window the source is fixed (if nothing latched, learning stays open to
  trusted sources only). **Record especially** whether media ever comes from an IP that is
  neither in the SDP nor a signalling address: GosSIP would drop it (one-way audio), and the fix
  is a per-trunk media address list.

### 2.13 DTMF

* **Do:** during an answered call, press `0`–`9`, `*`, `#`, with short and long presses.
* **Record:** the `telephone-event` payload type negotiated (often 101); the events and durations
  seen; whether the three end packets arrive; whether in-band tones only are sent; the `dtmf`
  frames received by the consumer; whether the events carry the audio's SSRC (Wireshark) and
  `sip_rtp_dtmf_foreign_ssrc_drops_total` after the call (above 0, with a warn line
  "telephone-event under another SSRC", means the trunk sends DTMF as a separate RTP stream
  and GosSIP drops it: ADR 0023). Also press a key right after a transfer or hold, while the
  far end is silent.
* **GosSIP assumes:** RFC 4733 only, one frame per digit (ADR 0010).

### 2.14 Final responses and Reason / Q.850

* **Do:** dial each test number: busy, ring-out without answer (let the trunk time out: set
  `ring_timeout_s: 180` once to see the trunk's own timer), switched off, unallocated/invalid,
  and a far-end hang-up after answer. Note any congestion response seen during the spike.
* **Record:** SIP status and the `Reason` header **verbatim** (for example
  `Reason: Q.850;cause=17;text="User busy"`), on the final response and on BYE; the `hangup`
  callback's `status`/`reason`; the trunk's own no-answer timer.
* **GosSIP assumes:** the tables in [`api/failure-mapping.md`](../api/failure-mapping.md),
  Q.850 winning over the SIP code. Any mismatch becomes a new row in
  `api/fixtures/failure-mapping.json`.

### 2.15 CPS and channels

* **Do:** with the provider's agreement, dial at 1, 2, 5 and the agreed CPS for 30 s each
  (`sipp`, or a loop over `dial`), to numbers that reject quickly.
* **Record:** the CPS at which the trunk starts answering 503, 429 or 403; whether it sends
  `Retry-After`; the channel limit behaviour.
* **GosSIP assumes:** trunk `cps` and `max_channels` set to what the provider sold; 503 with
  `Retry-After` before any 1xx becomes `rate_limited`.

### 2.16 Inbound

* **Do:** claim a DID with `PUT /v1/dids/{number}`; call it from a mobile. Repeat with the stub
  answering `reject` (486), answering after 5 s (timeout), and with the caller hanging up while
  the offer is pending.
* **Record:** the INVITE's source IP(s) and whether they match `inbound_source_cidrs`; the
  Request-URI and To format of the DID; the caller's number format and headers (From, PAI);
  how long the trunk waits after 100 Trying before it gives up; the 487 for a caller CANCEL.
* **GosSIP assumes:** DIDs in E.164 after parsing with the trunk's number format; the 4 s offer
  budget fits inside the trunk's patience.

### 2.17 TCP (if offered)

* **Do:** push the trunk with `transport: tcp`; repeat 2.1, 2.7 and 2.12.
* **Also record:** for inbound calls, whether the trunk closes the INVITE's connection after the
  transaction (GosSIP then opens a new one to the caller's source IP at its Contact port for BYE
  and re-INVITE; `docs/operations.md` section 12), and how many parallel connections it opens
  (the default cap is 32 per source IP, `too_many_connections` drops). Over UDP, whether large
  messages (fragmented above ~1500 bytes) arrive; if not, use TCP.
* **Record:** whether the trunk keeps the connection, opens its own connections for in-dialog
  requests, and closes idle ones. With OPTIONS disabled, keep one call up longer than
  `GOSSIP_SIP_TCP_IDLE_TIMEOUT` (11 minutes with the default 10 m) and record whether it survives.

### 2.18 Edge crash (kill test)

* **Do:** on each trunk, answer an outbound call (and, separately, an inbound one), then kill
  the edge without a drain: `docker kill -s KILL gossip-gossip-1`. Restart it (consumers
  re-push) and keep the callee's phone off-hook.
* **Record:** how long the trunk keeps the leg up (callee still connected, carrier portal or
  CDR end time) and what it bills; whether the trunk sends a session refresh (UPDATE or
  re-INVITE) at `Session-Expires`/2 and what our `481` (or no answer, before the re-push)
  makes it do; whether it has its own RTP-inactivity or maximum-duration timer; for inbound
  calls, what Session-Expires the carrier's INVITE asked for; the restart's
  `recovered calls of the previous run` line, and for a digest trunk whether it answered the
  recovery BYE `401`/`407` (`bye_challenged`: the journal cannot end that leg, ADR 0030).
* **GosSIP assumes:** a trunk that honours RFC 4028 tears the leg down within about
  `GOSSIP_SESSION_EXPIRES` (600 s) of the crash (`docs/operations.md`, "Edge crash"). A trunk
  that keeps the leg longer needs a lower `GOSSIP_SESSION_EXPIRES`, a trunk-side timer, or the
  crash recovery journal (ADR 0030) before go-live.

## 3. After the spike

* Put the working trunk settings (format, header, auth, register, codecs, limits, source CIDRs)
  in each consumer's trunk configuration.
* Add rows for every new SIP/Q.850 combination to `api/fixtures/failure-mapping.json`.
* Add a simulated-trunk script for every behaviour not yet covered (`test/simtrunk`), and
  correct the profile that approximates the trunk's shape (`simtrunk.ProfileAggregatorDigest`,
  `simtrunk.ProfileTelcoIPAuth` in `test/simtrunk/profile.go`) so that
  `test/e2e/profiles_test.go` runs against what was observed. Update the example in
  `deploy/trunks/` (format, header, register, transport) and its README.
* Write an ADR for any decision that changes (for example a looser latching rule).

**Known limitations to watch for** (also in `docs/operations.md` section 11). If a trunk needs one of
these, record it and open an ADR:

* **No strict routing.** Record-Route entries without `;lr` (RFC 2543 strict routers) are not
  supported; in-dialog requests are loose-routed only. Record in 2.10 whether every
  Record-Route URI carries `lr`.
* **No failover to a second trunk address.** A trunk host that resolves to several addresses is
  pinned to all of them (and all are accepted as sources), but INVITEs and OPTIONS go to the
  first one only; there is no retry on the next address after a timeout or 503.
* **`a=rtcp` is ignored.** RTCP is sent to RTP port + 1 until an SR/RR from the latched SSRC
  shows the real port (ADR 0023). Record in 2.12 whether the trunk's SDP carries `a=rtcp` with
  a non-adjacent port.
* **In-dialog challenges are answered once.** A challenged BYE, re-INVITE or UPDATE is resent
  once with credentials; a second challenge (`stale=true` included) is not answered. Record in
  2.1 whether the trunk challenges in-dialog requests at all.
* **No `rport`.** Our Via has no `rport` parameter; with the 1:1 EIP our source port is the Via
  port, so this is fine unless a trunk insists on it (2.5).

## 4. G.711 table check (resolved)

`internal/rtp` converts μ-law to A-law and back with two 256-entry tables. Its tests pin them
to the values in spandsp's transcription of ITU-T G.711 Tables 3 and 4
(`internal/rtp/g711_test.go`, `TestG711ReferencePairs`). Earlier drafts of this checklist
compared them with the widely copied Sun `g711.c` and listed two disputed pairs; the
**corrected** Sun table agrees with GosSIP on all of them:

| Table | Input | GosSIP (spandsp) | Sun `g711.c` (corrected table) |
|---|---|---|---|
| μ-law → A-law (Table 3) | μ `0x2F` | A `0x1A` | A `0x1A` |
| μ-law → A-law (Table 3) | μ `0xAF` | A `0x9A` | A `0x9A` |
| A-law → μ-law (Table 4) | A `0x1A` | μ `0x2F` | μ `0x2F` |
| A-law → μ-law (Table 4) | A `0x9A` | μ `0xAF` | μ `0xAF` |

Values are the transmitted octets (after the even-bit inversion of A-law and the inversion of
μ-law).

**Resolved (final audit, 2026-12-08):** the four entries were re-derived from first principles
(decode each octet to its linear value with the G.711 segment formulas, then pick the nearest
code of the other law) and match GosSIP's tables; the corrected Sun table agrees. Nothing to
check on the spike. If a future table change is made, fix `internal/rtp/g711.go`, the expected
pairs and the table hashes in `g711_test.go` in one commit that cites the source.

## 5. Results table (one per trunk)

Trunk: ______  Provider: ______  Date: ______  Tested by: ______  GosSIP version / boot id: ______

| # | Check | GosSIP assumption | Observed (verbatim headers, codes, times) | Evidence (pcap, time, call_id) | Result (pass / setting / action) |
|---|---|---|---|---|---|
| 2.1 | Auth: IP or digest, 401/407, realm, algorithm, `uri=` form | one challenge, realm checked | | | |
| 2.2 | REGISTER needed, granted Expires, Contact user | refresh at granted/2 | | | |
| 2.3 | OPTIONS response | final except 408/503 = alive | | | |
| 2.4 | Number format that connects | one of the four | | | |
| 2.4 | Caller-ID header and format that shows | from / PAI / PPI | | | |
| 2.5 | Via, Contact, SDP show the EIP; rport | EIP everywhere | | | |
| 2.6 | Number of 18x; 183 with SDP; early RTP | first 18x = ringing; early RTP dropped | | | |
| 2.6 | `Require: 100rel` | PRACK only if required | | | |
| 2.7 | CANCEL → 200 and 487 delay | 487 within 32 s | | | |
| 2.8 | 200 crossing CANCEL | ACK then BYE, `canceled` | | | |
| 2.9 | Session-Expires, refresher, UPDATE vs re-INVITE | trunk refreshes | | | |
| 2.10 | Hold: re-INVITE/UPDATE, direction, `c=0.0.0.0` | timer suspended, call survives | | | |
| 2.11 | Codec negotiated, RTP payload type | PCMA (8) | | | |
| 2.12 | Two-way audio; RTP source = SDP address? media moves? | strict latching OK | | | |
| 2.12 | Loss, jitter, time to first RTP | < 1 % loss, < 60 ms jitter | | | |
| 2.13 | DTMF payload type, end packets | RFC 4733, PT from SDP | | | |
| 2.14 | Busy: SIP code + Reason | `busy` | | | |
| 2.14 | No answer: code + Reason, trunk timer | `no_answer` | | | |
| 2.14 | Switched off / unreachable: code + Reason | `no_answer` or `failed` | | | |
| 2.14 | Invalid number: code + Reason | `failed` / `invalid_number` | | | |
| 2.14 | Congestion (if seen): code + Reason | `failed` / `carrier_congestion` | | | |
| 2.14 | Far-end BYE: Reason | `completed` / `remote` | | | |
| 2.15 | Max CPS, response when exceeded, Retry-After | `rate_limited` before 1xx | | | |
| 2.16 | Inbound source IPs, DID format, caller headers, patience after 100 | DID matched, 4 s budget fits | | | |
| 2.17 | TCP behaviour (if used) | | | | |
| 2.18 | Kill test: how long the trunk keeps the leg, what it bills, refresh/481 behaviour | leg torn down within ~`GOSSIP_SESSION_EXPIRES` | | | |

Settings to push for this trunk:

```json
{
  "host": "", "port": 5060, "transport": "udp",
  "auth": {"mode": "", "username": "", "password": "", "realm": ""},
  "register": {"enabled": false},
  "number_format": "", "country_code": "91", "caller_id_header": "",
  "allowed_prefixes": ["+91"], "inbound_source_cidrs": [],
  "max_channels": 0, "cps": 0, "codecs": ["pcma", "pcmu"],
  "options": {"enabled": true, "interval_s": 30}
}
```

## 6. Per-provider checklists

Nothing below about a provider has been confirmed with the provider. Statements marked with a
source come from public pages found by web search on 2026-12-08; the pages could not be opened
from our build environment, so each is **to confirm**. Everything else is a question to ask.
The examples' placeholders (`REPLACE-ME.*.invalid`, `192.0.2.x`, `REPLACE_ME_*`) are refused
by the edge, so an unfilled file cannot be pushed by mistake.

Before the session, run the simulated version of the shape to make sure the build is sane:

```sh
go test -race -count=1 -run 'TestProfile|TestDeployTrunkExamples' ./test/e2e/ ./test/conformance/
```

### 6.1 VoBiz (aggregator, digest)

**Example:** [`deploy/trunks/vobiz-digest.json`](../deploy/trunks/vobiz-digest.json).
**Simulated shape:** `simtrunk.ProfileAggregatorDigest` (an approximation, not VoBiz).

What public pages say (to confirm):

* Each outbound trunk has its own SIP domain, `<unique>.sip.vobiz.ai`, shown in the VoBiz
  console; use the full domain, not the generic one [L, E].
* Outbound calls use digest credentials from the console (Trunks, Authentication & Linking);
  credentials are case-sensitive [E].
* Inbound calls go to an origination URI given as host and port without `sip:` [L]; nothing
  we found mentions REGISTER.
* G.711 PCMA and PCMU [L]; one guide also lists G.722 [E] (GosSIP offers G.711 only).
* Numbers in E.164 with `+` [L].
* One guide's troubleshooting says to use TCP [E]; another mentions TLS on 5061 for secure
  trunking [L]. GosSIP v1 has UDP and TCP, no TLS.

Request from VoBiz (and record the answers in the results table):

| # | Question | Fills / decides |
|---|---|---|
| V1 | The trunk's SIP domain and port; UDP, TCP or both; is UDP accepted at all? | `host`, `port`, `transport` (2.17) |
| V2 | Digest username, password and realm; 401 or 407; MD5 or SHA-256; is OPTIONS or BYE challenged? | `auth` (2.1) |
| V3 | Is REGISTER required or supported? If yes: AOR, Contact user, expiry, Min-Expires | `register` (2.2) |
| V4 | Inbound: do calls come to an origination URI (our EIP:5060) or to a registered Contact? From which IP addresses (all of them, including failover)? | `inbound_source_cidrs` (2.16) |
| V5 | Number format of the Request-URI and To outbound, of the DID and caller inbound (`+91…`, `91…`, `0…`) | `number_format` (2.4, 2.16) |
| V6 | Caller ID: which header (From, P-Asserted-Identity), which numbers are allowed, what happens with others | `caller_id_header` (2.4) |
| V7 | Codecs, `telephone-event` payload type, ptime; RTP media IP ranges | `codecs`, security groups (2.11, 2.13) |
| V8 | Session timers: do they send/require them, who refreshes, UPDATE or re-INVITE | ADR 0024 (2.9) |
| V9 | Channel and CPS limits; response when exceeded; Retry-After | `max_channels`, `cps` (2.15) |
| V10 | Do they send `Reason: Q.850` on failures and BYE? Do they use 100rel? | failure mapping (2.6, 2.14) |
| V11 | Do they answer OPTIONS from us? How often may we send them? | `options` (2.3) |

Checks to run first: 2.1 (digest), 2.2 (only if V3 says yes), 2.4, 2.16, 2.11, 2.17 if TCP,
then the rest. The profile assumes 407 with a realm, REGISTER with Min-Expires 120, PCMA only,
PAI required, `refresher=uac`, no Reason on failures: correct each assumption the spike
disproves.

### 6.2 Direct telco trunk, IP authentication (Tata Tele Business Services, Airtel, Jio, …)

**Example:** [`deploy/trunks/telco-ip-auth.json`](../deploy/trunks/telco-ip-auth.json).
**Simulated shape:** `simtrunk.ProfileTelcoIPAuth` (an approximation, not any carrier).

We found no public SIP-trunk technical documentation for these carriers: every value comes
from the carrier's onboarding sheet or interop call. Expect session timers, Q.850 causes,
early media and number formats to vary between carriers and even between circles.

Request from the carrier:

| # | Question | Fills / decides |
|---|---|---|
| T1 | SBC signalling address(es) and port for our outbound calls; UDP or TCP | `host`, `port`, `transport` |
| T2 | Every address their SBCs send inbound INVITEs from (primary, secondary, DR) | `inbound_source_cidrs` (2.16) |
| T3 | Media IP ranges (for our security group) | operations |
| T4 | Confirm IP authentication of our EIP (`GOSSIP_EXTERNAL_IP`) for signalling and our RTP range | `auth.mode: ip` (2.1, 2.5) |
| T5 | Number format they expect outbound and send inbound (`0` + national, national, `91…`, `+91…`) | `number_format` (2.4, 2.16) |
| T6 | Caller-ID screening: allotted pilot / DID numbers, which header (From, PAI, PPI) and format | `caller_id_header` (2.4) |
| T7 | Session timers: Session-Expires, Min-SE, refresher, UPDATE or re-INVITE | ADR 0024 (2.9) |
| T8 | Early media: 183 with SDP before 200? Announcements? 100rel required? | (2.6) |
| T9 | Reason / Q.850 on failures and BYE; their no-answer timer | failure mapping (2.14) |
| T10 | Channels (PRI-equivalent count) and CPS; response when exceeded | `max_channels`, `cps` (2.15) |
| T11 | Do they answer OPTIONS? Do they send 503 to OPTIONS when overloaded or in maintenance? | `options` (2.3) |
| T12 | Codecs: A-law only, or μ-law too; `telephone-event` payload type | `codecs` (2.11, 2.13) |

Checks to run first: 2.5 (EIP everywhere, or the carrier drops us), 2.4, 2.16 (from each
inbound SBC address), 2.9, 2.14, 2.6, then the rest. The profile assumes strict source, 183
with SDP before 200, Min-SE 90 with `refresher=uas`, Q.850 on every failure, 503 to OPTIONS
when overloaded.

### 6.3 Plivo Zentrunk (fallback for 6.2)

**Example:** [`deploy/trunks/plivo-zentrunk.json`](../deploy/trunks/plivo-zentrunk.json).
**Simulated shape:** none yet; the telco profile is the closest. Add a profile if Plivo
becomes a production trunk.

**Test coverage:** Plivo is **only schema-checked**: the example trunk body validates against
the API in `test/conformance/deploy_trunks_test.go`. No simulated-trunk profile and no e2e call
exercise Plivo's shape; unlike VoBiz and the direct telco (`test/e2e/profiles_test.go`), every
check below is first tested on the spike.

What public pages say (to confirm):

* Outbound trunks authenticate with an IP access control list, a credentials list, or both;
  created in the console (Zentrunk, Outbound Trunks) or the API [P1].
* The termination SIP domain is shown on the trunk's page after creation; one guide gives
  `<trunk id>.zt.plivo.com` [V].
* Signalling on 5060 (UDP/TCP) and 5061 (TLS); media ports 10000–30000; G.711 μ-law and
  A-law; DTMF RFC 2833; SIP OPTIONS pings should go to the outbound trunk URI only [P2].
* Inbound trunks have no CPS limit [P2]. One guide says inbound calls carry `+` E.164 [E2].

Request from Plivo:

| # | Question | Fills / decides |
|---|---|---|
| P1 | Termination domain of our outbound trunk | `host` |
| P2 | IP ACL with our EIP (preferred) or a credentials list | `auth` (2.1) |
| P3 | Signalling addresses that deliver inbound calls (origination) | `inbound_source_cidrs` (2.16) |
| P4 | Number format both ways; caller-ID rules for Indian destinations (DLT/CLI rules, allowed numbers) | `number_format`, `caller_id_header` (2.4) |
| P5 | Outbound CPS and channel limits on our account | `cps`, `max_channels` (2.15) |
| P6 | Do they send Reason / Q.850 on failures? Session timers? | (2.9, 2.14) |

Checks to run first: 2.1, 2.4, 2.16, 2.3, 2.14.

### 6.4 Sources

* [L] LiveKit, *Vobiz SIP trunk*: <https://docs.livekit.io/telephony/start/providers/vobiz/>
* [E] ElevenLabs, *Vobiz*: <https://elevenlabs.io/docs/eleven-agents/phone-numbers/telephony/vobiz>
* [P1] Plivo, *SIP trunking*: <https://plivo.com/docs/sip-trunking>
* [P2] Plivo, *Technical specifications*:
  <https://plivo.com/docs/sip-trunking/concepts/technical-specifications>
* [V] Vapi, *Plivo SIP integration*: <https://docs.vapi.ai/advanced/sip/plivo>
* [E2] ElevenLabs, *Plivo*: <https://elevenlabs.io/docs/eleven-agents/phone-numbers/telephony/plivo>

None of these is VoBiz's own documentation; ask VoBiz for theirs.
