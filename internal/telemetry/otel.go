package telemetry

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

// otelEnabledEnv opts agentsview into OpenTelemetry export. The standard
// OTEL_* variables alone are not enough, because agents that start
// agentsview, such as an MCP host, often set them for their own telemetry.
const otelEnabledEnv = "AGENTSVIEW_OTEL"

// otelShutdownBudget bounds the final span flush so an unreachable collector
// cannot hold the process open.
const otelShutdownBudget = 5 * time.Second

// StartOpenTelemetry starts the trace export the standard OTEL_* variables
// select, for diagnosing agentsview's own performance, when otelEnabledEnv
// is 1 and OTEL_SDK_DISABLED is not true. A configuration error, including a console exporter, is reported and
// leaves export off rather than failing the command. The returned function
// flushes and stops the export.
func StartOpenTelemetry(ctx context.Context, stderr io.Writer) func() {
	if os.Getenv(otelEnabledEnv) != "1" || strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") {
		return func() {}
	}
	// The console exporters write to stdout, which carries command output
	// and the MCP stdio protocol.
	for _, name := range []string{"OTEL_TRACES_EXPORTER", "OTEL_METRICS_EXPORTER"} {
		if strings.Contains(os.Getenv(name), "console") {
			fmt.Fprintf(stderr, "warning: OpenTelemetry export disabled: %s=console would write to stdout; use otlp\n", name)
			return func() {}
		}
	}
	var options []oteltelemetry.Option
	if os.Getenv("OTEL_SERVICE_NAME") == "" && !resourceNamesService(os.Getenv("OTEL_RESOURCE_ATTRIBUTES")) {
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

// resourceNamesService reports whether an OTEL_RESOURCE_ATTRIBUTES value
// sets a non-empty service.name.
func resourceNamesService(attributes string) bool {
	for pair := range strings.SplitSeq(attributes, ",") {
		key, value, ok := strings.Cut(pair, "=")
		if ok && strings.TrimSpace(key) == "service.name" && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}
