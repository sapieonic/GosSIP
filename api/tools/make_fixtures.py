#!/usr/bin/env python3
"""Writes api/fixtures/*.json golden fixtures and api/fixtures/index.json."""
import base64, copy, json, math, os, sys
from datetime import datetime, timedelta, timezone

OUT = sys.argv[1]
ALPH = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"


def ulid(seed: int) -> str:
    s = "01KBZ3"
    n = seed * 7919 + 104729
    for _ in range(20):
        s += ALPH[n % 32]
        n = n // 32 + seed * 31 + 17
    return s


def ts(base, ms):
    t = base + timedelta(milliseconds=ms)
    return t.strftime("%Y-%m-%dT%H:%M:%S.") + f"{t.microsecond // 1000:03d}Z"


T0 = datetime(2026, 12, 8, 10, 15, 0, tzinfo=timezone.utc)
CALL_OUT = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
CALL_IN = "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q"
TRUNK = "vobiz-mumbai-1"
TRUNK_IN = "airtel-pri-1"
TO, FROM = "+919812345678", "+918045671234"
DID = "+918047112233"
CALLER = "+919900112233"
SIPCID_OUT = "6f1c2b3a-9d8e-4f70-a1b2-c3d4e5f60718@203.0.113.10"
SIPCID_IN = "a84c1d2e-5b6f-4a70-8899-aabbccddeeff@198.51.100.20"

index = []
seq_counter = [0]


def write(name, obj, schema=None, openapi=None, kind="", http_status=None, direction=None, note=None):
    with open(os.path.join(OUT, name), "w", encoding="utf-8") as f:
        json.dump(obj, f, indent=2, ensure_ascii=False)
        f.write("\n")
    e = {"fixture": name, "kind": kind}
    if schema:
        e["schema"] = schema
    if openapi:
        e["openapi"] = openapi
    if http_status:
        e["http_status"] = http_status
    if direction:
        e["direction"] = direction
    if note:
        e["note"] = note
    index.append(e)


def env(event, seq, call_id, consumer, direction, at_ms, client_ref, eid):
    return {"event": event, "event_id": "evt_" + ulid(eid), "sequence": seq, "call_id": call_id,
            "consumer": consumer, "direction": direction, "occurred_at": ts(T0, at_ms), "client_ref": client_ref}


# ---------------- outbound callbacks ----------------
OUTB = dict(to=TO, **{"from": FROM}, trunk_id=TRUNK, sip_call_id=SIPCID_OUT)
ringing = env("ringing", 1, CALL_OUT, "agency", "outbound", 1420, "lead-48213", 1) | OUTB | {"sip_status": 180}
write("callback-ringing.json", ringing, "schemas/callback-ringing.json", kind="callback", direction="edge_to_consumer")
answer = env("answer", 2, CALL_OUT, "agency", "outbound", 9880, "lead-48213", 2) | OUTB | {
    "codec": "pcma", "answered_at": ts(T0, 9880), "ring_ms": 9880}
write("callback-answer.json", answer, "schemas/callback-answer.json", kind="callback", direction="edge_to_consumer")


def hangup(name, status, reason, sip_status, q850, ended_by, ring_at, answer_at, end_at, seq, eid, rec=False, note=None):
    answered = answer_at is not None
    talk = (end_at - answer_at) if answered else 0
    ring_ms = (answer_at if answered else end_at)
    h = env("hangup", seq, CALL_OUT, "agency", "outbound", end_at, "lead-48213", eid) | OUTB | {
        "status": status, "reason": reason, "sip_status": sip_status, "q850": q850, "ended_by": ended_by,
        "answered": answered, "duration_s": math.ceil(talk / 1000), "ring_ms": ring_ms, "talk_ms": talk,
        "timings": {"created_at": ts(T0, 0), "ringing_at": ts(T0, ring_at) if ring_at is not None else None,
                    "answered_at": ts(T0, answer_at) if answered else None, "ended_at": ts(T0, end_at)},
        "recording_pending": rec}
    write(name, h, "schemas/callback-hangup.json", kind="callback", direction="edge_to_consumer", note=note)
    return h


