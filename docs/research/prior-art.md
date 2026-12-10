# Prior art: how mature SIP/RTP systems solve our problems

Status: research note, input to the ADRs in `docs/adr/`. Date: December 2026.

## Purpose and ground rules

GosSIP is a small SIP/RTP edge between telco trunks and our two consumers (Agency and MagickVoice core). Most of what it must do has been solved, many times, by large open-source projects. This note records how they solve it, so our design choices are informed and our ADRs can point at evidence.

Rules followed while writing this:

- **No code was copied.** Asterisk and Kamailio are GPLv2, rtpengine is GPLv3, FreeSWITCH is MPL 1.1, drachtio is MIT. Everything below is a paraphrase of a *pattern*, in our own words. File paths, function names and approximate line numbers are given so a reader can check the original.
- Where a project's behaviour lives in a library we did not fetch (pjproject for Asterisk, sofia-sip for FreeSWITCH and drachtio), we say so.
- Every "What GosSIP will do" paragraph is consistent with the agreed decisions in the product brief (section 2). Where prior art suggests something the brief does not cover, it is marked **open point** for an ADR to settle.

ADRs should cite sections as `docs/research/prior-art.md#PA-n`.

### Sources (shallow clones, December 2026)

| Project | Repository | Commit | Licence | Parts read |
|---|---|---|---|---|
| Asterisk | github.com/asterisk/asterisk | `ec6a521` | GPLv2 | `res/res_pjsip*.c`, `res/res_pjsip/`, `res/res_rtp_asterisk.c`, `channels/chan_websocket.c`, `res/ari/resource_channels.c`, `main/*jitterbuf*`, `main/abstract_jb.c`, `include/jitterbuf.h`, sample configs |
| FreeSWITCH | github.com/signalwire/freeswitch | `d0efea5` | MPL 1.1 | `src/mod/endpoints/mod_sofia/`, `src/switch_rtp.c`, `src/switch_core_media.c`, `src/switch_jitterbuffer.c`, `src/switch_ivr_originate.c` |
| mod_audio_stream | github.com/amigniter/mod_audio_stream | `da8b068` | MIT (with exception) | whole repo |
| Kamailio | github.com/kamailio/kamailio | `f0e422f` | GPLv2 | `src/modules/{nathelper,pike,permissions,sanity,htable}`, `etc/kamailio.cfg` |
| drachtio | github.com/drachtio/drachtio-server, drachtio-srf | `6f6d617`, `29ad4ff` | MIT | whole repos |
| rtpengine | github.com/sipwise/rtpengine | `09237cb` | GPLv3 | `daemon/`, `docs/` |

All six were fetched. Large repos used `--filter=blob:none --sparse`. pjproject and sofia-sip were **not** fetched; behaviour attributed to them is from their public documentation and is marked as such.

---

<a id="PA-1"></a>
## PA-1 NAT and external address

### What they do

**Asterisk.** `res/res_pjsip_nat.c`, `process_nat()` (around line 319) runs on every outgoing message. If the transport has `external_signaling_address`, it rewrites the host (and optional port) of our **Contact** and of the top **Via** `sent-by`. It skips the rewrite when the destination is inside `local_net` (`ast_sip_transport_is_local`, around line 368), and it does not touch the Contact of a REGISTER response or a 302. SDP `c=` lines are rewritten separately to `external_media_address` in `res/res_pjsip_sdp_rtp.c`, `change_outgoing_sdp_stream_media_address()` (around line 2685). For the far end, `handle_rx_message()` (around line 200) offers two per-endpoint switches: `force_rport` (always reply to the packet's source port, as RFC 3581 rport does) and `rewrite_contact` (replace the peer's Contact with the packet's source address so in-dialog requests reach it through its NAT). The original host is kept in an `x-ast-orig-host` URI parameter so it can be restored later (`save_orig_contact_host`, line 44).

**FreeSWITCH.** `mod_sofia/sofia.c` profile options `ext-sip-ip` and `ext-rtp-ip` (around lines 5177 and 5269) accept a literal IP, `auto-nat`, or a STUN lookup. `sofia_glue_check_nat()` (`sofia_glue.c`, line 43) decides per peer: the external address is used only when the peer is outside `local-network-acl` and not loopback. Registration and OPTIONS to gateways get an explicit external Via from `sofia_glue_create_external_via()` (line 773).

**Kamailio.** `nathelper` is about *peers* behind NAT: `nat_uac_test()` with a bitmask of heuristics (private Contact, Via received differs from source, private SDP address, port mismatch), `fix_nated_contact()`, `add_contact_alias()`/`handle_ruri_alias()` and `fix_nated_sdp()` (see `src/modules/nathelper/README` section 5 and `nathelper.c` lines 111 to 133). The default `etc/kamailio.cfg` applies these only when the test says the peer is behind NAT (around lines 923 to 976).

### What GosSIP will do

- One configured `external_ip` (the AWS Elastic IP). The service binds to the host's private address and writes `external_ip` into the top Via `sent-by`, our Contact, SDP `o=` and `c=`. There is no "local network" exception: every trunk is public by decision (trunk host pinning refuses private addresses), so we always rewrite. This is simpler than Asterisk/FreeSWITCH, which must handle mixed LAN/WAN peers.
- Always send responses back to the request's **source** IP and port (rport behaviour), whatever the Via says. This is safe because only allow-listed sources get any response at all (PA-9).
- In-dialog requests (BYE, re-INVITE answers) go to the remote target from the trunk's Contact, **except** when that Contact is private, loopback, link-local or not resolvable to the pinned trunk addresses. Then we fall back to the pinned trunk address (Asterisk's `rewrite_contact` idea, but driven by our SSRF rules rather than a flag). We never send SIP to a private address.
- RTP targets follow the same rule; actual RTP source is handled by latching (PA-4).

---

<a id="PA-2"></a>
## PA-2 Session timers (RFC 4028)

### What they do

