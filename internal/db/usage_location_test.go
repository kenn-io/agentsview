package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadLocationOrUsesLocalTimezone(t *testing.T) {
	t.Parallel()
	local := time.Local //nolint:forbidigo // Verify that Local uses the process timezone directly.
	usageLocationCache.Store("Local", time.UTC)
	t.Cleanup(func() { usageLocationCache.Delete("Local") })
	require.Same(t, local, LoadLocationOr("Local", time.UTC))
}
