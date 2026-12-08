# GosSIP architecture

This document shows how GosSIP is put together: what talks to what, which package owns what,
how a call flows, and where state lives. The decisions behind it are in [`adr/`](adr/); the
build plan with interface sketches is [`plan.md`](plan.md). The contracts in [`../api/`](../api/)
are the source of truth for everything a consumer sees.

## 1. Context

GosSIP is one SIP/RTP edge shared by several **consumers** (today `agency` and `voice-core`).
To the trunks it is a SIP user agent. To each consumer it looks like a carrier: a REST control
API, signed HTTP callbacks, and a media WebSocket that GosSIP opens to the consumer.

```mermaid
flowchart LR
    subgraph Telcos["Telcos and aggregators (public internet / interconnect)"]
        T1["SIP trunk A<br/>IP-auth"]
        T2["SIP trunk B<br/>digest + REGISTER"]
    end

    subgraph Edge["GosSIP host (EC2, host networking, Elastic IP)"]
        G["gossip"]
        SP[("spool disk")]
    end

    subgraph VPC["Private network"]
        A["Agency<br/>(dialler, Node)"]
        V["voice-core<br/>(AI / announcement calls)"]
        P["Prometheus"]
    end

    S3[("Consumers' S3 buckets")]
    B["Agent browser / app"]

    T1 <-->|"SIP UDP/TCP 5060<br/>RTP 10000-19999 (G.711)"| G
    T2 <-->|"SIP + REGISTER<br/>RTP"| G
    A -- "REST control API<br/>(bearer token)" --> G
    V -- "REST control API" --> G
    G -- "signed callbacks,<br/>inbound offers (HTTPS)" --> A
    G -- "signed callbacks,<br/>inbound offers (HTTPS)" --> V
    G -- "media WebSocket (WSS)<br/>A-law 20 ms JSON" --> A
    G -- "media WebSocket (WSS)" --> V
    A -- "audio relay" --> B
    G --> SP
    G -- "recording upload<br/>(AWS SDK v2)" --> S3
    P -- "scrape /metrics<br/>(ops address)" --> G
```

Boundaries:

* **Trunk side (public).** Only SIP (UDP and TCP) and RTP. Packets from addresses that are not a
  known trunk source are dropped before parsing, with no response at all (ADR 0007).
* **Consumer side (private).** The control API and the ops listener bind to private addresses
  only; the binary refuses to start with a public one. Callbacks, offers and media sockets go
  only to URLs that match the consumer's configured prefixes (ADR 0022).
* **Never SIP to SIP.** An inbound INVITE can only become a WebSocket stream; an outbound INVITE
  is only built from an authenticated control call. There is no proxy, redirect or refer path.
* **Consumers own their engines.** GosSIP does no AMD, IVR, transcoding beyond G.711 μ-law ↔
  A-law, or carrier XML. Consumer adapters live in the consumers' repositories.

## 2. Packages

Arrows mean "imports" (plan §2.1). Lower layers never import higher ones; where a lower package
needs something from a higher one it defines a small interface and `cmd/gossip` (through
`internal/app`) wires it.

```mermaid
flowchart TD
    cmd["cmd/gossip<br/>internal/app"] --> control & inbound & session & register

    ctlapi["control/api<br/>(generated)"]
    control --> session & trunks & dids & limits & recording & config & ctlapi & telemetry
    inbound --> session & dids & trunks & callbacks & netguard & sip & telemetry
    dialog["sip/dialog"]
    session --> dialog & sdp & media & callbacks & recording & limits & trunks & telemetry
    register --> sip & trunks & telemetry
    trunks --> sip & netguard & telemetry
    media --> rtp & ws & telemetry
    ws --> signing & telemetry
    callbacks --> signing & telemetry
    aws["AWS SDK v2"]
    recording --> telemetry & aws
    dialog --> sip & sdp & telemetry
    sipgo["sipgo"]
    sip --> netguard & telemetry & sipgo

    subgraph leaves["Leaves: stdlib and pinned libraries only"]
        dids
        limits
        sdp
        rtp
        signing
        netguard
        config
        telemetry
    end
```

Test helpers are independent oracles: `test/simtrunk` uses sipgo and pion directly and must not
import `internal/sip`; `test/fakeconsumer` uses only `signing`, `contract` and the generated
client in `control/api`. The end-to-end and conformance suites build the whole service through
`app.New(cfg)`.

