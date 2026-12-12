package app

import (
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/telemetry/adapters"
)

// buildMetricExtras wires the metrics that are read from state owned elsewhere
// (design §3.2, §4): the OTLP export statistics while OTLP is on, the process and
// runtime gauges, the configured channel quotas and the trunk probe outcomes. It
// runs after buildTrunks.
func (a *App) buildMetricExtras() error {
	if a.opts.OTel.Enabled() {
		a.metrics.ObserveExport(a.opts.OTel.Stats)
	}
	a.metrics.ObserveProcess()
	limits := telemetry.ChannelLimits{Global: a.cfg.GlobalChannels}
	for _, id := range a.cfg.ConsumerIDs() {
		c := a.cfg.Consumers[id]
		limits.Consumers = append(limits.Consumers, telemetry.ConsumerChannelLimit{
			Consumer: string(id), Reserved: c.ReservedChannels, Max: c.MaxChannels,
		})
	}
	a.metrics.SetChannelLimits(limits)
	a.trunks.SetProbeObserver(adapters.TrunkProbe(a.metrics))
	return nil
}
