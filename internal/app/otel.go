package app

import (
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// tracerProvider is the provider handed to every component: nil (no tracing, the
// components' documented zero value) unless OTLP traces are on.
func (a *App) tracerProvider() trace.TracerProvider {
	tp := a.opts.OTel.TracerProvider()
	if _, off := tp.(noop.TracerProvider); off {
		return nil
	}
	return tp
}

// OTelOptions maps the configuration to telemetry.NewOTel's options (ADR 0032): the
// endpoint, the header values (revealed only here), the resource with the build version
// and the boot id as service.instance.id, the metric interval and the sampler. The
// values are mapped whether or not export is enabled; NewOTel builds nothing unless it is.
func OTelOptions(cfg config.Config, version, bootID string) telemetry.OTelOptions {
	o := cfg.OTel
	var headers map[string]string
	if len(o.Headers) > 0 {
		headers = make(map[string]string, len(o.Headers))
		for _, h := range o.Headers {
			headers[h.Name] = h.Value.Reveal()
		}
	}
	sampler := telemetry.SamplerOptions{Name: o.Sampler, Arg: o.SamplerArg}
	// SamplerOptions reads a zero ratio as unset (1.0): a ratio of 0 samples no root,
	// which is the always_off variant of the same sampler.
	if o.SamplerArg == 0 {
		switch o.Sampler {
		case "traceidratio":
			sampler.Name = "always_off"
		case "parentbased_traceidratio", "":
			sampler.Name = "parentbased_always_off"
		}
	}
	return telemetry.OTelOptions{
		Enabled:  o.Enabled,
		Endpoint: o.Endpoint,
		Headers:  headers,
		Traces:   o.Traces, Metrics: o.Metrics, Logs: o.Logs,
		Resource: telemetry.ResourceOptions{
			ServiceName:    o.ServiceName,
			ServiceVersion: version,
			InstanceID:     bootID,
			Attributes:     o.ResourceAttributes,
		},
		MetricInterval: o.MetricInterval,
		Sampler:        sampler,
	}
}
