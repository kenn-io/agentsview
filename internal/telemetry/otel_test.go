package telemetry

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// otlpCollector records the bodies of OTLP/HTTP trace exports.
func otlpCollector(t *testing.T) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if !assert.NoError(t, err) {
				return
			}
			reader = gz
		}
		body, err := io.ReadAll(reader)
		assert.NoError(t, err)
		if r.URL.Path == "/v1/traces" {
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

// keepOTelGlobals restores the providers StartOpenTelemetry replaces.
func keepOTelGlobals(t *testing.T) {
	t.Helper()
	tracer, meter, propagator := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(tracer)
		otel.SetMeterProvider(meter)
		otel.SetTextMapPropagator(propagator)
	})
	otel.SetTextMapPropagator(propagation.TraceContext{})
}

func TestStartOpenTelemetry(t *testing.T) {
	for _, tc := range []struct {
		name, enabled, exporter, metrics, serviceName, disabled string
		wantExport                                              bool
		wantWarning                                             string
	}{
		{name: "standard variables alone export nothing", exporter: "otlp"},
		{name: "opt-in exports as agentsview", enabled: "1", exporter: "otlp", wantExport: true},
		{name: "opt-in keeps a configured service name", enabled: "1", exporter: "otlp", serviceName: "agentsview-bench", wantExport: true},
		{name: "console exporter is refused", enabled: "1", exporter: "console", wantWarning: "OTEL_TRACES_EXPORTER=console"},
		{name: "console metrics exporter is refused", enabled: "1", exporter: "otlp", metrics: "console", wantWarning: "OTEL_METRICS_EXPORTER=console"},
		{name: "unknown exporter is reported", enabled: "1", exporter: "bogus", wantWarning: "OpenTelemetry export disabled"},
		{name: "a disabled SDK exports nothing", enabled: "1", exporter: "otlp", disabled: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepOTelGlobals(t)
			endpoint, exported := otlpCollector(t)
			t.Setenv(otelEnabledEnv, tc.enabled)
			t.Setenv("OTEL_TRACES_EXPORTER", tc.exporter)
			metrics := tc.metrics
			if metrics == "" {
				metrics = "none"
			}
			t.Setenv("OTEL_METRICS_EXPORTER", metrics)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
			// Pin what the caller's environment could override.
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint+"/v1/traces")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")
			t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
			t.Setenv("OTEL_SDK_DISABLED", tc.disabled)
			t.Setenv("OTEL_SERVICE_NAME", tc.serviceName)
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
			var stderr bytes.Buffer

			stop := StartOpenTelemetry(t.Context(), &stderr)
			_, span := otel.Tracer("otel-test").Start(t.Context(), "probe-span")
			span.End()
			stop()

			bodies := exported()
			if tc.wantWarning != "" {
				assert.Contains(t, stderr.String(), tc.wantWarning)
			} else {
				assert.Empty(t, stderr.String())
			}
			if !tc.wantExport {
				assert.Empty(t, bodies)
				return
			}
			require.Len(t, bodies, 1, "shutdown flushes the span")
			assert.Contains(t, bodies[0], "probe-span")
			want := tc.serviceName
			if want == "" {
				want = "agentsview"
			}
			assert.Contains(t, bodies[0], want)
		})
	}
}

func TestResourceNamesService(t *testing.T) {
	t.Parallel()
	for attributes, want := range map[string]bool{
		"":               false,
		"service.name=x": true,
		"deployment.environment=dev, service.name = x": true,
		"foo.service.name=x":                           false,
		"service.name=":                                false,
		"service.name":                                 false,
		"service.namespace=x":                          false,
	} {
		assert.Equal(t, want, resourceNamesService(attributes), attributes)
	}
}
