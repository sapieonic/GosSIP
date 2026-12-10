#!/usr/bin/env python3
"""Builds api/fixtures/failure-mapping.json and checks every row against a reference classifier."""
import json, sys

Q850 = {  # informative causes; anything else (16, 31, 127, unknown) falls back to the SIP code
    17: ("busy", None),
    18: ("no_answer", None), 19: ("no_answer", None), 20: ("no_answer", None),
    21: ("canceled", "declined"),
    1: ("failed", "invalid_number"), 2: ("failed", "invalid_number"), 3: ("failed", "invalid_number"),
    22: ("failed", "invalid_number"), 28: ("failed", "invalid_number"),
    34: ("failed", "carrier_congestion"), 38: ("failed", "carrier_congestion"), 41: ("failed", "carrier_congestion"),
    42: ("failed", "carrier_congestion"), 44: ("failed", "carrier_congestion"), 47: ("failed", "carrier_congestion"),
    58: ("failed", "media_not_acceptable"), 65: ("failed", "media_not_acceptable"), 88: ("failed", "media_not_acceptable"),
}
SIP = {
    486: ("busy", None), 600: ("busy", None),
    480: ("no_answer", None), 408: ("no_answer", None),
    487: ("canceled", None),
    603: ("canceled", "declined"),
    404: ("failed", "invalid_number"), 410: ("failed", "invalid_number"), 484: ("failed", "invalid_number"),
    485: ("failed", "invalid_number"), 604: ("failed", "invalid_number"),
    488: ("failed", "media_not_acceptable"), 415: ("failed", "media_not_acceptable"), 606: ("failed", "media_not_acceptable"),
    429: ("failed", "rate_limited"),
}


def classify_final(sip, q850):
    """Final non-2xx response to our INVITE that the edge did not provoke (no CANCEL from us)."""
    if sip in (401, 407):
        return ("failed", "auth_rejected")
    if q850 in Q850:
        return Q850[q850]
    if sip in SIP:
        return SIP[sip]
    if 500 <= sip <= 599:
        return ("failed", "carrier_congestion")
    return ("failed", "refused")  # 3xx, other 4xx, other 6xx


def pre_1xx_error(sip, q850, retry_after):
    if sip is None:
        return ("not_sent", 504)
    if sip in (401, 407):
        return ("auth_rejected", 502)
    if sip == 429 or (sip == 503 and retry_after is not None):
        return ("rate_limited", 429)
    return ("refused", 502)


rows = []
def outcome(id_, context, direction, sip, q850, status, reason, ended_by, answered, note=""):
    rows.append(dict(id=id_, context=context, direction=direction, sip_status=sip, q850=q850,
                     expect_status=status, expect_reason=reason, expect_ended_by=ended_by,
                     expect_answered=answered, note=note))

# Final responses after a 1xx, edge did not CANCEL.
fr = [
    (486, None), (600, None), (486, 17), (480, 17), (503, 17),
    (480, None), (408, None), (480, 18), (480, 19), (404, 20), (500, 31),
    (603, None), (403, 21), (486, 21),
    (404, None), (410, None), (484, None), (485, None), (604, None), (500, 1), (480, 28), (404, 3), (404, 22), (404, 16),
    (500, None), (502, None), (503, None), (504, None), (580, None), (480, 34), (503, 38), (500, 41), (486, 42), (503, 47), (503, 16),
    (488, None), (415, None), (606, None), (503, 58), (500, 65), (500, 88),
    (487, None), (487, 16),
    (401, None), (407, None), (407, 21),
    (429, None),
    (302, None), (400, None), (403, None), (405, None), (420, None), (482, None), (491, None), (499, None),
    (607, None), (608, None), (699, None), (480, 127), (403, 99),
]
for sip, q in fr:
    st, rs = classify_final(sip, q)
    outcome(f"final_{sip}" + (f"_q{q}" if q is not None else ""), "final_response", "outbound", sip, q, st, rs, "remote", False)

# Edge- or consumer-initiated endings (rule 1: these win over any SIP code or Q.850).
outcome("consumer_cancel", "consumer_delete_before_answer", "outbound", 487, None, "canceled", None, "local", False)
outcome("consumer_cancel_q850", "consumer_delete_before_answer", "outbound", 487, 16, "canceled", None, "local", False,
        "q850 is what the trunk put on its 487, reported as received")
outcome("consumer_cancel_crossed_200", "consumer_delete_crossed_200", "outbound", None, None, "canceled", None, "local", False,
        "200 OK crossed our CANCEL: ACK then BYE, no media socket opened")
outcome("ring_timeout", "ring_timeout", "outbound", 487, None, "no_answer", "ring_timeout", "system", False)
outcome("ring_timeout_no_487", "ring_timeout_no_final", "outbound", None, None, "no_answer", "ring_timeout", "system", False,
        "CANCEL sent, no 487 within 32 s (Timer B / 64*T1)")
