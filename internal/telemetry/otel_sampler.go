package telemetry

import (
	"fmt"
	"math"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Sampler names (OTEL_TRACES_SAMPLER, ADR 0035; internal/config validates them).
const (
	samplerAlwaysOn                = "always_on"
	samplerAlwaysOff               = "always_off"
	samplerTraceIDRatio            = "traceidratio"
	samplerParentBasedAlwaysOn     = "parentbased_always_on"
	samplerParentBasedAlwaysOff    = "parentbased_always_off"
	samplerParentBasedTraceIDRatio = "parentbased_traceidratio"
)

// newSampler maps o to an SDK sampler. Only roots are decided by ratio under the
// parent-based samplers; their children follow the parent's sampled flag. Arg 0 is
// "unset" (1.0), as SamplerOptions says: a ratio of 0 is the always_off variant
// (app.OTelOptions maps it).
func newSampler(o SamplerOptions) (sdktrace.Sampler, error) {
	ratio := o.Arg
	if math.IsNaN(ratio) || ratio == 0 {
		ratio = 1
	}
	if ratio < 0 || ratio > 1 {
		return nil, fmt.Errorf("telemetry: sampler ratio %g is not within 0 to 1", ratio)
	}
	switch o.Name {
	case samplerAlwaysOn:
		return sdktrace.AlwaysSample(), nil
	case samplerAlwaysOff:
		return sdktrace.NeverSample(), nil
	case samplerTraceIDRatio:
		return sdktrace.TraceIDRatioBased(ratio), nil
	case samplerParentBasedAlwaysOn:
		return sdktrace.ParentBased(sdktrace.AlwaysSample()), nil
	case samplerParentBasedAlwaysOff:
		return sdktrace.ParentBased(sdktrace.NeverSample()), nil
	case samplerParentBasedTraceIDRatio, "":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio)), nil
	default:
		return nil, fmt.Errorf("telemetry: unknown sampler %q", o.Name)
	}
}