**Asterisk.** Session timers are handled by pjproject's timer module, which Asterisk enables in `res/res_pjsip_session.c` (`pjsip_timer_init_module`, around line 6278) and configures per dialog with `pjsip_timer_init_session` (around lines 3391 and 4090). Endpoint options are `timers` (`no`/`yes`/`required`/`always`), `timers_min_se` (default 90) and `timers_sess_expires` (default 1800), registered in `res/res_pjsip/pjsip_configuration.c` (around lines 225 to 250 and 2294). The config check (around line 1655) refuses `min_se` below 90 and `sess_expires` below `min_se`. Handling of 422 (retry with the peer's `Min-SE`) and the "BYE when no refresh arrives" timer live in pjproject.

**FreeSWITCH.** Profile `session-timeout` and `minimum-session-expires` (`sofia.c`, around lines 5332 and 5701; values below 90 are raised to 90) and `enable-timer`. The refresher role is chosen in `sofia_glue.c` around line 1648: on an outbound leg FreeSWITCH asks to be the refresher itself (`nua_local_refresher`); on an inbound leg it asks the remote side to refresh. Optional `update_refresher` refreshes with UPDATE instead of re-INVITE. 422 handling and expiry are in sofia-sip.

### What GosSIP will do

The brief fixes our role: **we are the refreshed side** (we answer refreshes, we do not send them).

- Outbound INVITE: `Supported: timer`, `Session-Expires: 1800;refresher=uas`, `Min-SE: 90`. Asking for `refresher=uas` makes the trunk the refresher; RFC 4028 says the UAS keeps a refresher value that the UAC chose.
- On 422 with `Min-SE: N`, resend the INVITE once with `Session-Expires` and `Min-SE` raised to N (cap N at, say, 7200 s; above that, fail as `refused`). This is the same retry pjproject and sofia-sip do internally.
- If the 200 OK has no `Session-Expires`, there is no timer; the 30 s no-RTP timeout (PA-10) and `max_duration` are our safety nets for dead calls.
- When a timer is active: every re-INVITE or UPDATE from the trunk resets it. If no refresh arrives, send BYE at `expiry - min(32 s, Session-Expires/3)` (RFC 4028 section 10), and report `completed` with a reason such as `session_timer_expired`.
- Inbound INVITE (phase 3): if it has `Session-Expires` below 90, reply 422 with `Min-SE: 90`. Otherwise answer with `Require: timer` and `refresher=uac` (the trunk refreshes).
- **Open point:** if a trunk insists that *we* refresh (inbound request with `refresher=uas`, or a 2xx with `refresher=uac` on an outbound call despite our request), the RFC obliges us to refresh. Cheapest safe option: send an UPDATE without a body (or a re-INVITE with our unchanged SDP) at `Session-Expires/2`. Without it the trunk will tear the call down. The ADR should choose between implementing this small refresher or rejecting such calls.

---

<a id="PA-3"></a>
## PA-3 re-INVITE and UPDATE: hold, same SDP, glare

### What they do

**Asterisk.** `res/res_pjsip_session.c`:

- If a re-INVITE arrives while an INVITE transaction is already running on the dialog, Asterisk returns early and lets pjproject reply **491 Request Pending** (around line 2868). A retransmission of a deferred re-INVITE is ignored; a *new* one is answered 491 (around line 2887).
- When *our* re-INVITE gets 491, `reschedule_reinvite()` (around line 4388) retries after a random delay: 2.1 to 4.1 s if we own the Call-ID (we were the original UAC), otherwise 0 to 2 s (around line 4450). This is the RFC 3261 section 14.1 rule.
- Hold detection in `res/res_pjsip_sdp_rtp.c`, `set_session_media_remotely_held()` (around line 1800): the remote is on hold if the stream address is null or `0.0.0.0`, or the media has `sendonly` or `inactive`.

**FreeSWITCH.** `mod_sofia/sofia.c`: a re-INVITE whose SDP is byte-for-byte the same as the last remote SDP is flagged as a duplicate (around line 7550) and not renegotiated (line ~8553). A re-INVITE **without** SDP sets `TFLAG_NOSDP_REINVITE` (around line 8092): FreeSWITCH puts its current SDP in the 200 OK as an offer and takes the answer from the ACK. Hold is detected in `switch_core_media.c` (around lines 5264 to 5304): `sendonly`, `inactive`, or a `0.0.0.0` connection address; a session-level `sendonly` wins over media-level. On hold the RTP missed-packet timeout is relaxed (around line 5316).

### What GosSIP will do

- Accept re-INVITE and UPDATE from the trunk at any time after the dialog is confirmed. Answer with **the same SDP** we sent before: same address, port, codec, payload types and the same `o=` session version, so the trunk sees no change.
- One exception for correctness (RFC 3264 section 6.1): the direction attribute mirrors the offer. Offer `sendonly` gets `recvonly`; `inactive` gets `inactive`; `sendrecv` or none gets `sendrecv`. Only then increment the `o=` version, because the body changed. Treat `sendonly`/`inactive`/`c=0.0.0.0` as remote hold: stop sending RTP (or send nothing but keep the pacer running), and switch to the hold timeout in PA-10. Do not send any hold event to consumers in phase 1 (the brief has no frame for it); log and count it.
- If the new offer moves the trunk's media address or port, update the RTP target and re-open latching (PA-4).
- If the new offer has no G.711, reply 488 to that re-INVITE only and keep the call on its old media (RFC 3261 says a failed re-INVITE does not end the call).
- A re-INVITE without SDP: put our current SDP in the 200 OK as the offer and read the answer from the ACK (FreeSWITCH pattern).
- Glare: we never send re-INVITEs in phases 1 to 3 (unless the PA-2 open point adds a refresher), so we only need the UAS side: a re-INVITE or UPDATE that arrives while another one from the trunk is still in progress gets **491** (or 500 with `Retry-After: 0-10` for an UPDATE that overlaps an INVITE, per RFC 3311). If we ever do send re-INVITEs, copy Asterisk's randomised retry ranges.