hangup("callback-hangup-completed.json", "completed", None, None, 16, "remote", 1420, 9880, 132345, 3, 3, rec=True,
       note="200 then far-end BYE with Q.850 16; recording requested")
hangup("callback-hangup-completed-local.json", "completed", None, None, None, "local", 1420, 9880, 70120, 3, 4,
       note="consumer DELETE after answer")
hangup("callback-hangup-busy.json", "busy", None, 486, 17, "remote", 1420, None, 6210, 2, 5, note="486 with Q.850 17")
hangup("callback-hangup-no-answer.json", "no_answer", None, 480, 19, "remote", 1420, None, 31000, 2, 6, note="480 with Q.850 19")
hangup("callback-hangup-no-answer-ring-timeout.json", "no_answer", "ring_timeout", 487, None, "system", 1420, None, 45180, 2, 7,
       note="our ring timeout: CANCEL, 487")
hangup("callback-hangup-canceled.json", "canceled", None, 487, None, "local", 1420, None, 12950, 2, 8,
       note="consumer DELETE before answer")
hangup("callback-hangup-canceled-declined.json", "canceled", "declined", 603, None, "remote", 1420, None, 8300, 2, 9,
       note="603 Decline")
hangup("callback-hangup-failed-invalid-number.json", "failed", "invalid_number", 404, 1, "remote", None, None, 820, 1, 10,
       note="100 Trying then 404 with Q.850 1")
hangup("callback-hangup-failed-carrier-congestion.json", "failed", "carrier_congestion", 503, 34, "remote", None, None, 1150, 1, 11,
       note="100 Trying then 503 with Q.850 34")
hangup("callback-hangup-failed-media-not-acceptable.json", "failed", "media_not_acceptable", 488, None, "remote", None, None, 640, 1, 12,
       note="100 Trying then 488: trunk offers no G.711")
hangup("callback-hangup-completed-media-timeout.json", "completed", "media_timeout", None, None, "system", 1420, 9880, 96500, 3, 13,
       note="no RTP for 30 s after answer; BYE with Reason Q.850 16 media_timeout")
hangup("callback-hangup-completed-max-duration.json", "completed", "max_duration", None, None, "system", 1420, 9880, 9880 + 3600000, 3, 14)
hangup("callback-hangup-completed-stream-lost.json", "completed", "stream_lost", None, None, "system", 1420, 9880, 40210, 3, 15)
hangup("callback-hangup-completed-stream-unavailable.json", "completed", "stream_unavailable", None, None, "system", 1420, 9880, 12900, 3, 16,
       note="WS could not be opened at answer; BYE at once")
hangup("callback-hangup-completed-system-shutdown.json", "completed", "system_shutdown", None, None, "system", 1420, 9880, 600000, 3, 17)
hangup("callback-hangup-completed-edge-restart.json", "completed", "edge_restart", None, None, "system", 1420, 9880, 754300, 3, 61, rec=True,
       note="the edge process died during the call; its next start sent BYE (Q.850 41 edge_restart) from the crash-recovery journal. ended_at is the restart time, so talk_ms and duration_s are approximate (ADR 0030)")

recording = env("recording", 4, CALL_OUT, "agency", "outbound", 140010, "lead-48213", 18) | {"recording": {
    "status": "uploaded", "bucket": "agency-call-recordings", "key": f"gossip/2026/12/08/{CALL_OUT}.wav",
    "region": "ap-south-1", "content_type": "audio/wav",
    "format": {"container": "wav", "encoding": "pcm_s16le", "sample_rate": 8000, "channels": 2, "channel_map": ["trunk", "consumer"]},
    "duration_ms": 122465, "size_bytes": 3918924,
    "sha256": "4f6c1d0b9a2e8f7c3b5a6d4e2f1c0b9a8e7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b",
    "started_at": ts(T0, 9880), "ended_at": ts(T0, 132345), "truncated": False}}