outcome("ring_timeout_crossed_200", "ring_timeout_crossed_200", "outbound", None, None, "no_answer", "ring_timeout", "system", False)
outcome("remote_bye", "remote_bye", "outbound", None, None, "completed", None, "remote", True)
outcome("remote_bye_q16", "remote_bye", "outbound", None, 16, "completed", None, "remote", True)
outcome("remote_bye_q17", "remote_bye", "outbound", None, 17, "completed", None, "remote", True,
        "after answer any Q.850 on BYE still means completed; q850 is reported")
outcome("consumer_bye", "consumer_delete_after_answer", "outbound", None, None, "completed", None, "local", True)
outcome("max_duration", "max_duration", "outbound", None, None, "completed", "max_duration", "system", True)
outcome("media_timeout", "media_timeout", "outbound", None, None, "completed", "media_timeout", "system", True)
outcome("session_expired", "session_expired", "outbound", None, None, "completed", "session_expired", "system", True)
outcome("stream_lost", "stream_lost", "outbound", None, None, "completed", "stream_lost", "system", True,
        "the socket dropped mid-call and the edge could not reconnect within GOSSIP_STREAM_RECONNECT_WINDOW (ADR 0027)")
outcome("stream_unavailable", "stream_unavailable", "outbound", None, None, "completed", "stream_unavailable", "system", True)
outcome("drain_answered", "drain_deadline_answered", "outbound", None, None, "completed", "system_shutdown", "system", True)
outcome("drain_unanswered", "drain_deadline_unanswered", "outbound", 487, None, "canceled", "system_shutdown", "system", False)
outcome("edge_restart", "edge_restart", "outbound", None, None, "completed", "edge_restart", "system", True,
        "the edge process died with the call answered; its next start sent BYE (Q.850 41) from the crash-recovery journal; ended_at is the restart time (ADR 0030)")
outcome("transport_before_answer", "transport_error_before_answer", "outbound", None, None, "failed", "transport_error", "system", False)
outcome("transport_after_answer", "transport_error_after_answer", "outbound", None, None, "completed", "transport_error", "system", True)
outcome("internal_error_before_answer", "internal_error_before_answer", "outbound", None, None, "failed", "internal_error", "system", False)
outcome("internal_error_after_answer", "internal_error_after_answer", "outbound", None, None, "completed", "internal_error", "system", True)
outcome("answer_unusable", "answer_unusable", "outbound", None, None, "failed", "media_not_acceptable", "system", False,
        "the trunk's 200 OK carried no usable SDP answer: the edge ACKs then BYEs it (Q.850 88); no 488 exists, sip_status null")

# Inbound.
outcome("in_remote_bye", "remote_bye", "inbound", None, None, "completed", None, "remote", True)
outcome("in_consumer_bye", "consumer_delete_after_answer", "inbound", None, None, "completed", None, "local", True)
for s in (603, 486, 403, 404, 480, 503):
    outcome(f"in_reject_{s}", "inbound_consumer_reject", "inbound", s, None, "canceled", "declined", "local", False,
            "sip_status is the final response the edge sent")
outcome("in_offer_timeout", "inbound_offer_timeout", "inbound", 480, None, "no_answer", "offer_timeout", "system", False)
outcome("in_offer_invalid", "inbound_offer_invalid_answer", "inbound", 480, None, "no_answer", "offer_timeout", "system", False,
        "non-200 status, invalid JSON or schema failure counts as no answer")
outcome("in_offer_timeout_fallback", "inbound_offer_timeout_fallback", "inbound", None, None, "completed", "fallback_played", "system", True)
outcome("in_fallback_caller_bye", "inbound_fallback_remote_bye", "inbound", None, None, "completed", "fallback_played", "remote", True)
outcome("in_caller_cancel", "inbound_caller_cancel", "inbound", 487, None, "canceled", None, "remote", False,
        "caller hung up while the offer was pending; sip_status is the 487 the edge sent")
outcome("in_caller_cancel_q16", "inbound_caller_cancel", "inbound", 487, 16, "canceled", None, "remote", False)
outcome("in_max_duration", "max_duration", "inbound", None, None, "completed", "max_duration", "system", True)
outcome("in_media_timeout", "media_timeout", "inbound", None, None, "completed", "media_timeout", "system", True)
outcome("in_stream_lost", "stream_lost", "inbound", None, None, "completed", "stream_lost", "system", True,
        "the socket dropped mid-call and the edge could not reconnect within GOSSIP_STREAM_RECONNECT_WINDOW (ADR 0027)")
outcome("in_stream_unavailable", "stream_unavailable", "inbound", None, None, "completed", "stream_unavailable", "system", True)
outcome("in_drain", "drain_deadline_answered", "inbound", None, None, "completed", "system_shutdown", "system", True)
outcome("in_edge_restart", "edge_restart", "inbound", None, None, "completed", "edge_restart", "system", True,
        "the edge process died with the call answered; its next start sent BYE (Q.850 41) from the crash-recovery journal (ADR 0030)")
outcome("in_codec_reject", "inbound_codec_reject", "inbound", 488, None, "failed", "media_not_acceptable", "system", False,
        "caller offered no G.711; edge answered 488")
