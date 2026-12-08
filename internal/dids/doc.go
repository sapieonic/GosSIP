// Package dids is the edge's DID table: which consumer owns an inbound
// telephone number, which of its trunks delivers it, and how its inbound
// offers are handled.
//
// A number (E.164 with a leading '+') belongs to exactly one consumer at a
// time (ADR 0002). Reads and deletes are scoped to the caller: another
// consumer's DID behaves exactly as if it did not exist (ADR 0019). The one
// exception is Put: claiming a number another consumer owns fails with
// ErrOwnedByOther (409 did_owned_by_other_consumer), an accepted existence
// leak. A number is released only by its owner's Delete or a restart: the
// table lives in memory only and consumers re-push it on a new boot id
// (ADR 0003).
//
// Put checks that the DID's trunk exists and is the caller's (TrunkLookup,
// normally *trunks.Registry) and that the fallback clip is installed
// (ClipChecker). The offer_url prefix allowlist (ADR 0022) is the control
// layer's job; this package only checks the schema's shape.
//
// The inbound path uses Lookup, which ignores the owner. The trunk registry
// uses DIDCount (trunks.DIDChecker) to refuse deleting a trunk that DIDs
// point at.
package dids
