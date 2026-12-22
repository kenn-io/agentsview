package server_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/service"
)

func TestHandleUsageHourlyJSONShapeAndParity(t *testing.T) {
	t.Parallel()
	te := setup(t)
	seedUsageEnv(t, te)

	summaryW := te.get(t, buildPathURL("/api/v1/usage/summary", map[string]string{
		"from":     "2024-06-01",
		"to":       "2024-06-03",
		"timezone": "UTC",
	}))
	assertStatus(t, summaryW, http.StatusOK)
	summary := decode[service.UsageSummaryResult](t, summaryW)

	hourlyW := te.get(t, buildPathURL("/api/v1/usage/hourly", map[string]string{
		"from":     "2024-06-01",
		"to":       "2024-06-03",
		"timezone": "UTC",
	}))
	assertStatus(t, hourlyW, http.StatusOK)

	var raw map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(hourlyW.Body.Bytes(), &raw))
	for _, key := range []string{"from", "to", "timezone", "totals", "hourly", "agentTotals"} {
		assert.Contains(t, raw, key, "missing key in hourly response")
	}

	hourly := decode[service.UsageHourlyResult](t, hourlyW)
	assert.Equal(t, "2024-06-01", hourly.From)
	assert.Equal(t, "2024-06-03", hourly.To)
	assert.Equal(t, "UTC", hourly.Timezone)
	assert.NotEmpty(t, hourly.Hourly)
	assert.Equal(t, summary.Totals, hourly.Totals)
	assert.Equal(t, summary.AgentTotals, hourly.AgentTotals)
}

func TestHandleUsageHourlyEmptyDayReturnsEmptyArrays(t *testing.T) {
	t.Parallel()
	te := setup(t)
	seedUsageEnv(t, te)

	w := te.get(t, buildPathURL("/api/v1/usage/hourly", map[string]string{
		"from":     "2024-07-01",
		"to":       "2024-07-01",
		"timezone": "UTC",
	}))
	assertStatus(t, w, http.StatusOK)
	assert.Contains(t, w.Body.String(), `"hourly":[]`)
	assert.Contains(t, w.Body.String(), `"agentTotals":[]`)
}

func TestHandleUsageHourlyValidation(t *testing.T) {
	t.Parallel()
	te := setup(t)

	cases := []struct {
		name  string
		query map[string]string
	}{
		{
			name:  "range exceeds 31 days",
			query: map[string]string{"from": "2024-06-01", "to": "2024-07-02"},
		},
		{
			name:  "from after to",
			query: map[string]string{"from": "2024-06-05", "to": "2024-06-01"},
		},
		{
			name:  "invalid timezone",
			query: map[string]string{"from": "2024-06-01", "to": "2024-06-01", "timezone": "Not/A_Zone"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := te.get(t, buildPathURL("/api/v1/usage/hourly", tc.query))
			assertStatus(t, w, http.StatusBadRequest)
		})
	}
}