| Package | Owns |
|---|---|
| `config` | Environment variables, validation, consumer table (README table comes from `Describe()`). |
| `core` | Shared ids, contract enums, the redacting `Secret` type. |
| `netguard` | Address classes, resolve-and-pin for trunk hosts, SIP source filter, per-IP buckets. |
| `signing` | Signing v1 (`api/signing.md`): sign and verify, nonce cache. |
| `limits` | Global, reserved, consumer and trunk channel ceilings; consumer and trunk CPS buckets. |
| `sdp` | G.711 + `telephone-event` offer and answer, hold detection, direction mirroring. |
| `rtp` | Port pool, sockets, latching, jitter buffer, pacer, RTCP, RFC 4733, G.711 tables. |
| `sip` | sipgo user agent, read filter, Reason parsing, number formats, caller-ID headers, digest. |
| `sip/dialog` | Our dialog layer: INVITE state machines, CANCEL races, ACK/BYE, re-INVITE/UPDATE, session timers, PRACK. |
| `ws` | Media WebSocket client: signed upgrade, frame codec, drop-oldest queue, keep-alive. |
| `media` | Per-call bridge: RTP ↔ WebSocket, play-out queue with marks and clear, no-RTP timer, recorder tap. |
| `callbacks` | Signed, ordered per-call callback delivery with retry; the inbound offer client. |
| `recording` | Stereo WAV recorder, crash-safe spool, S3 uploader, presigned URLs. |
| `trunks` | Consumer-scoped trunk registry, OPTIONS prober, inbound source index. |
| `register` | REGISTER loops for trunks with `register.enabled`. |
| `dids` | DID table with single ownership. |
| `session` | Call actor, call manager, drain, failure classifier (`api/failure-mapping.md`). |
| `inbound` | Inbound INVITE routing: source → trunk → DID → offer → session. |
| `control` | HTTP control API on the generated strict server: auth, validation, idempotency, errors. |
| `telemetry` | JSON `slog` logger, metrics and the metric manifest ([`metrics.md`](metrics.md)). |

## 3. Outbound call

The consumer's `POST /v1/calls` blocks until the first SIP 1xx (100 Trying counts), a final
response, or the dial response timeout (4 s). Everything after the 201 arrives as callbacks.

```mermaid
sequenceDiagram
    autonumber
    participant C as Consumer
    participant API as control
    participant S as session (call actor)
    participant D as sip/dialog
    participant T as Trunk
    participant M as media + ws
    participant CB as callbacks

    C->>API: POST /v1/calls {to, from, trunk_id, stream_url, ...}<br/>Authorization, Idempotency-Key
    API->>API: auth → schema → URL prefixes → trunk → destination prefix<br/>→ draining? → trunk down?
    API->>S: Dial(consumer, request)
    S->>S: take channel leases, wait ≤ 1 s for CPS tokens
    S->>D: Invite(target, SDP offer PCMA/PCMU/telephone-event)
    D->>T: INVITE (Session-Expires: 1800#59;refresher=uas)
    T-->>D: 401/407 (digest trunks only)
    D->>T: INVITE with Authorization (CSeq + 1)
    T-->>D: 100 Trying
    D-->>S: Provisional(100)
    S-->>API: call view
    API-->>C: 201 Created {id: call_...}
    T-->>D: 180 Ringing / 183 (early media dropped)
    D-->>S: Provisional(180)
    S->>CB: ringing (once)
    CB->>C: POST callback "ringing" (signed)
    T-->>D: 200 OK (SDP answer)
    D->>T: ACK
    D-->>S: Answered(SDP)
    par
        S->>CB: answer
        CB->>C: POST callback "answer"
    and
        S->>M: open stream_url (signed GET, 3 s)
        M->>C: WebSocket upgrade, then "start"
    end
    loop every 20 ms
        T->>M: RTP (A-law or μ-law)
        M->>C: "media" (A-law, 160 bytes)
        C->>M: "media" / "mark" / "clear"
        M->>T: RTP, strictly paced
    end
    T->>D: BYE (Reason: Q.850#59;cause=16)
    D->>T: 200 OK
    D-->>S: RemoteBye(q850=16)
    S->>M: "stop" (remote_hangup), close 1000
    S->>S: Classify → completed, null, remote, then release leases
    S->>CB: hangup
    CB->>C: POST callback "hangup" {status, reason, sip_status, q850, ended_by, answered, ...}
```

