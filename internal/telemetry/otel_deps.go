package telemetry

// Blank imports of the OTLP modules that nothing uses yet, so that go.mod lists them at
// the versions of docs/research/library-evaluation.md §9 and `go mod tidy` keeps them.

import (
	_ "go.opentelemetry.io/contrib/bridges/otelslog"                      //nolint:revive // keeps go.mod stable until P1.2/P2 use these (removed by P7)
	_ "go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"       //nolint:revive // keeps go.mod stable until P1.2/P2 use these (removed by P7)
	_ "go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp" //nolint:revive // keeps go.mod stable until P1.2/P2 use these (removed by P7)
	_ "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"   //nolint:revive // keeps go.mod stable until P1.2/P2 use these (removed by P7)
)
