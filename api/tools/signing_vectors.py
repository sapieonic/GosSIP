#!/usr/bin/env python3
"""Generates GosSIP signing v1 test vectors and self-checks a reference verifier."""
import base64, hashlib, hmac, json, sys

SKEW = 300


def body_hash(body: bytes) -> str:
    return hashlib.sha256(body).hexdigest()


def canonical(method, url, ts, nonce, consumer, body: bytes) -> bytes:
    return "\n".join(["v1", method.upper(), url, str(ts), nonce, consumer, body_hash(body)]).encode("utf-8")


def sign(secret: str, canon: bytes) -> str:
    return hmac.new(secret.encode("utf-8"), canon, hashlib.sha256).hexdigest()


def header(secrets, canon):
    return ",".join("v1=" + sign(s, canon) for s in secrets)


def verify(v, now, seen_nonces):
    """Reference verifier. Returns (ok, reason)."""
    h = v["headers"]
    for k in ("X-Gossip-Consumer", "X-Gossip-Timestamp", "X-Gossip-Nonce", "X-Gossip-Signature"):
        if not h.get(k):
            return False, "missing_header"
    ts_s = h["X-Gossip-Timestamp"]
    if not ts_s.isdigit() or len(ts_s) > 12:
        return False, "bad_timestamp"
    if abs(now - int(ts_s)) > SKEW:
        return False, "timestamp_out_of_window"
    if h["X-Gossip-Consumer"] != v["verifier_consumer"]:
        return False, "consumer_mismatch"
    body = base64.b64decode(v["body_base64"])
    canon = canonical(v["method"], v["url"], ts_s, h["X-Gossip-Nonce"], h["X-Gossip-Consumer"], body)
    sigs = []
    for part in h["X-Gossip-Signature"].split(","):
        part = part.strip()
        if part.startswith("v1="):
            sigs.append(part[3:])
    if not sigs:
        return False, "no_v1_signature"
    if len(sigs) > 5:
        return False, "too_many_signatures"
    match = False
    for secret in v["verifier_secrets"]:
        exp = sign(secret, canon)
        for s in sigs:
            if hmac.compare_digest(exp, s):
                match = True
    if not match:
        return False, "signature_mismatch"
    key = (h["X-Gossip-Consumer"], h["X-Gossip-Nonce"])
    if key in seen_nonces:
        return False, "nonce_replayed"
    return True, "ok"


TS = 1796724930  # 2026-12-08T10:15:30Z
SECRET_A = "gsk_test_agency_7f3c2a9e41b84d0c9a6e5f1d2b3c4a5e"
SECRET_B = "gsk_test_agency_next_0b1c2d3e4f5061728394a5b6c7d8e9f0"
SECRET_VC = "gsk_test_voicecore_5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d"

hangup_body = json.dumps({
    "event": "hangup", "event_id": "evt_01KBZ3VD4R8S0T2V4W6X8Y0Z2A", "sequence": 4,
    "call_id": "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7", "consumer": "agency", "direction": "outbound",
    "occurred_at": "2026-12-08T10:15:29.874Z", "status": "busy", "reason": None, "sip_status": 486, "q850": 17,
}, separators=(",", ":"), ensure_ascii=False).encode("utf-8")

unicode_body = json.dumps({
    "event": "inbound-offer", "event_id": "evt_01KBZ3WA0B1C2D3E4F5G6H7J8K", "sequence": 1,
    "call_id": "call_01KBZ3W9ZZ8Y7X6W5V4T3S2R1Q", "consumer": "voice-core", "direction": "inbound",
    "occurred_at": "2026-12-08T10:15:30.002Z", "client_ref": "नमस्ते-ग्राहक-७ ✓ café",
}, separators=(",", ":"), ensure_ascii=False).encode("utf-8")

positive = [
    dict(id="post_callback", description="Normal POST callback (hangup) to the consumer's callback URL.",
         method="POST", url="https://agency.internal.example/api/v1/gossip/events", consumer="agency",
         nonce="3f2a9c1e5b7d40a8b6c4e2f0a1b3c5d7", body=hangup_body, secrets=[SECRET_A]),
    dict(id="ws_upgrade_get", description="WebSocket upgrade: GET, full stream URL as given (wss scheme, with query), empty body.",
         method="GET", url="wss://agency.internal.example/api/v1/webrtc-call/8812/pstn-stream?token=abc123",
         consumer="agency", nonce="9e8d7c6b5a4f30210fedcba987654321", body=b"", secrets=[SECRET_A]),
    dict(id="post_query_string", description="URL with a query string, including a percent-encoded character, signed exactly as sent.",
         method="POST", url="https://voice.internal.example:8443/hooks/gossip?tenant=t-42&path=a%2Fb&x=1",
         consumer="voice-core", nonce="00112233445566778899aabbccddeeff", body=b'{"event":"ringing"}', secrets=[SECRET_VC]),
    dict(id="unicode_body", description="Body containing non-ASCII UTF-8 (Devanagari, check mark, accented Latin). The hash is over the raw UTF-8 bytes.",
         method="POST", url="https://voice.internal.example/inbound/offer", consumer="voice-core",
         nonce="a1b2c3d4e5f60718293a4b5c6d7e8f90", body=unicode_body, secrets=[SECRET_VC]),
    dict(id="rotation_two_signatures", description="During rotation the edge signs with the old and the new secret; a verifier holding either one accepts.",
         method="POST", url="https://agency.internal.example/api/v1/gossip/events", consumer="agency",
         nonce="fedcba9876543210fedcba9876543210", body=hangup_body, secrets=[SECRET_A, SECRET_B]),
]