Notes:

* Checks where nothing is sent (`invalid_request`, `url_not_allowed`, `not_found`,
  `destination_not_allowed`, `draining`, `trunk_down`, `quota_exceeded`, `capacity_exceeded`)
  return an error and create no call.
* A final non-2xx response before any 1xx returns a typed error (`auth_rejected`, `refused`,
  `rate_limited`) and **no callbacks**; no response at all within 4 s returns `504 not_sent`, and
  the attempt is abandoned (a late 1xx gets CANCEL, a late 200 gets ACK then BYE).
* `DELETE /v1/calls/{id}` before answer sends CANCEL (deferred until a 1xx has arrived); after
  answer it sends BYE. A 200 that crosses our CANCEL is ACKed and BYEd inside the dialog layer.
* Every ending goes through one pure function, `session.Classify`, which implements
  [`api/failure-mapping.md`](../api/failure-mapping.md) and is tested with every row of
  `api/fixtures/failure-mapping.json`.

## 4. Inbound call

```mermaid
sequenceDiagram
    autonumber
    participant T as Trunk
    participant SIP as sip (read filter)
    participant IN as inbound
    participant CB as callbacks
    participant C as Owning consumer
    participant S as session (call actor)
    participant M as media + ws

    T->>SIP: INVITE sip:+918047112233@edge
    SIP->>SIP: source IP allowed? (unknown → silent drop, counted)
    SIP->>IN: INVITE
    IN-->>T: 100 Trying
    IN->>IN: source → candidate trunks → DID → owner<br/>(no match → 403/404, counted, no callback)
    IN->>IN: draining? → 503 + Retry-After
    IN->>IN: channel lease (no CPS for inbound)
    IN->>CB: inbound-offer (budget 4 s from the INVITE)
    CB->>C: POST offer_url (signed)
    C-->>CB: 200 {"action":"stream", stream_url, max_duration_s, record}
    CB-->>IN: answer
    IN->>S: AcceptInbound(dialog, route)
    S-->>T: 180 Ringing
    S-->>T: 200 OK (SDP answer)
    T->>S: ACK
    S->>M: open stream_url (signed GET), then "start"
    Note over T,M: media flows both ways as for outbound
    T->>S: BYE
    S->>M: "stop", close 1000
    S->>CB: inbound-status (exactly once)
    CB->>C: POST callback "inbound-status"
```

Other branches:

* `{"action":"reject","sip_status":N}` → the edge answers N (403, 404, 480, 486, 503 or 603);
  `inbound-status` is `canceled`/`declined`.
* No valid answer within the budget (timeout, non-200, bad JSON, schema failure) → the DID's
  fallback clip is played (answer, play, BYE) if one is set, else 480. The edge never defaults
  to `stream`.
* The caller sends CANCEL while the offer is pending → 200 to the CANCEL, 487 to the INVITE,
  `inbound-status` `canceled`.
* INVITEs on a registered trunk are matched through the registration: the registry adds the
  trunk's pinned addresses to its inbound sources.

## 5. Call actor and concurrency

One goroutine per call owns all call state (ADR 0020). Every input reaches it as an event on
one channel, so races such as "DELETE while a 200 arrives" or "ring timeout and 200 together"
resolve in one order that a unit test can reproduce.

```mermaid
flowchart LR
    subgraph Inputs
        DE["dialog events<br/>Provisional, Answered, Failed,<br/>RemoteBye, ReInvite, SessionExpired"]
        API["control commands<br/>Hangup, StartRecording<br/>(with reply channel)"]
        TM["timers<br/>ring_timeout, max_duration,<br/>drain deadline"]
        MD["media state changes<br/>media timeout, stream lost (reconnect), hold"]
    end

    Q(["one event channel"])
    A["call actor goroutine<br/>state machine, timers, leases"]

    DE --> Q
    API --> Q
    TM --> Q
    MD --> Q
    Q --> A

    A -- "Cancel / Bye / Abandon" --> DLG["sip/dialog"]
    A -- "Emit(event)" --> CBQ["callbacks: per-call ordered queue"]
    A -- "start / stop" --> BR["media bridge"]
    A -- "Release()" --> L["limits leases"]

    subgraph Hot["Media hot path (outside the actor)"]
        RR["RTP reader"] --> JB["jitter buffer"] --> WW["WS writer"]
        WR["WS reader"] --> PQ["play-out queue"] --> PC["pacer"]
    end
    BR --- Hot
```

