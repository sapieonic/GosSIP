package adapters

import (
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
)

// TrunkLister lists every trunk; *trunks.Registry implements it.
type TrunkLister interface {
	All() []trunks.Trunk
}

// DIDCounter counts DIDs per consumer; *dids.Table implements it.
type DIDCounter interface {
	CountByConsumer() map[core.ConsumerID]int
}

// Inventory registers a collection hook on m that refreshes sip_trunks,
// sip_dids and sip_registration_state from the trunk registry and the DID
// table at every scrape. consumers are the configured consumers (each always
// has sip_trunks and sip_dids series).
func Inventory(m *telemetry.Metrics, consumers []core.ConsumerID, ts TrunkLister, ds DIDCounter) {
	cs := make([]string, len(consumers))
	for i, c := range consumers {
		cs[i] = string(c)
	}
	m.OnCollect(func() { m.SetInventory(snapshot(cs, ts, ds)) })
}

func snapshot(consumers []string, ts TrunkLister, ds DIDCounter) telemetry.Inventory {
	inv := telemetry.Inventory{Consumers: consumers, DIDs: map[string]int{}}
	for _, t := range ts.All() {
		ti := telemetry.TrunkInventory{Consumer: string(t.Consumer), ID: t.ID, State: string(t.State)}
		switch t.Registration.State {
		case trunks.RegistrationRegistered:
			ti.Registration, ti.HasRegistration = telemetry.RegistrationRegistered, true
		case trunks.RegistrationRegistering:
			ti.Registration, ti.HasRegistration = telemetry.RegistrationRegistering, true
		case trunks.RegistrationFailed:
			ti.Registration, ti.HasRegistration = telemetry.RegistrationFailed, true
		}
		inv.Trunks = append(inv.Trunks, ti)
	}
	for c, n := range ds.CountByConsumer() {
		inv.DIDs[string(c)] = n
	}
	return inv
}
