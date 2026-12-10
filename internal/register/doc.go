// Package register keeps the edge registered with the trunks whose
// register.enabled is true (brief §3 phase 3, PA-8).
//
// A Manager watches the trunk registry (Kick from the registry's OnPut and
// OnDelete hooks, plus a periodic resync) and runs one loop per registered
// trunk generation. A loop:
//
//   - waits a random part of StartSpread before its first REGISTER, so a
//     restart or a bulk push does not burst;
//   - sends REGISTER to the trunk's first pinned address with our Contact
//     (ExternalIP, the listening port, register.contact_user) and Expires
//     register.expires_s, keeping one Call-ID and an increasing CSeq for
//     the life of the loop (RFC 3261 §10.2.4);
//   - answers one 401/407 with digest, only when the challenge's realm is
//     the configured one (or none is configured); a second challenge, a
//     foreign realm or a 403 is an auth failure;
//   - refreshes at half the granted expiry, at most granted − 30 s and never
//     sooner than 5 s (RefreshDelay);
//   - treats a 2xx that grants expires=0 (Contact parameter or Expires
//     header) as a refusal: the registrar removed the binding (RFC 3261
//     §10.2.4), so the trunk is failed and the REGISTER retried with
//     back-off;
//   - on 423 retries at once with the registrar's Min-Expires;
//   - on other failures retries after Retry-After when given, after
//     AuthRetry (10 min) for auth failures (credentials only change when the
//     consumer re-pushes the trunk), else with exponential back-off and
//     jitter from 5 s up to 5 min;
//   - reports every outcome with Registry.SetRegistration, so trunk views and
//     GET /v1/health show registering, registered (with expires_at) or
//     failed, and calls OnFailure for sip_register_failures_total.
//
// When a trunk is deleted or replaced (a new generation), its loop stops and
// sends REGISTER with Expires: 0 for its binding (best effort, bounded by
// UnregisterTimeout); a replacing generation's loop starts only after that,
// so the removal cannot delete the new binding.
//
// # Inbound calls on registered trunks
//
// Nothing extra is needed for inbound routing: REGISTER goes to the trunk's
// pinned addresses, and the registry always adds those addresses (/32) to
// the trunk's inbound sources, next to inbound_source_cidrs. INVITEs that
// the registrar sends to our binding therefore come from a source that
// trunks.Registry.BySource maps to the trunk. Their Request-URI user is the
// trunk's RegisterContactUser, which inbound routing may use to choose
// between several candidate trunks; the DID still decides the owner.
package register