write("callback-recording.json", recording, "schemas/callback-recording.json", kind="callback", direction="edge_to_consumer")
# The same call, but the spool disk filled up 48.26 s into the recording: the object holds only
# the audio written until then (duration_ms, size_bytes), ended_at is still the end of the call.
recording_truncated = env("recording", 4, CALL_OUT, "agency", "outbound", 140010, "lead-48213", 26) | {"recording": {
    "status": "uploaded", "bucket": "agency-call-recordings", "key": f"gossip/2026/12/08/{CALL_OUT}.wav",
    "region": "ap-south-1", "content_type": "audio/wav",
    "format": {"container": "wav", "encoding": "pcm_s16le", "sample_rate": 8000, "channels": 2, "channel_map": ["trunk", "consumer"]},
    "duration_ms": 48260, "size_bytes": 44 + 48260 * 32,
    "sha256": "9b1d3f5a7c9e0b2d4f6a8c0e1b3d5f7a9c1e3b5d7f9a0c2e4b6d8f0a2c4e6b8d",
    "started_at": ts(T0, 9880), "ended_at": ts(T0, 132345), "truncated": True}}
write("callback-recording-truncated.json", recording_truncated, "schemas/callback-recording.json", kind="callback",
      direction="edge_to_consumer", note="spool write failed (disk full) 48.26 s in: only the audio written until then was uploaded")
# The same recording given up: the bucket refused every upload for the maximum spool age (168 h).
recording_failed = env("recording", 4, CALL_OUT, "agency", "outbound", 132345 + 168 * 3600000 + 2150, "lead-48213", 30) | {"recording": {
    "status": "failed", "failure_reason": "upload_gave_up",
    "bucket": "agency-call-recordings", "key": f"gossip/2026/12/08/{CALL_OUT}.wav",
    "region": "ap-south-1", "content_type": "audio/wav",
    "format": {"container": "wav", "encoding": "pcm_s16le", "sample_rate": 8000, "channels": 2, "channel_map": ["trunk", "consumer"]},
    "started_at": ts(T0, 9880)}}
write("callback-recording-failed.json", recording_failed, "schemas/callback-recording.json", kind="callback",
      direction="edge_to_consumer", note="upload retried for GOSSIP_RECORDING_MAX_SPOOL_AGE (168 h), then given up")

# ---------------- inbound ----------------
INB = {"did": DID, "to": DID, "from": CALLER, "trunk_id": TRUNK_IN, "sip_call_id": SIPCID_IN}
offer = env("inbound-offer", 1, CALL_IN, "voice-core", "inbound", 15, None, 20) | INB | {"offer_deadline_at": ts(T0, 4000)}
write("callback-inbound-offer.json", offer, "schemas/callback-inbound-offer.json", kind="callback", direction="edge_to_consumer")
write("inbound-offer-response-stream.json", {
    "action": "stream", "stream_url": "wss://voice.internal.example/media/gossip?session=s-77c1",
    "stream_params": {"agent_id": "support-hi-v3", "language": "hi-IN"}, "max_duration_s": 1800, "record": True,
    "client_ref": "conv-99102",
    "callback_urls": {"default": "https://voice.internal.example/hooks/gossip"}},
    "schemas/inbound-offer-response.json", kind="inbound_offer_response", direction="consumer_to_edge")
write("inbound-offer-response-reject.json", {"action": "reject", "sip_status": 486, "client_ref": "conv-99103"},
      "schemas/inbound-offer-response.json", kind="inbound_offer_response", direction="consumer_to_edge")


def inbound_status(name, status, reason, sip_status, q850, ended_by, answer_at, end_at, seq, eid, offer_obj, rec=False, note=None):
    answered = answer_at is not None
    talk = (end_at - answer_at) if answered else 0
    o = env("inbound-status", seq, CALL_IN, "voice-core", "inbound", end_at, "conv-99102" if answered else None, eid) | INB | {
        "status": status, "reason": reason, "sip_status": sip_status, "q850": q850, "ended_by": ended_by,
        "answered": answered, "duration_s": math.ceil(talk / 1000), "ring_ms": answer_at if answered else end_at,
        "talk_ms": talk,
        "timings": {"created_at": ts(T0, 0), "ringing_at": ts(T0, 420) if answered else None,
                    "answered_at": ts(T0, answer_at) if answered else None, "ended_at": ts(T0, end_at)},
        "offer": offer_obj, "recording_pending": rec}
    write(name, o, "schemas/callback-inbound-status.json", kind="callback", direction="edge_to_consumer", note=note)


