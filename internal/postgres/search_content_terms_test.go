package postgres

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRecordSpanErrorOmitsMessage(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	_, span := provider.Tracer("test").Start(t.Context(), "search")
	err := fmt.Errorf("pg terms search: %w", &pgconn.PgError{
		Code: "22021", Message: "invalid byte sequence near secretterm",
	})

	recordSpanError(span, err)
	span.End()

	ended := recorder.Ended()
	require.Len(t, ended, 1)
	assert.Equal(t, codes.Error, ended[0].Status().Code)
	assert.Empty(t, ended[0].Status().Description)
	assert.Empty(t, ended[0].Events(), "no exception event carries the message")
	attrs := map[string]string{}
	for _, kv := range ended[0].Attributes() {
		attrs[string(kv.Key)] = kv.Value.String()
	}
	assert.Equal(t, "22021", attrs["db.response.status_code"])
	assert.Equal(t, "*pgconn.PgError", attrs["error.type"])
	for key, value := range attrs {
		assert.NotContains(t, value, "secretterm", key)
	}
}
