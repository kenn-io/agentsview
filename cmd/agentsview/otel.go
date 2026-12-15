package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	oteltelemetry "go.kenn.io/kit/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

// otelShutdownBudget bounds the final span flush so an unreachable collector
// cannot hold the process open.
const otelShutdownBudget = 5 * time.Second

// startOpenTelemetry starts the OpenTelemetry export the standard OTEL_*
// environment selects, for diagnosing agentsview's own performance. Export
// stays off unless OTEL_TRACES_EXPORTER or OTEL_METRICS_EXPORTER is set. A
// configuration error is reported and leaves export off rather than failing
// the command. The returned function flushes and stops the export.
func startOpenTelemetry(ctx context.Context, stderr io.Writer) func() {
	var options []oteltelemetry.Option
	if os.Getenv("OTEL_SERVICE_NAME") == "" && !strings.Contains(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), "service.name=") {
		options = append(options, oteltelemetry.WithResourceOptions(
			resource.WithAttributes(attribute.String("service.name", "agentsview"))))
	}
	shutdown, err := oteltelemetry.Init(ctx, options...)
	if err != nil {
		fmt.Fprintf(stderr, "warning: OpenTelemetry export disabled: %v\n", err)
		return func() {}
	}
	return func() {
		// Shutdown runs after the command's context ends.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), otelShutdownBudget)
		defer cancel()
		if err := shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(stderr, "warning: OpenTelemetry shutdown: %v\n", err)
		}
	}
}
