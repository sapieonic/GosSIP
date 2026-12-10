Trunk: vobiz-mumbai-1  Provider: VoBiz  Date: 2026-12-10  Tested by: Asha R  GosSIP version / boot id: v0.4.0 / boot_01KBZ3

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
| 2.12 | Two-way audio; RTP source = SDP address? media moves? | strict latching OK | completed / null / - / - / local / true | call_01NEW 2026-12-10T11:15:00Z | pass |
| 2.12 | Loss, jitter, time to first RTP | < 1 % loss, < 60 ms jitter | | | |
| 2.13 | DTMF payload type, end packets | RFC 4733, PT from SDP | | | |
| 2.14 | Busy: SIP code + Reason | `busy` | busy / null / 486 / 17 / remote / false; ring 6210 ms, talk 0 ms; notes: Reason: Q.850;cause=17 \| as expected<br>second line | call_01BUSY 2026-12-10T10:15:00Z | pass: Reason: Q.850;cause=17 \| as expected<br>second line |
| 2.14 | No answer: code + Reason, trunk timer | `no_answer` | | 2026-12-10T10:15:00Z | |
| 2.14 | Switched off / unreachable: code + Reason | `no_answer` or `failed` | | | |
| 2.14 | Invalid number: code + Reason | `failed` / `invalid_number` | | | |
| 2.14 | Congestion (if seen): code + Reason | `failed` / `carrier_congestion` | | | |
| 2.14 | Far-end BYE: Reason | `completed` / `remote` | | | |
| 2.15 | Max CPS, response when exceeded, Retry-After | `rate_limited` before 1xx | | | |
| 2.16 | Inbound source IPs, DID format, caller headers, patience after 100 | DID matched, 4 s budget fits | Inbound routed: notes: DID came as 91…<br>Inbound offer timeout: no_answer / offer_timeout / 480 / - / system / false | Inbound routed: call_01IN 2026-12-10T10:15:00Z<br>Inbound offer timeout: call_01TO 2026-12-10T10:15:00Z | Inbound routed: setting: DID came as 91…<br>Inbound offer timeout: action |
| 2.17 | TCP behaviour (if used) | | | | |
| 2.18 | Kill test: how long the trunk keeps the leg, what it bills, refresh/481 behaviour | leg torn down within ~`GOSSIP_SESSION_EXPIRES` | | | |

Settings to push for this trunk:

```json
{"host":"x.sip.vobiz.ai","auth":{"mode":"digest","password":"[redacted]"}}
```