inbound_status("callback-inbound-status-completed.json", "completed", None, None, 16, "remote", 520, 185520, 2, 21,
               {"action": "stream", "http_status": 200, "response_ms": 310}, rec=True)
inbound_status("callback-inbound-status-rejected.json", "canceled", "declined", 486, None, "local", None, 290, 2, 22,
               {"action": "reject", "http_status": 200, "response_ms": 240})
inbound_status("callback-inbound-status-offer-timeout.json", "no_answer", "offer_timeout", 480, None, "system", None, 4010, 2, 23,
               {"action": None, "http_status": None, "response_ms": None})
inbound_status("callback-inbound-status-fallback-played.json", "completed", "fallback_played", None, None, "system", 4030, 12530, 2, 24,
               {"action": None, "http_status": 503, "response_ms": 180}, note="consumer answered 503; fallback clip played")
inbound_status("callback-inbound-status-caller-canceled.json", "canceled", None, 487, 16, "remote", None, 1900, 2, 25,
               {"action": None, "http_status": None, "response_ms": None}, note="caller hung up while the offer was pending")

# ---------------- media frames ----------------
silence = base64.b64encode(bytes([0xD5]) * 160).decode()
tone = base64.b64encode(bytes((0x55 ^ (i * 37 % 256)) & 0xFF for i in range(160))).decode()
write("ws-start.json", {
    "event": "start", "sequence": 1, "timestamp": 0, "stream_id": "str_" + ulid(30), "call_id": CALL_OUT,
    "consumer": "agency", "direction": "outbound", "from": FROM, "to": TO, "did": None, "trunk_id": TRUNK,
    "client_ref": "lead-48213", "codec": "pcma",
    "media_format": {"encoding": "audio/x-alaw", "sample_rate": 8000, "channels": 1, "frame_ms": 20},
    "stream_params": {"campaign": "diwali-2026", "agent_queue": "sales-hi"}, "record": True},
    "schemas/ws-start.json", kind="ws_frame", direction="edge_to_consumer")
write("ws-start-inbound.json", {
    "event": "start", "sequence": 1, "timestamp": 0, "stream_id": "str_" + ulid(31), "call_id": CALL_IN,
    "consumer": "voice-core", "direction": "inbound", "from": CALLER, "to": DID, "did": DID, "trunk_id": TRUNK_IN,
    "client_ref": "conv-99102", "codec": "pcmu",
    "media_format": {"encoding": "audio/x-alaw", "sample_rate": 8000, "channels": 1, "frame_ms": 20},
    "stream_params": {"agent_id": "support-hi-v3", "language": "hi-IN"}, "record": True},
    "schemas/ws-start.json", kind="ws_frame", direction="edge_to_consumer")
write("ws-start-resumed.json", {
    "event": "start", "sequence": 1, "timestamp": 48260, "stream_id": "str_" + ulid(32), "call_id": CALL_OUT,
    "consumer": "agency", "direction": "outbound", "from": FROM, "to": TO, "did": None, "trunk_id": TRUNK,
    "client_ref": "lead-48213", "codec": "pcma",
    "media_format": {"encoding": "audio/x-alaw", "sample_rate": 8000, "channels": 1, "frame_ms": 20},
    "stream_params": {"campaign": "diwali-2026", "agent_queue": "sales-hi"}, "record": True,
    "resumed": True, "previous_stream_id": "str_" + ulid(30)},
    "schemas/ws-start.json", kind="ws_frame", direction="edge_to_consumer",
    note="start on a socket the edge reopened after the previous one dropped mid-call (ADR 0027)")
write("ws-media-from-edge.json", {"event": "media", "sequence": 2, "timestamp": 0, "payload": tone},
      "schemas/ws-media.json#/$defs/from_edge", kind="ws_frame", direction="edge_to_consumer")
