// Package trunks is the consumer-scoped trunk registry of the edge.
//
// A trunk is keyed by (consumer, id): the same id under two consumers names
// two different trunks, and every lookup for another consumer's trunk
// behaves exactly as if it did not exist (ADR 0019). Trunks live in memory
// only and are replaced whole by PUT (ADR 0003); the digest password is kept
// as a core.Secret and never appears in a view.
//
// On PUT the host is resolved once and the addresses are pinned through a
// HostGuard; the default guard refuses anything but public addresses
// (netguard.ResolvePublic, the SSRF guard of ADR 0007). Every change rebuilds
// the inbound source index (BySource) and pushes the allowed prefixes to the
// SIP source filter (PA-9).
//
// Trunks with options.enabled are probed with OPTIONS every interval_s, with
// jitter. Any final response except 408 and 503 counts as alive (PA-8); three
// failures in a row mark a trunk down, one success marks it up again. Only a
// down trunk refuses dials (Dialable, ErrTrunkDown).
package trunks
