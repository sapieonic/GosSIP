// Package limits enforces channel ceilings and call-rate (CPS) budgets.
//
// Channel model (docs/plan.md §2.2): the edge has a global ceiling G. Each
// consumer c has a reservation R_c (ΣR_c ≤ G) and a maximum M_c. A consumer
// may always use up to R_c channels; above R_c it borrows from the shared
// pool G − ΣR_c, never beyond M_c. So no consumer can starve another's
// reservation. A trunk's max_channels applies on top, for both directions.
//
// Rates: each consumer and each trunk has a token bucket (burst max(1, cps)).
// AcquireOutbound waits up to one second for both tokens, respecting the
// context. AcquireInbound takes channels, never waits, and applies inbound
// admission (ADR 0038): a per-trunk inbound call rate and caps on inbound calls
// not yet confirmed by the caller's ACK, per trunk and per consumer.
//
// Checks run in the contract order (api/failure-mapping.md §4.1): consumer
// channels, consumer CPS, trunk channels, global channels, trunk CPS.
// Consumer limits fail with *QuotaError, trunk and global ones with
// *CapacityError.
package limits