Rules:

* A goroutine that is not the actor never changes call state.
* The media hot path (per call: RTP reader, pacer, WebSocket writer, reader and pinger) talks
  through bounded drop-oldest queues and only sends *state changes* to the actor.
* Shared registries (calls, trunks, DIDs, idempotency keys) use `sync.RWMutex` around small maps
  and return copies. `limits` uses one mutex with tiny critical sections.
* Callback delivery runs outside the actor: one ordered queue per call, at most one request in
  flight per call, retries with back-off from 0.5 s doubling to 30 s plus jitter, for up to
  10 minutes, on 408, 429, 5xx, time-outs and connection errors. Other 4xx answers are dropped
  and counted. Every attempt is signed afresh.

## 6. Media path

```mermaid
flowchart LR
    subgraph Trunk
        TR["trunk RTP"]
    end

    subgraph RTP["internal/rtp"]
        SOCK["UDP socket<br/>(even port; RTCP on odd)"]
        LATCH["strict latching<br/>5 s window, 4 packets"]
        DTMF["RFC 4733 parser"]
        CONV["μ-law → A-law<br/>(table)"]
        JB["adaptive jitter buffer<br/>40–60 ms, silence on underrun"]
        PACER["pacer: exactly 20 ms,<br/>own seq/timestamp,<br/>comfort silence 0xD5"]
    end

    subgraph MEDIA["internal/media"]
        NORTP["no-RTP timer 30 s<br/>(suspended on hold)"]
        PQ["play-out queue<br/>≤ 2 s, re-cut to 160 B,<br/>marks in band, clear"]
        TAP["recorder tap"]
    end

    subgraph WS["internal/ws"]
        OUTQ["send queue 1 s<br/>drop oldest media;<br/>priority lane for control"]
        INQ["strict decoder<br/>media, mark, clear"]
    end

    C["consumer<br/>stream_url"]
    REC["recording<br/>stereo WAV in spool"]

    TR --> SOCK --> LATCH
    LATCH --> DTMF -- "dtmf frame" --> OUTQ
    LATCH --> CONV --> JB -- "20 ms frame" --> OUTQ --> C
    JB --> NORTP
    JB -- "trunk side" --> TAP
    C --> INQ --> PQ --> PACER --> SOCK
    PACER -- "consumer side (as played)" --> TAP
    PQ -- "mark echoes" --> OUTQ
    TAP --> REC
```

Key points (ADR 0005, 0023, 0025, 0027):

* **Latching.** Before the first packet the edge sends to the SDP address. During a 5 s window
  from answer, a packet from the exact SDP address latches at once; any other source needs four
  consecutive valid packets. After the window, packets from other addresses are dropped and
  counted. Early media before 200 OK is dropped and never latched.
* **Towards the consumer.** RTP → jitter buffer (40–60 ms, whole frames) → one `media` frame per
  20 ms. If the socket backs up, the oldest media frames are dropped (1 s queue); `start`,
  `dtmf`, mark echoes and `stop` are never dropped.
* **Towards the trunk.** Consumer audio of any length is re-cut into 160-byte frames and queued
  (cap 2 s, drop oldest). The pacer sends exactly one frame every 20 ms, and comfort silence when
  the queue is empty. A `mark` is echoed when the audio before it has been sent; `clear` flushes
  the queue and echoes pending marks with `cleared: true`.
* **Hold.** `sendonly`, `inactive` or `c=0.0.0.0` towards us suspends the no-RTP timer and the
  flow of media frames to the consumer; `max_duration` still applies.
