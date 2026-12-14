package app

import (
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// trunkQuota returns each consumer's trunk and inbound source limits
// (GOSSIP_CONSUMER_<ID>_MAX_TRUNKS, _MAX_INBOUND_SOURCE_CIDRS).
func trunkQuota(cfg config.Config) func(core.ConsumerID) trunks.Quota {
	return func(c core.ConsumerID) trunks.Quota {
		cc := cfg.Consumers[c]
		return trunks.Quota{MaxTrunks: cc.MaxTrunks, MaxSourceCIDRs: cc.MaxInboundSourceCIDRs}
	}
}

// didPrefixes returns each consumer's DID allowlist (GOSSIP_CONSUMER_<ID>_DID_PREFIXES).
func didPrefixes(cfg config.Config) func(core.ConsumerID) []string {
	return func(c core.ConsumerID) []string { return cfg.Consumers[c].DIDPrefixes }
}

// maxDIDs returns each consumer's DID limit (GOSSIP_CONSUMER_<ID>_MAX_DIDS).
func maxDIDs(cfg config.Config) func(core.ConsumerID) int {
	return func(c core.ConsumerID) int { return cfg.Consumers[c].MaxDIDs }
}
