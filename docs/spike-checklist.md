# Phase-0 spike checklist: two real trunks

Before GosSIP carries production traffic, run these checks on **two real trunks** (to be named
by the owner; called *Trunk A* and *Trunk B* below). Each check confirms an assumption in the
code or the ADRs, or records a per-trunk setting that consumers must push. Copy the results
table (section 5) once per trunk and keep the captures.

Open questions this spike closes: digest `uri=` form, session-timer roles and UPDATE versus
re-INVITE, Reason header formats, `Require: 100rel`, how many 18x responses arrive, media moving
without a re-INVITE (LE §8, ADR 0023, ADR 0024), plus the two disputed G.711 table entries
(section 4).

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
  35 minutes with 1800 s). Play audio both ways.
* **Record:** `Session-Expires` and `refresher` in the 200 OK; `Min-SE`; any 422; who refreshes
  (uac = trunk, uas = us on outbound); whether refreshes use **UPDATE or re-INVITE**; the
  interval; for inbound calls, what the trunk's INVITE asks for.
* **GosSIP assumes:** we ask `refresher=uas` (trunk refreshes); if the trunk makes us refresh we
  send UPDATE (if the trunk allows it) or re-INVITE at SE/2 with the same SDP (ADR 0024).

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
* **GosSIP assumes:** strict latching (ADR 0023): a different source must send four valid
  packets in the first 5 s; after that the source is fixed.

### 2.13 DTMF

* **Do:** during an answered call, press `0`–`9`, `*`, `#`, with short and long presses.
* **Record:** the `telephone-event` payload type negotiated (often 101); the events and durations
  seen; whether the three end packets arrive; whether in-band tones only are sent; the `dtmf`
  frames received by the consumer.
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
* **Record:** whether the trunk keeps the connection, opens its own connections for in-dialog
  requests, and closes idle ones.

## 3. After the spike

* Put the working trunk settings (format, header, auth, register, codecs, limits, source CIDRs)
  in each consumer's trunk configuration.
* Add rows for every new SIP/Q.850 combination to `api/fixtures/failure-mapping.json`.
* Add a simulated-trunk script for every behaviour not yet covered (`test/simtrunk`).
* Write an ADR for any decision that changes (for example a looser latching rule).

## 4. G.711 table check (desk check, no trunk needed)

`internal/rtp` converts μ-law to A-law and back with two 256-entry tables. Its tests pin them
to the values in spandsp's transcription of ITU-T G.711 Tables 3 and 4. The widely copied Sun
`g711.c` differs in two pairs (`internal/rtp/g711_test.go`, `TestG711ReferencePairs`):

| Table | Input | GosSIP (spandsp) | Sun `g711.c` |
|---|---|---|---|
| μ-law → A-law (Table 3) | μ `0x2F` | A `0x1A` | A `0x05` |
| μ-law → A-law (Table 3) | μ `0xAF` | A `0x9A` | (the matching negative value) |
| A-law → μ-law (Table 4) | A `0x1A` | μ `0x2F` | μ `0x30` |
| A-law → μ-law (Table 4) | A `0x9A` | μ `0xAF` | (the matching negative value) |

Values are the transmitted octets (after the even-bit inversion of A-law and the inversion of
μ-law).

* **Do:** get ITU-T Recommendation G.711 (free from the ITU website) and read Tables 3 and 4.
  Convert the table entries for these four inputs into transmitted octets and compare.
* **Record:** the ITU values, who checked, the date.
* **If the ITU disagrees:** fix the tables in `internal/rtp/g711.go`, the expected pairs and the
  table hashes in `g711_test.go`, in one commit that cites the table.
* The two candidate values are adjacent codes (one quantisation step apart), so the difference is
  inaudible; the check is for correctness, not quality.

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
| 4 | G.711 entries μ 0x2F/0xAF, A 0x1A/0x9A vs ITU | spandsp values | | | |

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