* **Socket drop.** A socket that drops mid-call (anything but the edge's own `stop`) does not end
  the call: the bridge flushes the play-out queue, holds the pending marks, keeps the trunk on
  comfort silence and drops (and counts) trunk audio, while the call actor redials `stream_url`
  with back-off for `GOSSIP_STREAM_RECONNECT_WINDOW` (default 10 s, at most 5 reconnects per
  call). A new socket gets a `start` with `resumed: true` and `previous_stream_id`, then the
  held marks echoed `cleared: true`; if the window passes the call ends `stream_lost`.
* **Recorder tap.** Sees one trunk frame and one consumer frame (as played, silence included)
  per 20 ms tick, so the two channels stay aligned.

## 7. Recording, spool and upload

```mermaid
sequenceDiagram
    autonumber
    participant S as session
    participant R as Recorder
    participant FS as spool dir
    participant U as Uploader
    participant S3 as consumer's S3 bucket
    participant CB as callbacks
    participant C as consumer

    Note over S: record=true at dial / in offer answer,<br/>or POST /v1/calls/{id}/recording
    S->>R: attach recorder tap
    R->>FS: {call_id}.json (temp, fsync, rename)
    loop each 20 ms
        R->>FS: append stereo PCM to {call_id}.wav.tmp
    end
    S->>R: Close (call ended)
    R->>FS: fix RIFF header, fsync, rename to {call_id}.wav,<br/>update {call_id}.json (sha256, duration)
    S->>CB: hangup {recording_pending: true}
    R->>U: Enqueue(item)
    loop until uploaded or max spool age
        U->>S3: PutObject {prefix}yyyy/mm/dd/{call_id}.wav (checksum)
        S3-->>U: 200 / error → back-off
    end
    U->>CB: recording {status: uploaded, bucket, key, sha256, ...}<br/>(stored next sequence)
    CB->>C: POST callback "recording"
    U->>FS: delete {call_id}.wav and .json
    Note over U,FS: at start-up: scan spool, repair headers of calls that never closed,<br/>delete half-written temp files, resume pending uploads.<br/>After the max spool age: move to failed/, recording status failed.
```

* Format: WAV, stereo, 16-bit PCM, 8 kHz; channel 0 is the trunk, channel 1 the consumer as
  played (ADR 0026). About 0.96 MB per minute.
* `GET /v1/calls/{id}/recording` answers 302 to a presigned URL (5 minutes by default), 409
  with `Retry-After` while the upload is pending.
* The `recording` callback carries the sequence number stored in the spool metadata, so it is
  still in order after a restart.

## 8. Drain and shutdown

```mermaid
stateDiagram-v2
    [*] --> Serving
    Serving --> Draining: POST /v1/admin/drain or SIGTERM
    Draining --> Ending: deadline reached (default 600 s)
    Draining --> Exiting: no live calls left
    Ending --> Exiting: CANCEL / BYE with Q.850 41 "system_shutdown"
    Exiting --> [*]: callbacks flushed (bounded), process exits
```

While draining: new `POST /v1/calls` get `503 draining` with `Retry-After`; new inbound INVITEs
get 503 with Retry-After and no callback; `GET /v1/health` shows `status: draining`. Drain
cannot be undone except by restarting. See [`operations.md`](operations.md#5-drain-and-restart).

## 9. State, and what a second instance would need

Everything lives in memory in one process, except recordings waiting in the spool. The boot id
(`boot_` + ULID, new for every start) tells consumers that the in-memory tables were lost.

| State | Where it lives today | Lost on restart? | With two instances |
|---|---|---|---|
| Trunk table (incl. digest passwords) | `trunks` registry, memory | yes: consumers re-push on a new boot id | consumers push to every instance, or a shared store |
| DID table | `dids`, memory | yes: re-pushed after trunks | one authority for single ownership (shared store), plus routing of each DID's INVITEs |
| Calls (id → owner, view kept 24 h) | `session` manager, memory | yes | call id → instance lookup (shared store) or route by id prefix; GET/DELETE proxied to the owner |
| Idempotency keys (24 h) | `control`, memory | yes: a retry after restart may dial again | shared store with TTL, keys global per consumer |
| Channel and CPS counters | `limits`, memory | yes (calls are gone too) | shared counters, or split each quota per instance |
| REGISTER bindings | `register` loops | re-registered at start | one registering instance per trunk (lease), or one Contact per instance |
| Callback sequence per call | call actor | yes (call is gone) | unchanged: a call never moves between instances |
| Signing nonce cache | consumer side | — | unchanged |
| Recording spool | local disk | **no**: start-up scan resumes | unchanged per instance; S3 is already shared |
| RTP ports, SIP sockets, Elastic IP | host | — | each instance has its own EIP; trunks must allow both |
| Boot id | process | new every start | per instance; health reports it per instance |

Call ids are ULIDs, so no coordination is needed to create them. Nothing in the contracts
assumes one instance, except that `X-Gossip-Boot-Id` names the instance that answered.
