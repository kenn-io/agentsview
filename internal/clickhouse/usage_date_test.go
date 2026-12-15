package clickhouse

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/readbase"
)

func TestUsageReportDateAcrossMidnightRollback(t *testing.T) {
	const zone = "America/St_Johns"
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	const ts = "2010-11-07T02:45:00Z"
	assert.Equal(t, "2010-11-07", chUsageReportDate(ts, loc))
	assert.Equal(t, "2010-11-06", readbase.AnalyticsLocalDate(ts, zone))
}
