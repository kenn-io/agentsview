package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadLocationOrUsesLocalTimezone(t *testing.T) {
	if runReporterTimezoneProcess(t, "America/New_York") {
		return
	}
	local := time.Local //nolint:forbidigo // Verify that Local uses the process timezone directly.
	usageLocationCache.Store("Local", time.UTC)
	require.Same(t, local, LoadLocationOr("Local", time.UTC))
}