---

<a id="PA-4"></a>
## PA-4 RTP latching (symmetric RTP) and its security risk

### What they do

Symmetric RTP means: send our RTP to wherever the peer's RTP comes *from*, not only to the SDP address. It fixes NAT, but naive latching lets anyone who can guess our port send one packet and steal the call audio (the 2017 "RTP Bleed" attack; Asterisk advisory AST-2017-005).

**Asterisk** (`res/res_rtp_asterisk.c`). `strictrtp` has three modes (`no`, `yes`, `seqno`; enum around line 175, default `yes`). The source state is OPEN, LEARN or CLOSED (around line 169). In `ast_rtp_read()` (from line 8477; the switch at around line 8598):

- In LEARN, a packet from the **negotiated SDP address** is accepted at once and becomes the source.
- Any other address is only a *candidate*. It must send `learning_min_sequential` (default 4, line 146) packets with consecutive sequence numbers; with `strictrtp=yes` they must also not arrive faster than a minimum duration (about 9 ms per packet, `CALC_LEARNING_MIN_DURATION`, line 159). See `rtp_learning_rtp_seq_update()` around line 3661.
- Competing streams reset each other's count, so an attacker cannot win while the real stream keeps flowing.
- Learning closes after `STRICT_RTP_LEARN_TIMEOUT` (5000 ms, line 187) once a source is known; then packets from any other address are dropped.
- RTCP is only trusted when its SSRC matches the learned stream (around line 6985).
- With `rtp_symmetric` (NAT property, around line 8749) the send target follows the learned source, but only if the remote has asked for media, so it never starts sending during remote hold.

**FreeSWITCH** (`src/switch_rtp.c`). With auto-adjust on, packets from a different address are counted (`autoadj_tally`); after `autoadj_threshold` (default 10) such packets inside a window of 20 (set around line 5554) the target moves to the new address (around line 8196) and auto-adjust is **switched off**, so it latches once. Optional `rtp_auto_adjustment_wait_for_advertised_ms` waits for the SDP-advertised address first, and `rtp_packet_not_advertised_reject_threshold` keeps a small LRU of foreign sources to reject floods (structures around line 318, setup around line 4749).

**rtpengine** (`daemon/media_socket.c`, `media_packet_address_check()`, around line 3215). It waits **3 seconds after the last signalling event** before committing to an address. Learning modes (`docs/rtpengine.md`, `--endpoint-learning`): `delayed` (3 s then first packet), `immediate`, `off`, and `heuristic`, which ranks candidates: exact SDP address and port, then same address other port, then same port other address, then anything (around lines 3320 to 3375). With `strict source`, packets from other addresses are dropped after learning (`docs/ng_control_protocol.md`, "strict source"); `asymmetric` disables learning. New signalling restarts learning.

### What GosSIP will do

Decision: symmetric RTP latching. Combine the three into one strict scheme:

