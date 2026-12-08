# Example trunk bodies

Three example bodies for `PUT /v1/trunks/{id}`, one per trunk shape we plan to use in the
phase-0 spike and early production:

| File | Shape | Use |
|---|---|---|
| [`vobiz-digest.json`](vobiz-digest.json) | Indian aggregator, digest authentication (VoBiz, already used by MagickVoice core) | Primary trunk (1) |
| [`telco-ip-auth.json`](telco-ip-auth.json) | Direct Indian telco trunk, carrier SBC with IP authentication (for example Tata Tele Business Services, Airtel, Jio) | Primary trunk (2) |
| [`plivo-zentrunk.json`](plivo-zentrunk.json) | Plivo Zentrunk SIP trunking | Fallback for (2) |

Each file is valid against `TrunkPutRequest` in [`api/openapi.yaml`](../../api/openapi.yaml)
(`test/conformance/deploy_trunks_test.go` checks this and the registry's own validation).
The end-to-end tests in `test/e2e/profiles_test.go` load `vobiz-digest.json` and
`telco-ip-auth.json`, replace the placeholders with loopback addresses and run calls through
the simulated-trunk profiles that approximate each shape.

**These are templates, not provider facts.** We have had no access to the providers. Every
value a provider decides is a placeholder or a default to confirm in the spike
([`docs/spike-checklist.md`](../../docs/spike-checklist.md), section 6). Placeholders are
chosen so that an unfilled file is refused by the edge:

| Placeholder | Meaning | Refused because |
|---|---|---|
| `REPLACE-ME.*.invalid` | the provider's SIP host name | `.invalid` never resolves (RFC 6761) |
| `192.0.2.x` (`/32`) | a provider address (SBC, signalling IP) | documentation range (RFC 5737); the edge refuses it |
| `REPLACE_ME_*` | username, password, Contact user | the provider rejects it |
| `max_channels`, `cps` | small values | not refused, but must be set to what the provider sold |

## Who pushes trunks

Consumers (Agency, the voice core) normally push their own trunks with their consumer token,
from their own configuration, at start-up and when a setting changes. The edge keeps trunks
in memory only (the password is never returned or logged), so a consumer pushes again after
an edge restart. Operators use these files in the spike or to help a consumer get started.

```sh
API=http://10.0.1.20:8080     # the edge's control API
TOKEN=gtk_...                 # the consumer's control token (not the admin token)

# Fill in a copy, never the example itself (it is in git; the password must not be).
cp deploy/trunks/vobiz-digest.json /secure/tmp/vobiz-mumbai-1.json
$EDITOR /secure/tmp/vobiz-mumbai-1.json

curl -sS -X PUT "$API/v1/trunks/vobiz-mumbai-1" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  --data @/secure/tmp/vobiz-mumbai-1.json | jq .
curl -sS -X POST "$API/v1/trunks/vobiz-mumbai-1/check" -H "Authorization: Bearer $TOKEN" | jq .
```

`PUT` returns 201 (created) or 200 (replaced), or `400 invalid_request` /
`invalid_trunk_host` naming the field. The trunk id is the consumer's choice
(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`); DIDs are then claimed with `PUT /v1/dids/{number}`
naming that id.

## Fields common to all three

* `country_code: "91"`, `allowed_prefixes: ["+91"]`: Indian numbers only. Widen only if the
  provider and the business allow international calls.
* `codecs: ["pcma", "pcmu"]`: A-law first (the Indian network is A-law), μ-law accepted and
  converted. Set `["pcma"]` only if a provider refuses μ-law offers.
* `options: {enabled: true, interval_s: 30}`: OPTIONS keepalive marks the trunk down after
  three failures. If a provider ignores or dislikes OPTIONS (spike check 2.3), set
  `enabled: false`; a disabled probe never marks the trunk down.
* `caller_id_header`: GosSIP always puts the caller ID in From; `p_asserted_identity` adds a
  P-Asserted-Identity with the same number. It is the default for the two primary shapes
  because it also works with a trunk that reads From, unless the trunk rejects an
  unexpected PAI. Spike check 2.4 decides.
* `max_channels`, `cps`: what the provider sold, per trunk. The examples use small values.

## `vobiz-digest.json` (aggregator, digest)

| Field | Value | Why / to confirm |
|---|---|---|
| `host` | `REPLACE-ME.vobiz-trunk-domain.invalid` | Third-party guides say each VoBiz outbound trunk has its own SIP domain of the form `<unique>.sip.vobiz.ai`, shown in the VoBiz console [L, E]. Use the full per-trunk domain. **To confirm.** |
| `port`, `transport` | `5060`, `udp` | GosSIP defaults. A third-party guide's troubleshooting says to use TCP for VoBiz [E]; LiveKit's guide mentions TLS on 5061 for secure trunking [L] (GosSIP has no TLS in v1). **To confirm**; if TCP is required, set `transport: tcp`. |
| `auth.mode` | `digest` | Third-party guides configure VoBiz outbound with a username and password from the console (Trunks, Authentication) [E]. |
| `auth.realm` | absent | Absent means any realm is answered. Once the spike records the realm (check 2.1), set it so that only that realm is answered. |
| `register.enabled` | `false` | The guides we found deliver inbound calls through an inbound trunk / origination URI pointing at our address, and do not mention REGISTER [L, E]. The block is kept with `expires_s` and `contact_user` so that turning registration on is one field if VoBiz requires it. **To confirm** (check 2.2). |
| `register.contact_user` | `REPLACE_ME_vobiz_contact_user` | Only used with registration: often the account name or main DID. Defaults to the username. |
| `number_format` | `e164_plus` | LiveKit's VoBiz guide writes numbers in E.164 with `+` [L]. **To confirm** for both directions (check 2.4, 2.16). |
| `inbound_source_cidrs` | `["192.0.2.10/32"]` | The addresses VoBiz sends inbound INVITEs from. Not published in what we found: **ask VoBiz.** Without this field only the host's own addresses are accepted, which is wrong when signalling for inbound comes from other IPs. |

## `telco-ip-auth.json` (direct telco, IP authentication)

| Field | Value | Why / to confirm |
|---|---|---|
| `host` | `192.0.2.1` | The carrier SBC's signalling address for our outbound calls (an IP literal or the name they give). **Ask the carrier.** |
| `port`, `transport` | `5060`, `udp` | **Ask the carrier.** |
| `auth.mode` | `ip` | The carrier allows our Elastic IP (`GOSSIP_EXTERNAL_IP`); no digest, no REGISTER. Give them the EIP and the RTP port range. |
| `number_format` | `national_0` | Placeholder: Indian carriers differ (`0` + national number, national without `0`, `91…`, `+91…`). **Ask the carrier**, then confirm with check 2.4 (outbound) and 2.16 (DID and caller format on inbound). |
| `caller_id_header` | `p_asserted_identity` | Placeholder: carriers commonly want the allotted pilot / DID as caller ID in a specific header. **Ask the carrier** which header and number format they screen. |
| `inbound_source_cidrs` | `["192.0.2.1/32", "192.0.2.2/32"]` | Every SBC address the carrier sends inbound INVITEs from (often not the outbound SBC). **Ask the carrier** for the full list, including their disaster-recovery SBCs. |

Session timers, Q.850 causes and early media vary between carriers; there are no fields for
them, GosSIP adapts (ADR 0024, `api/failure-mapping.md`), and the spike records them (checks
2.6, 2.9, 2.14).

## `plivo-zentrunk.json` (fallback)

| Field | Value | Why / to confirm |
|---|---|---|
| `host` | `REPLACE-ME.plivo-zentrunk-domain.invalid` | Plivo shows a termination SIP domain on the outbound trunk's page after it is created; a third-party guide gives the form `<trunk id>.zt.plivo.com` [V]. **Copy it from the console.** |
| `port`, `transport` | `5060`, `udp` | Plivo's technical specifications list signalling on 5060 (UDP/TCP) and 5061 (TLS) [P2]. |
| `auth.mode` | `ip` | Plivo outbound trunks authenticate with an IP access control list, a credentials list, or both [P1]. IP ACL with our EIP matches the telco shape. To use a credentials list instead, set `auth: {mode: "digest", username, password}`. |
| `number_format` | `e164_plus` | A third-party guide says calls from Plivo carry `+` E.164 [E2]. **To confirm** in both directions. |
| `caller_id_header` | `from` | Placeholder. **To confirm** (check 2.4); Plivo may require the caller ID to be a number on the account. |
| `codecs` | `["pcma", "pcmu"]` | Plivo lists G.711 μ-law and A-law [P2]. |
| `inbound_source_cidrs` | `["192.0.2.20/32"]` | Plivo's inbound (origination) trunk sends from Plivo's signalling addresses. **Take them from Plivo's documentation or support**; we could not read the list. |

## Sources

Found by web search on 2026-12-08. The pages themselves could not be opened from our build
environment, so everything above that cites them is **to confirm in the spike** against the
providers' consoles and current documentation.

* [L] LiveKit, *Vobiz SIP trunk*: <https://docs.livekit.io/telephony/start/providers/vobiz/>
* [E] ElevenLabs, *Vobiz* telephony integration:
  <https://elevenlabs.io/docs/eleven-agents/phone-numbers/telephony/vobiz>
* [P1] Plivo, *SIP trunking* (outbound trunks, IP ACL and credentials lists):
  <https://plivo.com/docs/sip-trunking>
* [P2] Plivo, *Technical specifications*:
  <https://plivo.com/docs/sip-trunking/concepts/technical-specifications>
* [V] Vapi, *Plivo SIP integration*: <https://docs.vapi.ai/advanced/sip/plivo>
* [E2] ElevenLabs, *Plivo* telephony integration:
  <https://elevenlabs.io/docs/eleven-agents/phone-numbers/telephony/plivo>

No public documentation was found for Tata Tele Business Services, Airtel or Jio SIP trunk
settings; for them everything comes from the carrier's onboarding sheet.
