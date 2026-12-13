# 0040. Privacy of SIP diagnostics and withheld caller ID

- Status: Accepted (amends item 5 of [0036](0036-phone-number-masking.md) for inbound Call-IDs)
- Date: 2026-12-13
- Deciders: lead (security audit 2026-12: PRIV-1, PRIV-2, PRIV-3, PRIV-5, CRYPTO-1, CRYPTO-5,
  CRYPTO-6, API-2)

## Context

The 2026-12 security audit found personal data and credentials reaching places the edge never
chose to put them:

- **Raw SIP in logs (PRIV-1).** sipgo logs a message it cannot parse at ERROR with the whole
  message under the `data` attribute (UDP, TCP and WS transports). The SIP log handler let it
  through, to stdout and over OTLP: display names, P-Asserted-Identity, Diversion, SDP
  addresses, DTMF `INFO` bodies, up to 32 KiB a line. A spoofer forging a trunk's address can
  send unparseable datagrams that look like responses, which take no rate-limit token, so the
  line could be written at line rate and push real lines out of the log rotation.
- **Withheld caller ID (PRIV-2).** `sip.CallerID` preferred P-Asserted-Identity and never read
  `Privacy`. A caller who withheld their number (CLIR: `From: anonymous`, the real number in
  P-Asserted-Identity, `Privacy: id`) reached the consumer as that number, although the contract
  (`api/schemas/common.json`, PartyNumber) says `anonymous` for withheld caller ID, and a
  consumer may show `from` to a person.
- **Trunk text on spans (PRIV-3).** ADR 0036 item 5 put the local part of the SIP Call-ID on
  spans. For inbound calls that text is the trunk's, and carriers build it from the calling
  number or their own address (`+447700900123-1702450000@…`, `198.51.100.7_5060_abc`). The
  shared span check exempted `sip_call_id` from the digit rule and did not split at `-` or `_`.
  The check also ignored status descriptions, links and the resource (PRIV-5).
- **Echoed values in errors (CRYPTO-1, API-2, CRYPTO-5).** JSON Schema and OpenAPI validator
  errors quote the value that failed. The control API put that text in `details.problem` and
  `message` (a `stream_url` with its token, against ADR 0022), and the inbound offer path logged
  it twice. Start-up errors for a refused consumer URL printed it whole, credentials included.
- **Secrets behind unexported fields (CRYPTO-6).** `core.Secret` redacts itself through
  `Format` and `LogValue`, but fmt and `slog.TextHandler` cannot call methods on a value reached
  through an unexported struct field, and print it raw.

## Decision

1. **No raw SIP message is logged.** The SIP log handler (`sip.NewLogHandler`, the one entry
   for every sipgo record, the package-level logger included) rebuilds any record that carries
   the `data` attribute, whatever its message: the message becomes `bytes` (its length) and
   `kind` (`request`, `response` or `other`), `error` becomes a fixed class (`malformed`,
   `incomplete`, `too_large`, `too_many_params`, `network`), and other attributes of the line
   are dropped. The `reason` of sipgo's stateless-400 line is reduced the same way. The match is
   on the attribute key, so a future sipgo line that logs a message the same way is covered.
   The line is logged at WARN. The source address is not on sipgo's line and is not added.
2. **Parse failures are counted and their lines limited.** Every parse failure counts in
   `sip_parse_errors_total` (consumer `none`); lines are limited across the process to a burst
   of 10, then 2 a second, and the next line logged carries `suppressed`, the number dropped
   since the last one. Mutation guards M45 (item 1) and M53 (item 2).