write("ws-media-from-consumer.json", {"event": "media", "payload": base64.b64encode(bytes([0xD5]) * 480).decode()},
      "schemas/ws-media.json#/$defs/from_consumer", kind="ws_frame", direction="consumer_to_edge",
      note="three 20 ms frames of A-law silence in one message")
write("ws-dtmf.json", {"event": "dtmf", "sequence": 412, "timestamp": 8200, "digit": "5", "duration_ms": 160},
      "schemas/ws-dtmf.json", kind="ws_frame", direction="edge_to_consumer")
write("ws-mark-from-consumer.json", {"event": "mark", "name": "utterance-17"},
      "schemas/ws-mark.json#/$defs/from_consumer", kind="ws_frame", direction="consumer_to_edge")
write("ws-mark-from-edge.json", {"event": "mark", "sequence": 530, "timestamp": 10560, "name": "utterance-17", "cleared": False},
      "schemas/ws-mark.json#/$defs/from_edge", kind="ws_frame", direction="edge_to_consumer")
write("ws-mark-from-edge-cleared.json", {"event": "mark", "sequence": 531, "timestamp": 10580, "name": "utterance-18", "cleared": True},
      "schemas/ws-mark.json#/$defs/from_edge", kind="ws_frame", direction="edge_to_consumer")
write("ws-clear.json", {"event": "clear"}, "schemas/ws-clear.json", kind="ws_frame", direction="consumer_to_edge")
write("ws-stop.json", {"event": "stop", "sequence": 3011, "timestamp": 60200, "reason": "remote_hangup"},
      "schemas/ws-stop.json", kind="ws_frame", direction="edge_to_consumer")
write("ws-stop-session-expired.json", {"event": "stop", "sequence": 2410, "timestamp": 48200, "reason": "session_expired"},
      "schemas/ws-stop.json", kind="ws_frame", direction="edge_to_consumer",
      note="the call's own ending, as in the hangup callback; system_shutdown is only the drain deadline")

# ---------------- control API ----------------
req = {"to": TO, "from": FROM, "trunk_id": TRUNK,
       "stream_url": "wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123",
       "stream_params": {"campaign": "diwali-2026", "agent_queue": "sales-hi"},
       "callback_urls": {"default": "https://agency.internal.example/api/v1/gossip/events"},
       "ring_timeout_s": 45, "max_duration_s": 3600, "record": True, "client_ref": "lead-48213"}
write("call-create-request.json", req, openapi="#/components/schemas/CallCreateRequest", kind="request",
      note="POST /v1/calls with header Idempotency-Key: dial-lead-48213-attempt-1")
call = {"id": CALL_OUT, "consumer": "agency", "direction": "outbound", "state": "dialing", "to": TO, "from": FROM,
        "did": None, "trunk_id": TRUNK, "sip_call_id": SIPCID_OUT, "codec": None, "sip_status": None, "q850": None,
        "status": None, "reason": None, "ended_by": None, "answered": False, "client_ref": "lead-48213", "record": True,
        "recording": {"call_id": CALL_OUT, "status": "requested", "requested_at": ts(T0, 0), "started_at": None,
                      "ended_at": None, "duration_ms": None, "bucket": None, "key": None},
        "timings": {"created_at": ts(T0, 0), "ringing_at": None, "answered_at": None, "ended_at": None},
        "ring_ms": None, "talk_ms": None, "duration_s": None}
write("call-create-response.json", call, openapi="#/components/schemas/Call", kind="response", http_status=201,
      note="201 after 100 Trying")
ended = copy.deepcopy(call)
ended.update({"state": "ended", "codec": "pcma", "q850": 16, "status": "completed", "reason": None, "ended_by": "remote",
              "answered": True, "ring_ms": 9880, "talk_ms": 122465, "duration_s": 123})
ended["timings"] = {"created_at": ts(T0, 0), "ringing_at": ts(T0, 1420), "answered_at": ts(T0, 9880), "ended_at": ts(T0, 132345)}
ended["recording"] = {"call_id": CALL_OUT, "status": "uploaded", "requested_at": ts(T0, 0), "started_at": ts(T0, 9880),
                      "ended_at": ts(T0, 132345), "duration_ms": 122465, "bucket": "agency-call-recordings",
                      "key": f"gossip/2026/12/08/{CALL_OUT}.wav"}
