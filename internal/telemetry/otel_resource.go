package telemetry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// Resource attribute keys GosSIP sets itself (ADR 0032 §3). OTEL_RESOURCE_ATTRIBUTES may
// not override the service.* ones (internal/config refuses them); a deployment
// environment given there is used for both deployment keys.
const (
	attrDeploymentEnvironment     = "deployment.environment" // the older spelling Grafana Cloud promotes
	attrDeploymentEnvironmentName = "deployment.environment.name"
)

// buildResource describes the process: the SDK's telemetry.sdk.*, host.name, host.arch
// and os.type, then the operator's extra attributes, then the service and deployment
// attributes, each layer overriding the one before. The SDK's environment detector
// (resource.WithFromEnv) is never used: internal/config reads OTEL_RESOURCE_ATTRIBUTES.
func buildResource(ctx context.Context, o ResourceOptions) (*resource.Resource, error) {
	if o.ServiceName == "" {
		return nil, errors.New("telemetry: resource: service name is empty")
	}
	extra := make([]attribute.KeyValue, 0, len(o.Attributes))
	for _, k := range slices.Sorted(maps.Keys(o.Attributes)) {
		extra = append(extra, attribute.String(k, o.Attributes[k]))
	}
	env := o.Environment
	if env == "" {
		env = o.Attributes[attrDeploymentEnvironmentName]
	}
	if env == "" {
		env = o.Attributes[attrDeploymentEnvironment]
	}
	if env == "" {
		env = DeploymentFromServiceName(o.ServiceName)
	}
	own := []attribute.KeyValue{
		semconv.ServiceName(o.ServiceName),
		attribute.String(attrDeploymentEnvironmentName, env),
		attribute.String(attrDeploymentEnvironment, env),
	}
	if o.ServiceVersion != "" {
		own = append(own, semconv.ServiceVersion(o.ServiceVersion))
	}
	if o.InstanceID != "" {
		own = append(own, semconv.ServiceInstanceID(o.InstanceID))
	}
	res, err := resource.New(ctx,
		resource.WithSchemaURL(semconv.SchemaURL),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithOSType(),
		resource.WithAttributes(attribute.String("host.arch", hostArch(runtime.GOARCH))),
		resource.WithAttributes(extra...),
		resource.WithAttributes(own...),
	)
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}
	return res, nil
}

// hostArch maps GOARCH to the semantic-convention value of host.arch.
func hostArch(goarch string) string {
	switch goarch {
	case "386":
		return "x86"
	case "arm":
		return "arm32"
	case "ppc64le":
		return "ppc64"
	default:
		return goarch
	}
}