outcome("in_answer_unusable", "answer_unusable", "inbound", None, None, "failed", "media_not_acceptable", "system", False,
        "offerless INVITE: the caller's ACK carried no usable SDP answer to our 200; the edge BYEs it (Q.850 88)")
outcome("in_consumer_delete_before_ack", "consumer_delete_before_answer", "inbound", None, None, "canceled", None, "local", False,
        "consumer DELETE after the edge's 200 OK but before the caller's ACK: BYE once the ACK arrives (or times out); no final non-2xx, so sip_status is null")
outcome("in_fallback_consumer_delete", "inbound_fallback_consumer_delete", "inbound", None, None, "completed", "fallback_played", "local", True,
        "consumer DELETE while the fallback clip plays: BYE")
outcome("in_drain_offering", "drain_deadline_unanswered", "inbound", 503, None, "canceled", "system_shutdown", "system", False,
        "drain deadline reached while the offer was pending (or before our 200): the edge answers 503 with Retry-After")

# Pre-1xx (synchronous POST /v1/calls errors).
pre = []
def p(id_, transport, sip, q850, retry_after):
    code, http = pre_1xx_error(sip, q850, retry_after)
    if sip is None:
        cs, cr = "failed", "not_sent"
    else:
        cs, cr = classify_final(sip, q850)
    pre.append(dict(id=id_, transport_result=transport, sip_status=sip, q850=q850, retry_after_header=retry_after,
                    expect_error_code=code, expect_http_status=http,
                    expect_error_sip_status=sip, expect_retry_after_s=(retry_after if code == "rate_limited" else None),
                    expect_call_status=cs, expect_call_reason=cr))
p("pre_no_response", "no_response", None, None, None)
p("pre_dns_failure", "dns_failure", None, None, None)
p("pre_connect_failure", "connect_failure", None, None, None)
p("pre_tcp_reset", "transport_error", None, None, None)
p("pre_401", "response", 401, None, None)
p("pre_407", "response", 407, None, None)
p("pre_429", "response", 429, None, None)
p("pre_429_ra", "response", 429, None, 5)
p("pre_503_ra", "response", 503, None, 30)
p("pre_503", "response", 503, None, None)
p("pre_503_q34", "response", 503, 34, None)
p("pre_500", "response", 500, None, None)
p("pre_403", "response", 403, None, None)
p("pre_404", "response", 404, None, None)
p("pre_404_q1", "response", 404, 1, None)
p("pre_486", "response", 486, None, None)
p("pre_480_q17", "response", 480, 17, None)
p("pre_488", "response", 488, None, None)
p("pre_302", "response", 302, None, None)
p("pre_603", "response", 603, None, None)
p("pre_604", "response", 604, None, None)
# pre_429 without Retry-After has no retry hint; the edge then uses its default of 1 s.
for r in pre:
    if r["id"] == "pre_429":
        r["expect_retry_after_s"] = 1

errors = {
    "invalid_request": 400, "unauthorized": 401, "destination_not_allowed": 403, "not_found": 404,
    "conflict": 409, "idempotency_conflict": 409, "did_owned_by_other_consumer": 409,
    "invalid_trunk_host": 422, "url_not_allowed": 422, "quota_exceeded": 429, "rate_limited": 429,
    "internal_error": 500, "not_implemented": 501, "auth_rejected": 502, "refused": 502,
    "trunk_down": 503, "capacity_exceeded": 503, "draining": 503, "not_sent": 504,
}

common = json.load(open(sys.argv[2]))["$defs"]
assert set(errors) == set(common["ErrorCode"]["enum"]), "error codes differ from common.json"
reasons = set(common["CallReason"]["enum"])
for r in rows:
    assert r["expect_reason"] is None or r["expect_reason"] in reasons, r
    assert r["expect_status"] in common["CallStatus"]["enum"], r
used = {r["expect_reason"] for r in rows} | {r["expect_call_reason"] for r in pre}
print("reasons never produced by a row:", sorted(reasons - used))
ids = [r["id"] for r in rows] + [r["id"] for r in pre]
assert len(ids) == len(set(ids)), "duplicate ids"

out = {
    "spec": "api/failure-mapping.md",
    "version": "v1",
    "q850_map": {str(k): {"status": v[0], "reason": v[1]} for k, v in sorted(Q850.items())},
    "q850_generic": [16, 31, 127],
    "sip_map": {str(k): {"status": v[0], "reason": v[1]} for k, v in sorted(SIP.items())},
    "sip_class_default": {"3xx": {"status": "failed", "reason": "refused"},
                          "4xx": {"status": "failed", "reason": "refused"},
                          "5xx": {"status": "failed", "reason": "carrier_congestion"},
                          "6xx": {"status": "failed", "reason": "refused"}},
    "error_http_status": errors,
    "call_outcomes": rows,
    "pre_1xx_errors": pre,
}
with open(sys.argv[1], "w") as f:
    json.dump(out, f, indent=2)
    f.write("\n")
print(len(rows), "call outcome rows,", len(pre), "pre-1xx rows")