write("call-get-response-ended.json", ended, openapi="#/components/schemas/Call", kind="response", http_status=200)
write("call-recording-start-response.json", {"call_id": CALL_OUT, "status": "recording", "requested_at": ts(T0, 30000),
      "started_at": ts(T0, 30000), "ended_at": None, "duration_ms": None, "bucket": None, "key": None},
      openapi="#/components/schemas/CallRecording", kind="response", http_status=202)
write("call-handoff-request.json", {"target_consumer": "voice-core",
      "stream_url": "wss://voice.internal.example/media/gossip?session=s-handoff-1",
      "stream_params": {"agent_id": "collections-bot"}, "client_ref": "handoff-17"},
      openapi="#/components/schemas/HandoffRequest", kind="request", note="answered with 501 not_implemented in phases 1-3")

trunk_req = {"host": "sip.trunk-provider.example", "port": 5060, "transport": "udp",
             "auth": {"mode": "digest", "username": "agency_7731", "password": "s3cret-for-tests-only", "realm": "sip.trunk-provider.example"},
             "register": {"enabled": True, "expires_s": 3600, "contact_user": "918045671234"},
             "number_format": "e164_digits", "country_code": "91", "caller_id_header": "p_asserted_identity",
             "allowed_prefixes": ["+91"], "allowed_caller_ids": ["+918045"],
             "inbound_source_cidrs": ["203.0.113.10/32", "203.0.113.11/32"],
             "max_channels": 60, "cps": 5, "codecs": ["pcma", "pcmu"], "options": {"enabled": True, "interval_s": 30}}
write("trunk-put-request.json", trunk_req, openapi="#/components/schemas/TrunkPutRequest", kind="request",
      note="PUT /v1/trunks/vobiz-mumbai-1")
trunk = {"id": TRUNK, "consumer": "agency", "host": "sip.trunk-provider.example", "port": 5060, "transport": "udp",
         "resolved_addresses": ["203.0.113.10"],
         "auth": {"mode": "digest", "username": "agency_7731", "realm": "sip.trunk-provider.example", "password_set": True},
         "register": {"enabled": True, "expires_s": 3600, "contact_user": "918045671234"},
         "number_format": "e164_digits", "country_code": "91", "caller_id_header": "p_asserted_identity",
         "allowed_prefixes": ["+91"], "allowed_caller_ids": ["+918045"],
         "inbound_source_cidrs": ["203.0.113.10/32", "203.0.113.11/32"],
         "max_channels": 60, "cps": 5, "codecs": ["pcma", "pcmu"], "options": {"enabled": True, "interval_s": 30},
         "state": "unknown",
         "options_status": {"last_checked_at": None, "last_result": None, "last_sip_status": None, "consecutive_failures": 0, "rtt_ms": None},
         "registration": {"state": "registering", "expires_at": None, "last_sip_status": None, "last_error": None},
         "active_channels": 0, "created_at": ts(T0, -60000), "updated_at": ts(T0, -60000)}
write("trunk-put-response.json", trunk, openapi="#/components/schemas/Trunk", kind="response", http_status=201)
trunk_up = copy.deepcopy(trunk)
trunk_up.update({"state": "up", "active_channels": 12,
                 "options_status": {"last_checked_at": ts(T0, -5000), "last_result": "ok", "last_sip_status": 200, "consecutive_failures": 0, "rtt_ms": 23},
                 "registration": {"state": "registered", "expires_at": ts(T0, 3540000), "last_sip_status": 200, "last_error": None}})
write("trunk-list-response.json", {"items": [trunk_up], "next_cursor": None}, openapi="#/components/schemas/TrunkList",
      kind="response", http_status=200)
write("trunk-check-response.json", {"trunk_id": TRUNK, "kind": "register", "result": "ok", "sip_status": 200, "rtt_ms": 41,
      "checked_at": ts(T0, 1000), "trunk_state": "up"},
      openapi="#/components/schemas/TrunkCheckResult", kind="response", http_status=200)

