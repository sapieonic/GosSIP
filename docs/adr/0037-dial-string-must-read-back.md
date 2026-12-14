# 0037. The dial string must read back as the checked number

- Status: Accepted
- Date: 2026-12-13
- Deciders: lead (security audit 2026-12, finding VOIP-1)

## Context

The toll-fraud guards (ADR 0007, PA-9) are the trunk's `allowed_prefixes`, the edge-wide
`GOSSIP_ALLOWED_DESTINATION_PREFIXES` and the trunk's `allowed_caller_ids`. They match the
E.164 strings `to` and `from`. What the carrier acts on is different: the user part the edge
writes in the Request-URI, To and the caller-id header, in the trunk's `number_format`.

For the national formats `sip.FormatNumber` strips the country code and keeps whatever follows.
The contract pattern `^\+[1-9][0-9]{6,14}$` allows a `0` straight after the country code, so
with country code 91 `+910441234567` passed a `+91` allowlist and went out on a `national_0`
trunk as `00441234567`, which the carrier dials as the international number +44 1234567. On a
`national` trunk `+9100441234567` did the same. Any country, premium-rate ranges included, was
reachable, and a compromised consumer can choose the trunk format itself. The same shape on
`from` presented a foreign caller id past `allowed_caller_ids`.

In India's plan, and in most others, no real number has this shape: 0 is the trunk prefix and
00 the international prefix, so a national significant number never starts with 0. That is
not true everywhere: Italian geographic numbers keep their 0 after the country code
(+39 06…), and so do Côte d'Ivoire's ten-digit numbers since 2021 (+225 0…). A national
format cannot write such a number in a way that reads back unambiguously.

## Decision

- Before any INVITE, `to` and `from` must survive the trunk's format: writing the number with
  `sip.FormatNumber` and reading the result back with `sip.ParseNumber` (the rule the edge uses
  for numbers it receives from that trunk, and the way the carrier reads them) must give exactly
  the same E.164 number (`sip.DialString`, `trunks.Target.Dialable`, mutation guard M40).
- Otherwise `POST /v1/calls` (and so the test portal, which uses it) is refused with
  `400 invalid_request`, `details.field` `to` or `from`, `details.problem`
  `number_not_dialable_on_trunk`, and nothing is sent. The check runs right after the trunk is
  found and before the destination and caller-id allowlists, so that those allowlists only ever
  judge a number the carrier will read the same way.
- The dialog layer applies the same rule when it builds an INVITE and refuses with
  `ErrInvalidTarget`, so no other caller can put such a number on the wire.

## Consequences

- The allowlists now hold for what is dialled, not only for the string checked.
- Consumer-visible for numbers that do not exist and, on `national` and `national_0` trunks,
  for real numbers whose national significant number starts with 0 (Italy +39 0…, Côte
  d'Ivoire +225 0…). Those are refused because the national format cannot represent them
  unambiguously; they can be dialled on an `e164_plus` or `e164_digits` trunk, which a
  trunk to such a country must use. The deployment's own country (+91) has no such numbers,
  so nothing it dials today is affected; not breaking. *(Corrected after review,
  2026-12-13: the first version said no real number starts with 0 after the country code.)*
  The error is
  `invalid_request`, like `caller_id_not_allowed`, because the request is malformed for the
  trunk rather than a policy refusal.
- The contract pattern still accepts such numbers; a tighter pattern needs a table of country
  codes and is left out. The edge's own check is the guard.

## References

- `docs/research/prior-art.md#PA-9` (toll-fraud defences: "destination-prefix allowlist,
  applied after number formatting"; this ADR makes that statement true for national formats).
- ADR 0007 (security model), `docs/security/threat-model.md` (TB3, X4 and X8).
