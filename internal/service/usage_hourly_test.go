//go:build fts5

package service_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestBuildHourlyUsageFilterValidation(t *testing.T) {
	t.Parallel()

	t.Run("defaults omitted bounds to today in timezone", func(t *testing.T) {
		t.Parallel()
		loc, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		wantToday := time.Now().In(loc).Format(time.DateOnly)
		f, err := service.BuildHourlyUsageFilter(service.UsageRequest{Timezone: "America/New_York"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, wantToday, f.From)
		assert.Equal(t, wantToday, f.To)
		assert.Equal(t, "America/New_York", f.Timezone)
	})

	t.Run("single bound fills its peer", func(t *testing.T) {
		t.Parallel()
		f, err := service.BuildHourlyUsageFilter(service.UsageRequest{From: "2026-08-10"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, "2026-08-10", f.From)
		assert.Equal(t, "2026-08-10", f.To)

		f, err = service.BuildHourlyUsageFilter(service.UsageRequest{To: "2026-08-12"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, "2026-08-12", f.From)
		assert.Equal(t, "2026-08-12", f.To)
	})

	t.Run("31 days allowed and 32 days rejected", func(t *testing.T) {
		t.Parallel()
		_, err := service.BuildHourlyUsageFilter(service.UsageRequest{From: "2026-08-01", To: "2026-08-31"}, service.ModelGroups{})
		require.NoError(t, err)

		_, err = service.BuildHourlyUsageFilter(service.UsageRequest{From: "2026-08-01", To: "2026-09-01"}, service.ModelGroups{})
		var inputErr *service.UsageInputError
		require.ErrorAs(t, err, &inputErr)
		assert.Contains(t, inputErr.Error(), "31 days")
	})
}

func TestHTTPBackend_UsageHourly_RoundtripAndVersionGate(t *testing.T) {
	t.Parallel()
	env := newHTTPBackendEnv(t)
	svc := env.Backend("", false)

	res, err := svc.UsageHourly(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "2024-06-01", res.From)
	assert.Equal(t, "2024-06-03", res.To)
	assert.Equal(t, "UTC", res.Timezone)

	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	older := servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{
		APIVersion: service.UsageHourlyAPIVersion - 1,
	})
	_, err = older.UsageHourly(t.Context(), service.UsageRequest{From: "2024-06-01", To: "2024-06-01"})
	require.ErrorContains(t, err, "does not support hourly usage")
	assert.Zero(t, requests)
}