write("did-put-request.json", {"trunk_id": TRUNK_IN, "offer_url": "https://voice.internal.example/inbound/offer",
      "fallback_clip_id": "busy-hi-en"}, openapi="#/components/schemas/DidPutRequest", kind="request",
      note="PUT /v1/dids/+918047112233")
did = {"number": DID, "consumer": "voice-core", "trunk_id": TRUNK_IN, "offer_url": "https://voice.internal.example/inbound/offer",
       "fallback_clip_id": "busy-hi-en", "created_at": ts(T0, -50000), "updated_at": ts(T0, -50000)}
write("did-put-response.json", did, openapi="#/components/schemas/Did", kind="response", http_status=201)
write("did-list-response.json", {"items": [did], "next_cursor": "eyJhZnRlciI6Iis5MTgwNDcxMTIyMzMifQ"},
      openapi="#/components/schemas/DidList", kind="response", http_status=200)

BOOT = "boot_" + ulid(40)
write("health-response-public.json", {"status": "ok", "version": "0.1.0", "boot_id": BOOT, "started_at": ts(T0, -3600000),
      "draining": False, "drain": None}, openapi="#/components/schemas/Health", kind="response", http_status=200,
      note="no token")
write("health-response-consumer.json", {"status": "ok", "version": "0.1.0", "boot_id": BOOT, "started_at": ts(T0, -3600000),
      "draining": False, "drain": None, "consumer": "agency", "trunks": [
          {"consumer": "agency", "id": TRUNK, "state": "up", "registration_state": "registered",
           "last_checked_at": ts(T0, -5000), "active_channels": 12},
          {"consumer": "agency", "id": "plivo-backup", "state": "down", "registration_state": "disabled",
           "last_checked_at": ts(T0, -12000), "active_channels": 0}]},
      openapi="#/components/schemas/Health", kind="response", http_status=200, note="agency token: names agency, and only its trunks")
drain = {"draining": True, "started_at": ts(T0, 0), "deadline_at": ts(T0, 600000), "active_calls": 37}
# The callback the same process sent when it started: consumer-level, so no per-call envelope.
write("callback-edge-started.json", {"event": "edge-started", "event_id": "evt_" + ulid(62), "consumer": "voice-core",
                                     "occurred_at": ts(T0, -3600000 + 1240), "boot_id": BOOT},
      "schemas/callback-edge-started.json", kind="callback", direction="edge_to_consumer",
      note="one per consumer per edge process start; boot_id is the one in health-response-*.json")
write("health-response-draining.json", {"status": "draining", "version": "0.1.0", "boot_id": BOOT, "started_at": ts(T0, -3600000),
      "draining": True, "drain": drain}, openapi="#/components/schemas/Health", kind="response", http_status=200)
write("admin-drain-request.json", {"deadline_s": 600}, openapi="#/components/schemas/DrainRequest", kind="request")
write("admin-drain-response.json", drain, openapi="#/components/schemas/DrainStatus", kind="response", http_status=202)

# ---------------- errors ----------------
def err(code, http, message, sip=None, retry=None, details=None, suffix=""):
    write(f"error-{code}{suffix}.json", {"error": {"code": code, "message": message, "sip_status": sip, "retry_after_s": retry,
          "details": details or {}}}, "schemas/error.json", kind="error", http_status=http)

err("invalid_request", 400, "ring_timeout_s must be between 5 and 180", details={"field": "ring_timeout_s", "problem": "maximum"})
err("unauthorized", 401, "missing or invalid bearer token")
err("destination_not_allowed", 403, "destination is not allowed on this trunk", details={"number": "+447700900123", "allowed_prefixes": ["+91"]})
err("not_found", 404, "call not found", details={"resource": "call", "id": "call_01KBZ3XXQ6W2M5N7P9R1T3X5Y7"})
err("conflict", 409, "recording is not uploaded yet", retry=10, details={"recording_status": "uploading"})
err("idempotency_conflict", 409, "Idempotency-Key was used with a different body", details={"reason": "body_mismatch"})
err("did_owned_by_other_consumer", 409, "this number belongs to another consumer", details={"number": DID})
err("invalid_trunk_host", 422, "trunk host resolves to a private address",
    details={"host": "pbx.corp.example", "problem": "private_address"})
