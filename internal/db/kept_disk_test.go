package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrendsDiskRejectsLateFillsAfterClose(t *testing.T) {
	for _, state := range []string{"unopened", "open"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			d := coretest.Open(t)
			if state == "open" {
				d.TrendsPartsDisk()
				require.True(t, d.TrendsDisk.Enabled())
			}
			require.NoError(t, d.Close())
			d.TrendsPartsDisk()
			assert.False(t, d.TrendsDisk.Put("late", "v1", []byte("result")))
		})
	}
}