vectors = []
for p in positive:
    canon = canonical(p["method"], p["url"], TS, p["nonce"], p["consumer"], p["body"])
    vectors.append({
        "id": p["id"], "description": p["description"], "method": p["method"], "url": p["url"],
        "body_utf8": p["body"].decode("utf-8"), "body_base64": base64.b64encode(p["body"]).decode(),
        "body_sha256": body_hash(p["body"]), "signing_secrets": p["secrets"],
        "canonical_string": canon.decode("utf-8"),
        "headers": {"X-Gossip-Consumer": p["consumer"], "X-Gossip-Timestamp": str(TS),
                    "X-Gossip-Nonce": p["nonce"], "X-Gossip-Signature": header(p["secrets"], canon)},
        "verifier_consumer": p["consumer"], "verifier_secrets": [p["secrets"][-1]], "verifier_now": TS + 7,
        "verifier_seen_nonces": [], "expect_valid": True, "expect_reason": "ok",
    })
# The rotation vector is also checked with the old secret only.
rot_old = json.loads(json.dumps(vectors[4]))
rot_old["id"] = "rotation_verifier_has_old_secret"
rot_old["description"] = "Same request as rotation_two_signatures, verified by a consumer that still only knows the old secret."
rot_old["verifier_secrets"] = [SECRET_A]
vectors.append(rot_old)

base = vectors[0]
def neg(id_, desc, reason, **chg):
    v = json.loads(json.dumps(base))
    v["id"], v["description"], v["expect_valid"], v["expect_reason"] = id_, desc, False, reason
    for k, val in chg.items():
        if k == "headers":
            v["headers"].update(val)
        else:
            v[k] = val
    return v

tampered = hangup_body.replace(b'"sip_status":486', b'"sip_status":480')
vectors += [
    neg("neg_tampered_body", "Headers from post_callback, but one byte of the body changed (486 to 480).", "signature_mismatch",
        body_utf8=tampered.decode(), body_base64=base64.b64encode(tampered).decode(), body_sha256=body_hash(tampered),
        canonical_string=canonical("POST", base["url"], TS, base["headers"]["X-Gossip-Nonce"], "agency", tampered).decode()),
    neg("neg_wrong_secret", "post_callback verified with another consumer's secret.", "signature_mismatch",
        verifier_secrets=[SECRET_VC]),
    neg("neg_stale_timestamp", "post_callback received 301 s after its timestamp (window is 300 s).", "timestamp_out_of_window",
        verifier_now=TS + 301),
    neg("neg_future_timestamp", "post_callback received 301 s before its timestamp.", "timestamp_out_of_window",
        verifier_now=TS - 301),
    neg("neg_replayed_nonce", "post_callback delivered a second time with the same nonce inside the window.", "nonce_replayed",
        verifier_seen_nonces=[["agency", base["headers"]["X-Gossip-Nonce"]]]),
    neg("neg_wrong_url", "post_callback verified against a different URL (path changed): the URL is signed.", "signature_mismatch",
        url="https://agency.internal.example/api/v1/gossip/events2"),
    neg("neg_only_unknown_version", "Signature header carries only a v2= entry; v1 verifiers reject.", "no_v1_signature",
        headers={"X-Gossip-Signature": "v2=" + base["headers"]["X-Gossip-Signature"][3:]}),
    neg("neg_consumer_header_mismatch", "X-Gossip-Consumer says voice-core but the verifier is agency.", "consumer_mismatch",
        headers={"X-Gossip-Consumer": "voice-core"}),
]

# Self-check every vector with the reference verifier.
fail = 0
for v in vectors:
    seen = {tuple(x) for x in v["verifier_seen_nonces"]}
    ok, reason = verify(v, v["verifier_now"], seen)
    if ok != v["expect_valid"] or reason != v["expect_reason"]:
        print("MISMATCH", v["id"], ok, reason, file=sys.stderr)
        fail += 1
    print(f'{v["id"]:36s} valid={ok!s:5s} reason={reason}')

out = {
    "spec": "api/signing.md",
    "version": "v1",
    "skew_seconds": SKEW,
    "notes": "body_base64 is authoritative; body_utf8 is for reading. verifier_seen_nonces lists [consumer, nonce] pairs already in the replay cache. Positive vectors use verifier_now = timestamp + 7.",
    "vectors": vectors,
}
with open(sys.argv[1], "w", encoding="utf-8") as f:
    json.dump(out, f, indent=2, ensure_ascii=False)
    f.write("\n")
sys.exit(1 if fail else 0)