err("url_not_allowed", 422, "stream_url is outside the allowed URL prefixes",
    details={"field": "stream_url", "url": "wss://evil.example/stream"})
err("quota_exceeded", 429, "consumer channel limit reached", retry=1, details={"limit": "consumer_channels"})
err("rate_limited", 429, "trunk answered 503 with Retry-After before any 1xx", sip=503, retry=30,
    details={"call_id": "call_01KBZ3Y0A1B2C3D4E5F6G7H8J9", "q850": None, "call_status": "failed", "call_reason": "carrier_congestion"})
# Variants of a code whose details have a shape of their own: error-<code>-<variant>.json.
err("invalid_request", 400, "to cannot be written in this trunk's number_format without changing the number",
    details={"field": "to", "problem": "number_not_dialable_on_trunk"}, suffix="-number_not_dialable_on_trunk")
err("idempotency_conflict", 409, "X-Gossip-Expected-Boot-Id is not the boot id of this process",
    details={"reason": "boot_id_mismatch"}, suffix="-boot_id_mismatch")
err("destination_not_allowed", 403, "this number is outside the ranges the operator assigned to this consumer",
    details={"number": "+912240001234", "allowed_prefixes": ["+918047"], "reason": "did_outside_consumer_prefixes"},
    suffix="-did_outside_consumer_prefixes")
err("rate_limited", 429, "too many failed authentications from this address", retry=3,
    details={"reason": "auth_failures"}, suffix="-auth_failures")
err("internal_error", 500, "internal error")
err("internal_error", 500, "internal error", suffix="-invite_maybe_sent",
    details={"reason": "invite_maybe_sent", "call_id": "call_01KBZ3Y0A1B2C3D4E5F6G7H8J9"})
err("internal_error", 500, "internal error", suffix="-invite_not_sent",
    details={"reason": "invite_not_sent"})
err("not_implemented", 501, "handoff is reserved and not implemented yet")
err("auth_rejected", 502, "trunk rejected our digest credentials", sip=407,
    details={"call_id": "call_01KBZ3Y1A1B2C3D4E5F6G7H8J9", "q850": None, "call_status": "failed", "call_reason": "auth_rejected"})
err("refused", 502, "trunk refused the call before any 1xx", sip=486,
    details={"call_id": "call_01KBZ3Y2A1B2C3D4E5F6G7H8J9", "q850": 17, "call_status": "busy", "call_reason": None})
err("trunk_down", 503, "trunk is down after 3 failed OPTIONS probes", retry=30, details={"trunk_id": TRUNK})
err("capacity_exceeded", 503, "trunk channel ceiling reached", retry=1, details={"limit": "trunk_channels"})
err("draining", 503, "edge is draining and refuses new calls", retry=540)
err("not_sent", 504, "no SIP response within 4 s; the attempt was abandoned",
    details={"call_id": "call_01KBZ3Y3A1B2C3D4E5F6G7H8J9", "q850": None, "call_status": "failed", "call_reason": "not_sent"})

index.append({"fixture": "signing-vectors.json", "kind": "signing_vectors", "note": "see api/signing.md; no schema"})
index.append({"fixture": "failure-mapping.json", "kind": "failure_mapping", "note": "see api/failure-mapping.md; no schema"})
with open(os.path.join(OUT, "index.json"), "w") as f:
    json.dump({"version": "v1",
               "about": "Maps every golden fixture to what it must validate against. schema: path relative to api/ (JSON Schema 2020-12, optionally with a #/$defs/ fragment). openapi: JSON pointer into api/openapi.yaml. http_status: the status the fixture is sent with. direction: who sends it.",
               "fixtures": sorted(index, key=lambda e: e["fixture"])}, f, indent=2)
    f.write("\n")
print(len(index), "index entries")
