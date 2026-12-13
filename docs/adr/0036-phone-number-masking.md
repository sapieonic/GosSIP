# 0036. Personal data on spans: numbers masked to country code and two digits, no addresses

- Status: Accepted; item 5 (span `sip_call_id`) is amended for inbound Call-IDs by
  [0040](0040-privacy-of-sip-diagnostics-and-withheld-caller-id.md)
- Date: 2026-12-12
- Deciders: lead, product owner (brief: "no full phone numbers")

## Context

Telephone numbers are personal data. Today they appear in log lines (`docs/operations.md` §7
says so and asks operators to limit access) and never in metrics. Traces would add a third
store, Tempo, often kept longer and read more widely, and span attributes are indexed for
search. Operators still need something on a call span to sanity-check a destination ("was this
the UK number the consumer meant?") without the number itself; the consumer, which owns the
full numbers, can always join on `call_id`.

## Decision

1. **Rule.** `telemetry.MaskE164(s)`:
   - Strip one leading `+`. If what is left is not 7 to 15 digits starting with 1–9, return
     `***` (anonymous, `sip:` users with letters, garbage).
   - The country calling code is found from the E.164 zone structure, longest prefix first:
     1 digit when the number starts with `1` or `7`; 2 digits when it starts with one of
     `20 27 30 31 32 33 34 36 39 40 41 43 44 45 46 47 48 49 51 52 53 54 55 56 57 58 60 61 62
     63 64 65 66 81 82 84 86 90 91 92 93 94 95 98`; otherwise 3 digits.
   - Return `+` + country code + `***` + the **last 2 digits**, when at least 4 digits stay
     hidden; otherwise `+` + country code + `***`.

   Examples: `+919876543210` → `+91***10`; `+14155550123` → `+1***23`; `+442071234567` →
   `+44***67`; `+35312345678` → `+353***78`; `anonymous` → `***`.
2. **Where it is used.** Span attributes `to_masked`, `from_masked` (outbound and inbound) and
   `did_masked` (inbound), on `call` and on the router's refusal span. Nowhere else: span names,
   events and other attributes carry no number, masked or not; the control API span records
   the route (`/v1/dids/{number}`), never the path. Metrics never carry numbers (labels are a
   closed set, `docs/telemetry-design.md` §3).
3. **Logs are unchanged.** Lines that carry numbers today keep them, on stdout and over OTLP
   (ADR 0033); no new line adds one.
4. **Enforced by tests.** A unit table for the rule, and a test that runs outbound and inbound
   calls with an in-memory span exporter and fails if any span attribute or event attribute
   value contains a run of 7 or more digits that is not an id (mutation guard M32: making
   `MaskE164` return its input, or passing the raw number instead of the masked one where the
   call span sets `to_masked`/`from_masked` or the router's refusal span sets `did_masked`,
   must fail it).

5. **Addresses and other personal data on spans.** IP addresses are personal data too and stay
   off spans. The SIP Call-ID carries one: ours is `<ulid>@<external IP>`, and an inbound one
   is whatever the trunk sent (untrusted, unbounded, often `<random>@<trunk IP>`). Span
   attribute `sip_call_id` (on `call` and `sip.invite`) is therefore the Call-ID's **local
   part**, the text before the first `@`, cut to at most 64 bytes of valid UTF-8 with
   non-printable characters replaced by `?`. Log lines keep the full value (item 3). The local
   part is enough to find the dialog in `sngrep` (a Call-ID filter matches a substring).
   `server.address` is recorded only for host names, never for an IP literal, and the control
   API span never records the client address. A shared test check
   (`internal/telemetry/spancheck.NoPersonalData`) runs over the spans of the session,
   inbound, control, callbacks, ws and recording tests and fails on a run of 7 or more digits
   outside an id or on any value, ids included, that holds an IPv4 or IPv6 address.

## Consequences

- Tempo holds no full number; country code and two digits identify one number in about a
  hundred per country, too few to re-identify, enough to spot a wrong country or a swapped
  number.
- The zone rule needs no table of all codes and does not change when ITU assigns a code
  inside an existing zone; a future 2-digit assignment would be a one-line change.

## Alternatives considered

- **Last 4 digits.** Better correlation, but country code, last four and a timestamp
  re-identify most subscribers.
- **A keyed hash of the number.** Stable for correlation, but a hash of a 10-digit space is
  reversible by brute force without a secret, and a secret adds key management for little
  gain; `call_id` already correlates.
- **No number at all.** Loses the cheap "right country?" check that operators use first.
- **A full ITU country table.** Exact but larger and needs maintenance; the zone rule gives the
  same answer for assigned codes.

## References

- No prior art applies: `docs/research/prior-art.md` covers SIP and RTP behaviour; PA-9
  (toll fraud) uses destination prefixes for policy, not for telemetry.
- ADR 0007 (security model), 0033 (logs), 0034 (span attributes).
- ITU-T E.164 and its list of assigned country codes (zone structure).
