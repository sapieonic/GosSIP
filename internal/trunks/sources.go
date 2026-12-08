package trunks

import (
	"cmp"
	"net/netip"
	"slices"

	"github.com/sapieonic/gossip/internal/core"
)

// sourceIndex maps inbound source addresses to trunks. It is immutable once
// built and swapped atomically, so BySource takes no lock.
type sourceIndex struct {
	hosts    map[netip.Addr][]core.TrunkKey // /32 sources
	prefixes []prefixEntry                  // wider sources
}

type prefixEntry struct {
	p    netip.Prefix
	keys []core.TrunkKey
}

func compareKeys(a, b core.TrunkKey) int {
	return cmp.Or(cmp.Compare(a.Consumer, b.Consumer), cmp.Compare(a.ID, b.ID))
}

// sourcesOf returns a trunk's inbound sources: its inbound_source_cidrs plus
// its pinned addresses (/32), so a trunk's own responses always pass the
// source filter.
func (r *record) sourcesOf() []netip.Prefix {
	out := slices.Clone(r.settings.InboundSourceCIDRs)
	for _, a := range r.addrs {
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out
}

// rebuildSourcesLocked rebuilds the index and pushes the allowlist (the
// index's sources plus the retired ones) to the source filter. Called with r.mu held for writing, so updates reach the
// filter in the order of the changes that caused them.
func (r *Registry) rebuildSourcesLocked() {
	idx := &sourceIndex{hosts: make(map[netip.Addr][]core.TrunkKey)}
	byPrefix := make(map[netip.Prefix][]core.TrunkKey)
	for key, rec := range r.trunks {
		for _, p := range rec.sourcesOf() {
			p = p.Masked()
			if p.IsSingleIP() {
				if !slices.Contains(idx.hosts[p.Addr()], key) {
					idx.hosts[p.Addr()] = append(idx.hosts[p.Addr()], key)
				}
				continue
			}
			if !slices.Contains(byPrefix[p], key) {
				byPrefix[p] = append(byPrefix[p], key)
			}
		}
	}
	prefixes := make([]netip.Prefix, 0, len(idx.hosts)+len(byPrefix))
	for a, keys := range idx.hosts {
		slices.SortFunc(keys, compareKeys)
		prefixes = append(prefixes, netip.PrefixFrom(a, a.BitLen()))
	}
	for p, keys := range byPrefix {
		slices.SortFunc(keys, compareKeys)
		idx.prefixes = append(idx.prefixes, prefixEntry{p: p, keys: keys})
		prefixes = append(prefixes, p)
	}
	slices.SortFunc(idx.prefixes, func(a, b prefixEntry) int { return a.p.Addr().Compare(b.p.Addr()) })
	// Retired generations' sources admit their live calls' in-dialog
	// traffic but match no trunk for a new INVITE (not in the index).
	if len(r.retired) > 0 {
		seen := make(map[netip.Prefix]bool, len(prefixes))
		for _, p := range prefixes {
			seen[p] = true
		}
		for _, rs := range r.retired {
			for _, p := range rs.sources {
				if p = p.Masked(); !seen[p] {
					seen[p] = true
					prefixes = append(prefixes, p)
				}
			}
		}
	}
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	r.sources.Store(idx)
	if r.cfg.Sources != nil {
		r.cfg.Sources.Update(prefixes)
	}
}

// BySource returns the trunks (of any consumer) that accept INVITEs from ip,
// sorted by consumer then id. Several trunks may share a source; the DID
// then decides the owner.
func (r *Registry) BySource(ip netip.Addr) []core.TrunkKey {
	ip = ip.WithZone("").Unmap()
	idx := r.sources.Load()
	out := slices.Clone(idx.hosts[ip])
	for _, e := range idx.prefixes {
		if e.p.Contains(ip) {
			for _, k := range e.keys {
				if !slices.Contains(out, k) {
					out = append(out, k)
				}
			}
		}
	}
	slices.SortFunc(out, compareKeys)
	return out
}