1. Before the first packet, send to the SDP address from the trunk's answer (or offer, inbound).
2. **Learning window** opens at 200 OK/ACK and again after any re-INVITE that changes media; it lasts 5 s (Asterisk) and is restarted by signalling (rtpengine).
3. A packet from the exact SDP address and port is accepted and latched at once.
4. Any other source must send 4 consecutive packets (sequence numbers increasing by one, same SSRC, G.711 or telephone-event payload type, 160-byte audio or valid RFC 4733 payload) at a believable pace before it can win. Another source interleaving resets the count.
5. A latched source can be replaced inside the window only by the same probation; after the window closes, the source is **closed**: packets from any other address are dropped and counted (suggested metric `sip_rtp_foreign_drops_total{consumer}`).
6. RTCP is accepted only from the latched IP and with a known SSRC.
7. While the trunk has us on hold, never start sending because of incoming packets (Asterisk's rule).

Add random port choice (PA-5) so guessing a live port is hard in the first place.

---

<a id="PA-5"></a>
## PA-5 RTP port allocation

### What they do

**rtpengine** keeps a free-port queue per interface that is filled in **random order** at start-up with an unbiased shuffle using a strong random source (`daemon/media_socket.c`, `__append_free_ports_to_int()`, around line 811). Ports are taken from the head and returned to the tail (`reserve_port`/`release_reserved_port`, around lines 757 to 790), so a port just released is the last to be reused. Range checks are in `daemon/main.c` (around line 320). **Asterisk** picks a port from `rtpstart`/`rtpend` (`configs/samples/rtp.conf.sample`, lines 8 to 11), RTP on an even port and RTCP on the next.

### What GosSIP will do

- Range from config, default 10000–19999. Use even ports for RTP and the next odd port for RTCP: 5000 pairs, more than the channel ceiling.
- Allocate from a pre-shuffled free list (`crypto/rand`); release to the tail so a port rests as long as possible before reuse. This stops late packets from a finished call reaching a new call on the same port.
- If the pool is empty, refuse the call before sending the INVITE (`not_sent` outbound, 503 inbound) and count it. Fail start-up if the range is invalid or smaller than the global channel ceiling.

---

<a id="PA-6"></a>
## PA-6 Jitter buffer and paced sender

### What they do

**Asterisk** has two implementations behind `main/abstract_jb.c` (`jbenable`, `jbmaxsize`, `jbresyncthreshold`, `jbimpl`, `jbtargetextra`; names in `include/asterisk/abstract_jb.h`):

- **Fixed** (`main/fixedjitterbuf.c`, defaults in `main/fixedjitterbuf.h`: size 200 ms, resync threshold 1000 ms). A frame too late or too far ahead is dropped unless the jump is bigger than the threshold, in which case the buffer resynchronises (`resynch_jb()`, around line 136).
- **Adaptive** (`main/jitterbuf.c`, constants in `include/jitterbuf.h`). It keeps the last 500 delays (`JB_HISTORY_SZ`), ignores the worst 3 % (`JB_HISTORY_DROPPCT`) and sizes the buffer to the remaining spread plus `JB_TARGET_EXTRA` (40 ms). It changes size at most every `JB_ADJUST_DELAY` (40 ms) and fills gaps by asking for interpolation (`JB_INTERP`). `check_resync()` (around line 116) resyncs after more than three large delay jumps in a row.

**FreeSWITCH** (`src/switch_jitterbuffer.c`, set up in `switch_core_media.c` around line 2401). `jitterbuffer_msec` takes a minimum and maximum length (in ms or in packets with a `p` suffix). The buffer tracks good and missed frames per period (`period_miss_pct`, `consec_good_count`) and grows by one frame on misses, shrinking again when things are good (`jb_frame_inc_line`, around line 541).

**rtpengine** (`daemon/jitter_buffer.c`; options in `docs/rtpengine.md` around line 1170). A fixed size in packets by default. With `--jb-adaptive` it sizes to mean jitter plus four standard deviations, needs 10 samples first, recalculates every 10 packets and is clamped by `--jb-adaptive-min/max` (default max 300 ms). On overflow it discards only as many old packets as the elapsed time justifies (`try_burst_aware_discard()`, around line 216) instead of flushing everything.

### What GosSIP will do

Decision: 40–60 ms adaptive buffer towards the consumer; strict 20 ms paced sender towards the trunk; comfort silence on underrun.

- **Trunk to consumer.** Order packets by sequence number; play out on a 20 ms clock. Target delay starts at 40 ms and may grow to 60 ms using an Asterisk-style history (recent delays, ignore the worst few per cent). Grow or shrink only by whole 20 ms frames, and only when the change is needed for a while (no faster than once per second) to avoid churn. G.711 has no VAD from most trunks, so shrinking means dropping one frame.
- Late packets (behind the play-out point) are dropped and counted. A timestamp or sequence jump much larger than the buffer (for example over 1 s, or several big jumps in a row) means a new talk-spurt or source: resync instead of dropping everything (Asterisk/FreeSWITCH resync idea).
- On underrun, emit A-law silence (`0xD5` bytes) so the consumer always gets a steady 50 frames per second.
- Hard cap of a few hundred ms of queued audio; above it, drop oldest (rtpengine's burst-aware discard, simplified).
- **Consumer to trunk.** No jitter buffer; a play-out queue drained by a monotonic 20 ms ticker that stamps sequence numbers and timestamps itself. Timestamps advance by 160 even when we send silence, so the trunk's own jitter buffer never sees gaps. Set the RTP marker bit on the first packet after silence or a `clear`.

---

<a id="PA-7"></a>
## PA-7 RFC 4733 DTMF

### What they do

**Asterisk** (`res/res_rtp_asterisk.c`, `process_dtmf_rfc2833()`, line 6114):

- The event's **RTP timestamp identifies one key press**. An end packet (E bit) produces a digit only if its sequence number is new and its timestamp is newer than the last ended event (around line 6186). The usual three redundant end packets therefore produce one digit.
- After an event has ended, more packets with the same timestamp are fed to the core only for filtering, never as new digits (around line 7529).
- Out-of-order packets (sequence number a little behind, or timestamp not newer than the last end) are dropped (around line 6206).
- A new digit while another is in progress ends the old one first.
- The 16-bit duration can wrap after about 8 s; Asterisk extends it (around line 6175).
- If the end packet is lost, a timeout (`dtmftimeout`, default 150 ms worth of samples after the last duration, line 142) closes the digit.
- When sending, the end packet is sent **three times** (`ast_rtp_dtmf_end_with_duration()`, around line 4741).
- Events above 16 (flash) are ignored.

**FreeSWITCH** (`src/switch_rtp.c`, `handle_rfc2833()`, line 633). Same idea: the event timestamp is the key (`in_digit_ts`), the last finished timestamp is remembered (`last_in_digit_ts`) so repeated ends are ignored, a different timestamp ends the current digit, and duration wrap is counted with a `flip` counter. Sending (`do_2833()`, line 5639) repeats the end packet three times.

`res/res_pjsip_dtmf_info.c` shows SIP INFO DTMF (`application/dtmf-relay` and `application/dtmf`) for completeness; we do not need it.

### What GosSIP will do

Decision: receive RFC 4733 and send `dtmf` frames, nothing more.

- Offer and accept `telephone-event/8000` (prefer PT 101 in our offers, take whatever PT the trunk uses). Events 0–15 only; ignore others.
- Key each event by `(SSRC, RTP timestamp)`. Emit **one** `dtmf` frame per event, on the first end packet, with digit and duration in ms. Remember the last few finished keys to swallow redundant end packets.
- If no end packet arrives within about 1 s of the last packet for that event (or a new event timestamp starts), close the digit and emit it anyway, with a flag that the end was not seen.
- Drop out-of-order event packets, handle 16-bit duration wrap.
- DTMF packets do not go to the jitter buffer as audio; the buffer plays silence (or the last audio policy) for those 20 ms slots.
- We never send DTMF towards the trunk in phases 1–3.

---

<a id="PA-8"></a>
## PA-8 Registration refresh and trunk health

### What they do

**Asterisk** (`res/res_pjsip_outbound_registration.c`):

- Re-registers `REREGISTER_BUFFER_TIME` (10 s, line 447) before the expiry the **server granted** (`handle_registration_response()`, around line 1518).
- A `Retry-After` header wins (around line 1550).
- "Temporary" failures (408, 500, 502, 503, 504, 6xx, and 401/407 unless `auth_rejection_permanent`) retry after `retry_interval` (default 60 s) up to `max_retries` (default 10), then stop (`sip_outbound_registration_is_temporal()`, line 1220).
- 403 can retry after `forbidden_retry_interval`; other fatal codes after `fatal_retry_interval` (both default 0, meaning give up).
- Incoming calls can be matched to the registration with a `line` parameter in the Contact (`line_identify()`, line 726).

**FreeSWITCH** (`mod_sofia/sofia_reg.c`, `sofia_reg_check_gateway()`, line 316):

- Gateway state machine: UNREGED, TRYING, REGED, FAILED, FAIL_WAIT, TIMEOUT.
- After success the next refresh is at `expires - 15 s` when expires is over 30 s, otherwise at half the expiry.
- A timeout is counted as failure code 908.
- Retry delay is `retry_seconds` for 503 and timeouts, otherwise `retry_seconds × failures` (linear backoff), with an optional `fail_908_retry_seconds`.
- Gateway pings (OPTIONS) use hysteresis (`sofia.c` around line 6483): any final response from 200 to 599 **except 408 and 503** counts as alive (so a 404 or 405 to OPTIONS is still "up"). The counter moves between 0 and `ping_max`; the gateway is up at or above `ping_min`. First pings are spread over time (`sofia_reg_uniform_distribution`, line 879).

### What GosSIP will do

Decision: REGISTER mode for trunks that need it (phase 3); OPTIONS every 30 s, three failures mark a trunk down.

- Refresh at the **granted** expiry (Contact `expires` or `Expires` header) minus a margin: `granted/2` if granted ≤ 60 s, else `granted − 30 s`. Never wait the full period.
- 423 Interval Too Brief: retry at once with the server's `Min-Expires`.
- 401/407: answer the challenge once per request. A second challenge, or 403, is an auth failure: set `sip_register_failures_total{reason="auth"}`, mark the trunk down, retry slowly (for example every 5 min) because credentials only change when the consumer re-pushes the trunk.
- 408, 5xx, 6xx, timeouts: exponential backoff with jitter (for example 5 s, doubling, cap 300 s). `Retry-After` overrides. The trunk is down while not registered.
- Spread the first REGISTERs and OPTIONS of all trunks over a few seconds after boot or a trunk push, so a restart does not burst.
- OPTIONS health: any final response except 408/503 (and no transport failure) counts as alive. 3 failures in a row mark the trunk down; one success marks it up. Health and registration state go into `GET /v1/health` and `sip_trunk_up`.
- Inbound calls on registered trunks are matched by the registration (Request-URI or a per-trunk token in our Contact user part, similar to Asterisk's `line`), as well as by source IP.

---

<a id="PA-9"></a>
## PA-9 Toll-fraud defences

### What they do

**Kamailio**, default `etc/kamailio.cfg` route `REQINIT` (around lines 674 to 715):

- **pike** (`src/modules/pike`) counts requests per source IP in a tree that also aggregates by prefix. Defaults (`pike.c`, line 56): 30 requests per 2 s window; a hot IP stays marked for 120 s.
- When pike trips, the IP goes into an **htable** `ipban` with auto-expiry of 300 s (line 546), and later packets are dropped without a reply.
- The comments say to exclude trusted peers such as PSTN gateways.
- Then size limits on the whole message and the Request-URI, a Max-Forwards check, and `sanity_check()`. The `sanity` module (`sanity_mod.h`, lines 34 to 59) checks SIP version, URI scheme, required headers, CSeq method and value, Content-Length, Expires, Proxy-Require, and digest credentials.
- **permissions** `allow_source_address()` (`address.c`, line 767) matches the source IP (and optionally port) against an address table in hash and subnet form. `reload_address_table()` (line 470) builds new tables, swaps the pointers under a lock and frees the old ones once unused: atomic reload.

**Asterisk.**

- Inbound requests are matched to endpoints by source IP through `identify` sections (`res/res_pjsip_endpoint_identifier_ip.c`, `ip_identify()`, line 382, with host or SRV lookups at load time).
- Unmatched requests go to an "artificial" endpoint that always challenges, so a scanner cannot tell valid users from invalid ones (`res/res_pjsip/pjsip_distributor.c`, around lines 760 to 845).
- Repeated unidentified requests from one IP raise a security event after `unidentified_request_count` within `unidentified_request_period`.
- `res/res_pjsip_acl.c` (`apply_acl()`, line 145) adds per-endpoint IP and Contact ACLs.

**FreeSWITCH.**

- `apply-inbound-acl` and `auth-calls` (`sofia.c`, around lines 5599 and 5759) are applied in `sofia_handle_sip_i_invite()`.
- A source rejected by the ACL either falls back to digest or is refused (around line 10750).
- The well-known lesson is that the "public" context must never route to PSTN gateways.

### What GosSIP will do

GosSIP is structurally safer than a PBX because it **never routes SIP to SIP**: an inbound INVITE can only become a WebSocket stream, and an outbound INVITE only comes from an authenticated control call. On top of that:

- **Source allowlist first.** Per-trunk IPs and CIDRs, built from the pushed trunk table; lookup in a map plus a short prefix list. Rebuild on every `PUT` and swap atomically (Kamailio pattern). Unknown sources are **silently dropped**: no response at all, which beats Asterisk's "always challenge". Count them in `sip_unknown_source_drops_total`, and log a sample with rate limiting.
- **Per-IP rate limit** (pike idea). Use a token bucket per source IP for allow-listed trunks, generous (for example 50 requests/s, burst 100), so a looping or compromised trunk cannot flood us. Over the limit: drop and count; short ban with automatic expiry (htable `ipban` idea). Unknown IPs cost only a map lookup and are never answered.
- **Sanity checks** before any work (Kamailio list): maximum message size, required headers, CSeq method equals the request method, Content-Length, Max-Forwards, and only methods we support (INVITE, ACK, BYE, CANCEL, OPTIONS, UPDATE, PRACK, INFO). Allow-listed peers get 405 for other methods. REGISTER and SUBSCRIBE from anyone are dropped: we are not a registrar.
- **Outbound guard rails.** Per-trunk destination-prefix allowlist (for example `+91`), applied after number formatting; per-trunk CPS token bucket; per-trunk, per-consumer and global channel ceilings. All checks run before an INVITE is built.
- **Inbound.** A DID must match the To/Request-URI and belong to the consumer that owns the trunk; otherwise 403/404, counted, with no callback.
- **Security events** (Asterisk idea). Log repeated auth failures and allowlist misses with rate limiting, and expose them as metrics so alerts can fire.

---

<a id="PA-10"></a>
## PA-10 No-RTP timeouts

### What they do

**Asterisk** has per-endpoint `rtp_timeout` and `rtp_timeout_hold` (`pjsip_configuration.c`, line 2328). `rtp_check_timeout()` (`res/res_pjsip_sdp_rtp.c`, line 124) runs on the session's serializer and compares now with the last received RTP time. It reschedules for the remaining time, and before the channel is up it checks at half the interval. On timeout it hangs up with cause 44 (`AST_CAUSE_REQUESTED_CHAN_UNAVAIL`, line 257). The hold timeout is used while the remote is on hold.

**FreeSWITCH** converts `media_timeout` (or the profile's `rtp-timeout-sec`) into a number of missed 20 ms reads (`switch_core_media.c`, around lines 2766 and 8986). `switch_rtp.c` hangs up with `MEDIA_TIMEOUT` (around line 7734). On remote hold it switches to `media_hold_timeout`, or to none (around lines 5316 and 6524).

**rtpengine** (`daemon/call.c`, `call_timer_iterator()`, from line 122) has `timeout` for active streams, `silent-timeout` for streams that are muted or not receiving, `offer-timeout` for calls where only one side was signalled, and `final-timeout` as an absolute cap on call length.

### What GosSIP will do

Decision: 30 s no-RTP timeout after answer, reported as `completed` / `media_timeout`.

- The clock starts at ACK (outbound: when we send it; inbound: when we receive it, or at 200 OK + 2 s if the ACK is slow). It is reset only by **valid, latched** RTP (audio, telephone-event or comfort noise PT 13); dropped foreign packets do not count, and RTCP does not count.
- While the trunk has us on hold (PA-3), use a separate, longer hold timeout (**open point**: for example 10 min, or none, bounded by `max_duration`).
- One timer per call (a deadline in the call's event loop), not a ticker per call.
- `max_duration` is our `final-timeout` (rtpengine's idea), always enforced.
- On timeout: BYE with `Reason: Q.850;cause=16;text="media timeout"` (or 41, to be decided in the ADR), `ended_by: "gossip"`.

---

<a id="PA-11"></a>
## PA-11 Media WebSocket: framing, backpressure, clear and marks

### What they do

**Asterisk `chan_websocket`** (`channels/chan_websocket.c`):

- Audio goes as **binary** WebSocket frames in the channel's native format. Control messages are text, either plain or JSON.
- A `MEDIA_START` event (around line 229) tells the app the format and `optimal_frame_size`.
- Playback from the app goes into a frame queue capped at 1000 frames (`QUEUE_LENGTH_MAX`, line 144) with flow control: at 900 frames it sends `MEDIA_XOFF`, below 800 `MEDIA_XON` (lines 145 to 146, `queue_frame_from_buffer()` around line 692, `dequeue_frame()` around line 474). Frames past the cap are dropped.
- `MARK_MEDIA` puts a marker *into the queue*; when playback reaches it, `MEDIA_MARK_PROCESSED` is sent back with the app's `correlation_id` (`handle_command()`, line 792, around line 877).
- `FLUSH_MEDIA` empties the queue, including any marks not reached yet (around line 901).
- Other commands are `REPORT_QUEUE_DRAINED`, `PAUSE_MEDIA`/`CONTINUE_MEDIA` and `START_/STOP_MEDIA_BUFFERING`. In bulk mode the app may send any amount of bytes, which are re-cut into whole frames and the remainder kept (`process_binary_message()`, around line 1044).
- Audio to the app is written straight to the socket (`webchan_write()`, line 1329).

**ARI external media** (`res/ari/resource_channels.c`, `ast_ari_channels_external_media()`, line 2580) lets an app attach a media leg as RTP over UDP, AudioSocket over TCP, or WebSocket. Either side may connect (`connection_type`), and the direction is chosen per call.

**mod_audio_stream**:

- Sends a JSON metadata text frame on connect, then **binary** linear PCM.
- `STREAM_BUFFER_SIZE` sets how many 20 ms frames to group before sending (`audio_streamer_glue.cpp`, around lines 759 and 836). When the buffer is full it is flushed as one message.
- Audio is not sent until the connection is ready (`m_readyForAudio`, line 58).
- Playback in the open-source version is a JSON `streamAudio` message with base64 audio that is written to a temporary file and played (around lines 357 to 460). It has no clear or mark; those are in the paid version.

### What GosSIP will do

Decision: JSON over WSS, A-law 8 kHz 20 ms frames, frames `start`, `media`, `dtmf`, `mark`, `clear`, `stop`; drop oldest when the socket backs up.

- **Framing.** One `media` frame carries exactly one 20 ms frame (160 bytes of A-law, base64) with a per-stream sequence number and timestamp. `start` is always first and carries call ids and the format, like `MEDIA_START`. `stop` is always last.
- **To consumer.** A bounded send queue per call (for example 50 frames, 1 s). The RTP path never blocks on the socket. When full, drop the **oldest** frames and count `sip_media_ws_dropped_frames_total`. `dtmf`, `mark` echoes and `stop` are never dropped; they go in a small separate priority lane.
- **From consumer.** Accept frames faster than real time (TTS arrives in bursts). Validate the size; re-cut odd sizes into 160-byte frames and keep the remainder (chan_websocket bulk mode). The play-out queue is bounded in *duration* (for example 60 s); past the cap, drop new audio, count it and send an error event. **Open point:** whether to add XOFF/XON-style `backpressure` events in a later contract version.
- **Marks** are put into the play-out queue in order. The pacer sends the `mark` echo when it reaches the mark, so "echoed after the audio before it was played" holds exactly (chan_websocket pattern).
- **Clear** empties the play-out queue. Unlike chan_websocket, GosSIP will **echo every pending mark at once** when it clears, so a consumer waiting on a mark is never left hanging. The next RTP packet carries the marker bit. This is a contract detail to state in the schema.
- Do not send audio before `start` is sent (mod_audio_stream's ready flag). Use WebSocket ping/pong for liveness. **Open point:** what to do if the consumer's socket drops mid-call (end the call, or play silence and reconnect within a short grace period).

---

<a id="PA-12"></a>
## PA-12 Handing inbound call control to an application

### What they do

**drachtio-server** has two modes.

- *Inbound*: apps keep a TCP connection to the server and are chosen per method.
- *Outbound* (HTTP routing): for each new INVITE the server makes an HTTP request to a configured URL (`drachtio.conf.xml`, `<request-handlers>`, line 85; `src/request-handler.cpp` with libcurl).
- The JSON answer has an `action` of `reject` (with `status`), `proxy`, `redirect` or `route` (to a tagged app connection). See `DrachtioController::httpCallRoutingComplete()` in `src/controller.cpp` (around line 2160).
- A malformed answer becomes a **500** reject.
- If no app is connected, the reply is **503** (`src/pending-request-controller.cpp`, around line 97). Pending requests are dropped after 64 s (`CLIENT_TIMEOUT`, line 34).
- **drachtio-srf** then gives the app full SIP control (`srf.invite()`, `createUAS`, `createB2BUA` in `lib/srf.js`).

**Asterisk ARI** sends the call into a Stasis app, which then drives it with REST calls (answer, external media, hang up).

### What GosSIP will do

Decision: an inbound offer to the owning consumer within a 4 s budget, and a JSON answer `{action:"stream"|"reject", ...}`. This is drachtio's HTTP-routing model at a higher level: the consumer never sees SIP.

- Send 100 Trying at once, then POST the signed offer. Like drachtio, treat a bad or unsigned answer, a non-2xx reply, or an unknown `action` as a failure that ends in the configured fallback (480 or the local clip), never in a default "stream".
- Only two actions exist; there is deliberately no `proxy`/`redirect`, which keeps "never route SIP to SIP" true by construction.
- The 4 s budget is far shorter than drachtio's 64 s, so a slow consumer cannot hold trunk channels. A CANCEL during the wait ends it at once (PA-14).

---

<a id="PA-13"></a>
## PA-13 Early media

### What they do

**FreeSWITCH**:

- `ignore_early_media` in `src/switch_ivr_originate.c` (around lines 152, 419 and 581) has several modes: off, on, ring-ready, consume.
- With it on, the originator does not connect media until 200 OK, while still parsing the SDP in 18x.
- `sip_ignore_183nosdp` (`sofia.c`, around line 7575) also ignores a 183 that has no SDP.
- A 180/183 that arrives after answer is treated as a re-INVITE-like media update (around line 7540).

**Asterisk** passes early media as "progress" and lets the dialplan decide.

### What GosSIP will do

Decision: no AMD, no early-media classification; drop early media, trust 200 OK.

- On 180 or 183 (with or without SDP): fire the `ringing` callback once and return 201 to the control call on the first 1xx. If a 183 has SDP, remember the remote media address for latching, but **do not** send or forward any RTP and do not open the WebSocket.
- On 200 OK, take the SDP from the 200 (it must repeat the answer, because we do not use 100rel, see PA-15). If it differs from the 183's SDP, the 200 wins.
- Forking: several early dialogs (different To tags) may exist. Accept the first 200. Any later 200 on another fork gets ACK and then BYE, and is counted.
- Early RTP that arrives before 200 OK is dropped, not latched (learning opens at answer, see PA-4).

---

<a id="PA-14"></a>
## PA-14 CANCEL and 487 races

### What they do

**FreeSWITCH** `mod_sofia.c`, hang-up path (around lines 535 to 570): if the call is answered, send BYE; if it is an unanswered outbound leg, send CANCEL and record 487/"CANCEL" as the outcome. If it is unanswered inbound, send the chosen final response. The hard cases (CANCEL before any provisional, 200 crossing CANCEL) are in sofia-sip's `nua`.

**Asterisk** `ast_sip_session_terminate()` (`res_pjsip_session.c`, line 3471) switches on the INVITE session state: no transaction yet means clean up locally; early means CANCEL; confirmed means BYE. If a re-INVITE is still running, it queues the BYE and arms a timeout. pjproject (not fetched) waits to send a CANCEL until a provisional has arrived, and when a 2xx crosses a CANCEL it ACKs and then BYEs.

### What GosSIP will do

One call state machine, one goroutine (or lock) per call, so every race resolves in a single order.

- **DELETE before any 1xx.** RFC 3261 section 9.1 forbids CANCEL before a provisional. Mark the call "cancel pending"; send CANCEL as soon as the first 1xx arrives. If no 1xx ever comes, the INVITE transaction times out (Timer B) and the call ends as `canceled`.
- **DELETE in early state.** Send CANCEL. Expect 200 to the CANCEL and 487 to the INVITE; report `canceled` (487 after our CANCEL, per section 4 of the brief).
- **200 OK crosses our CANCEL.** ACK the 200, send BYE at once, and report `canceled` with `answered: false` from the consumer's point of view (no WS was opened). Count it as `sip_cancel_race_total`.
- **481 to our CANCEL.** The INVITE already has its final response; wait for it.
- **Ring timeout** uses the same path as DELETE, but the outcome is `no_answer`.
- **Inbound CANCEL while waiting for the consumer's answer.** Reply 200 to the CANCEL and 487 to the INVITE, drop the consumer's late answer, and send `inbound-status`. If the consumer said `stream` and we already sent 200, the CANCEL gets 200 but the call goes on (the RFC rule). The call is then live and can be ended normally.
- **BYE before ACK** on an inbound call is legal: accept it and end the call.

---

<a id="PA-15"></a>
## PA-15 100rel and PRACK policy

### What they do

**Asterisk** `100rel` endpoint option (`pjsip_configuration.c`, `prack_handler()`, around line 177). The values are:

- `no`: never use reliable provisionals.
- `yes`: support them.
- `peer_supported`: send reliable provisionals only if the peer listed 100rel in `Supported` (`res_pjsip_session.c`, around line 3888).
- `required`: demand them.

Default is `yes`. **FreeSWITCH** has `enable-100rel` (`sofia.c`, around line 5707). It is off by default (the flag that disables it is set when a profile is created, around line 4682), and the sample `conf/sofia.conf.xml` (around line 161) warns against turning it on because of known stability problems. PRACK is only advertised in `Allow` when 100rel is on (around line 3356).

### What GosSIP will do

Decision: decline 100rel unless required.

- Outbound INVITE: do **not** list `100rel` in `Supported` and never send `Require: 100rel`. A trunk should then send only unreliable provisionals.
- If a trunk still sends a 18x with `Require: 100rel` and an `RSeq`, send the PRACK. Ignoring it would make the trunk retransmit and then fail the call. A body-less PRACK is cheap. SDP in a reliable 18x is the answer (RFC 3262 §5), not handled as in PA-13: SDP in the 200 of that dialog is then ignored (RFC 3261 §13.2.1).
- Inbound INVITE with `Require: 100rel`: we may skip provisionals that need reliability. Send 100 Trying (never reliable), then go straight to 200 OK when the consumer says `stream`, without sending 180. If we must signal ringing for a long wait, send one reliable 180 and handle the PRACK. `Supported: 100rel` alone in an inbound INVITE is ignored.
- Check that sipgo (or diago) can send PRACK, as part of the phase-0 spike.

---

## Summary of lessons

| Anchor | Topic | Main lesson from prior art | GosSIP choice |
|---|---|---|---|
| PA-1 | NAT and external address | Rewrite Via, Contact and SDP to the public address only towards public peers (Asterisk `process_nat`, FS `sofia_glue_check_nat`); reply to source port | Always write `external_ip` into Via/Contact/SDP; reply to source; never follow a private Contact |
| PA-2 | Session timers | Min-SE floor of 90 s; 422 retry is done by the stack; FS refreshes on its outbound legs | Ask `refresher=uas`; answer refreshes; BYE at expiry − min(32, SE/3); retry once on 422; open point on being forced to refresh |
| PA-3 | re-INVITE / UPDATE | 491 when a transaction is pending; random retry ranges; detect hold by sendonly/inactive/0.0.0.0; offerless re-INVITE puts our offer in 200 | Same SDP back, with mirrored direction; 488 for non-G.711 keeps the call; 491 for overlap |
| PA-4 | RTP latching | Learn with a probation of several sequential packets, prefer the SDP address, close after a window, re-learn on signalling (Asterisk strictrtp, rtpengine heuristic) | Strict symmetric latching: 5 s window, 4 sequential packets, then closed; foreign packets dropped and counted |
| PA-5 | RTP port allocation | Shuffle the free list with a strong RNG; reuse the least recently freed port (rtpengine) | Shuffled even/odd pairs from 10000–19999; release to the tail; refuse calls when empty |
| PA-6 | Jitter buffer | History-based adaptive sizing with a drop percentile and resync on big jumps (Asterisk); burst-aware discard (rtpengine) | 40–60 ms adaptive in whole frames, resync on jumps, A-law silence on underrun; strict 20 ms paced sender with our own timestamps |
| PA-7 | RFC 4733 DTMF | The event timestamp is the key; ignore repeated ends; timeout lost ends; handle duration wrap; send ends three times | One `dtmf` frame per (SSRC, timestamp) on the first end, or on a ~1 s timeout |
| PA-8 | Registration and health | Refresh before the granted expiry (Asterisk −10 s; FS −15 s or half); honour Retry-After; back off; OPTIONS alive on any final except 408/503 | Refresh at granted/2 or −30 s; exponential backoff with jitter; slow retry on auth failure; spread starts; 3 OPTIONS failures = down |
| PA-9 | Toll fraud | IP allowlists with atomic reload (Kamailio permissions); pike per-IP flood control plus timed ban; sanity checks; never route the public context to PSTN | Silent drop of unknown IPs; per-IP token bucket; sanity checks; no SIP-to-SIP; prefix allowlist; CPS and channel ceilings |
| PA-10 | No-RTP timeout | Separate active and hold timeouts; absolute call cap (rtpengine final-timeout) | 30 s from ACK on valid latched RTP only; separate hold timeout (open); `max_duration` always applies |
| PA-11 | Media WebSocket | In-band marks echoed when reached; flush; XON/XOFF watermarks; re-cut odd sizes; ready flag (chan_websocket, mod_audio_stream) | Drop-oldest towards consumer; duration-capped play-out queue; marks in-band; `clear` echoes pending marks |
| PA-12 | Call control handoff | HTTP routing with JSON `action`; bad answer gives 500, no app gives 503 (drachtio) | Signed offer, `stream`/`reject` only, 4 s budget, failure goes to fallback |
| PA-13 | Early media | `ignore_early_media`: parse 18x SDP but connect media only at 200 (FreeSWITCH) | Ringing callback on first 18x; no media or WS until 200; the 200's SDP wins; extra fork 200s get ACK+BYE |
| PA-14 | CANCEL / 487 races | Terminate by state: local clean-up, CANCEL, or BYE; the stack defers CANCEL until a 1xx and ACK+BYEs a crossing 200 | One serialised state machine; deferred CANCEL; ACK+BYE on a crossing 200; inbound CANCEL beats a late consumer answer |
| PA-15 | 100rel / PRACK | Configurable policy; `peer_supported` is a common middle ground (Asterisk) | Never offer 100rel; PRACK if a trunk forces it; inbound `Require: 100rel` means skip 180 and go to 200 |