3. **Withheld caller ID is honoured.** When the INVITE carries `Privacy` with `id`, `user` or
   `header` (RFC 3325 §9.3, RFC 3323; values separated by `;` or `,`, any case, any number
   of Privacy headers), the caller is `anonymous` with no display name, whatever
   P-Asserted-Identity, P-Preferred-Identity or From say. This is the conservative reading:
   `id` asks to withhold the asserted identity, `user` and `header` ask for the caller's own
   identity to be hidden. `none`, `session` and `critical` on their own change nothing. The
   number is then nowhere in the edge: not in the offer, callbacks, `GET /v1/calls`, the
   journal, logs or spans (the span's `from_masked` is `***`). Consumers get no other field
   for the asserted identity. Mutation guard M46.
4. **Inbound Call-IDs are not put on spans (amends ADR 0036 item 5).** For an inbound call
   span `sip_call_id` is `h-` and 16 letters a–p: 64 bits of HMAC-SHA256 of the full Call-ID
   under a key drawn at start-up. It has no digits, so it can never look like a number or an
   address, and it is stable for the life of the process. Outbound calls keep our own Call-ID's
   local part (a ULID), except that a local part with seven digits in a row is fingerprinted
   too, so `sip_call_id` is no longer exempt from the digit rule. Log lines and the call view
   keep the full Call-ID; the trace id joins a span to them. M49 covers the inbound rule.
5. **The span check sees every part of a span.** `spancheck.NoPersonalData` also checks status
   descriptions, link attributes and resource attributes, and `HasIP` splits at `-` and `_`.
6. **Validation errors name the field and the rule, never the value.** `contract.Violation`
   has `Rule`: the JSON Schema keyword that failed (`pattern`, `format`, `required`, `type`,
   ...), or `invalid_json`, `unknown_path`, `content_type`, `unknown_event`,
   `wrong_direction`, `invalid`. `contract.Error.Error()` renders locations and rules only;
   the validator's text stays in `Reason` and `Detail()`, for tests and test tools. The control
   API's `invalid_request` has `details.problem` = the rule and `message` = `<field>:
   <problem>`; the router's parameter errors map to `format`, `required` or
   `multiple_values`. The offer log lines get the safe text through `Error()`. M47 (contract
   errors) and M48 (the control API's `invalid_request`) cover this.
   *(Amended after the second code review of the audit, 2026-12-13.)* A location can hold a
   key the client chose: `/stream_params/<key>` is a map. `Error()` now shows a location
   segment only when it is a property name of the contract (any name under `properties` in
   `api/openapi.yaml` or `api/schemas/*.json`) or an array index, and `*` otherwise
   (`/stream_params/*`); `Detail()` keeps the full location. The control API's
   `details.field` is unchanged: it goes back to the client that sent the key. Guard M56.
7. **Start-up errors show a refused URL without userinfo, query or fragment**
   (`urlpolicy.Redact`), as the OTLP endpoint parser already shows only `scheme://host`.
8. **No Secret behind an unexported field prints raw.** A struct that keeps a `core.Secret` in
   an unexported field, directly or inside another value held by value, implements
   `fmt.Formatter` and `slog.LogValuer` and prints as its name (`core.FormatHolder`,
   `core.HolderLogValue`). `core.TestNoSecretInUnexportedField` parses the module's source and
   fails for any struct that does not. A test, not a wider change to `core.Secret`'s
   representation, is the simplest guard that covers every package and every future struct.

## Consequences

- *(Extended by ADR 0042, audit DOS-2.)* sipgo's transaction failure lines (`Client tx failed
  to handle response`, `Server tx failed to handle request`) are reduced the same way (a fixed
  error class, the method only) and limited by a limiter of their own; no other sipgo log
  attribute keeps more than 256 bytes. The parse-failure limiter is process-wide, so a flood
  from one source also hides other sources' parse-failure lines; `suppressed` and
  `sip_parse_errors_total` still count them.
- Operators lose the raw text of an unparseable message in the logs. To see one, capture it
  (`sngrep`, a pcap) while `sip_parse_errors_total` rises; the log line gives its size and kind.
- An unparseable datagram still costs a parse: responses take no rate-limit token (the source
  filter's classification is unchanged here), so a spoofer of a trunk address can still make
  the edge parse at line rate. Only the logging is bounded.
- **Behaviour change for consumers, matching the contract; not breaking for conforming
  consumers:** withheld calls arrive with `from: "anonymous"`. A consumer that relied on the
  asserted number of a withheld call (for nuisance-call tracing, say) no longer gets it.
- Consumer-visible: `invalid_request` prose changes (`message`, `details.problem`); codes and
  fields are unchanged. No fixture or documented contract pinned the old text.
- `sngrep` lookups from a trace now go through the log lines for inbound calls.
- The fingerprint key changes at every start, so the same Call-ID gives different values on
  different replicas or after a restart; correlation across them goes through the logs.

## Alternatives considered

- **Drop sipgo's parse-failure line entirely.** Hides a broken carrier from operators; the
  reduced line and the counter keep the signal.
- **Present the asserted number with `Privacy: id` and leave hiding to consumers.** Against the
  contract, and every consumer would have to get CLIR right; the edge is the trust-domain
  boundary (RFC 3325).
- **Add a `from_asserted` field for withheld calls.** A contract addition that needs a product
  decision (who may see it, for what); left open.
- **Keep a clean-looking inbound Call-ID local part, fingerprint only suspicious ones.** Keeps
  `sngrep` working from a trace, but "clean" cannot be decided reliably for untrusted text
  (numbers split by separators, addresses in other notations).
- **Make `core.Secret` a struct with a pointer inside.** Closes the gap at the type, but touches
  every conversion and literal in 45 files; the source test gives the same protection.

## References

- `docs/research/prior-art.md#PA-9` (toll-fraud defences: log samples of dropped or suspicious
  traffic with rate limiting, and expose them as metrics so alerts can fire). For the privacy
  rules no prior art applies: the prior-art notes cover SIP and RTP behaviour, not caller-ID
  privacy or diagnostics.
- RFC 3323 (A Privacy Mechanism for SIP), RFC 3325 (P-Asserted-Identity, trust domains, and the `id`
  privacy value, §9.3).
- ADR 0007 (security model), 0022 (consumer URLs are never echoed), 0033 (logs), 0034 (span
  shape), 0036 (personal data on spans).
