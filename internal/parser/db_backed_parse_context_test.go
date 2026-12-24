package parser

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The zcode mtime lookup is the deepest database work in the metadata and
// parse paths, and it tolerates a missing model_usage table, so a swallowed
// query error there would silently degrade FileMtime instead of aborting the
// parse. This reaches the usage-mtime query itself: the session row is loaded
// under a live context and only the mtime lookup observes the dead one.
func TestZCodeMtimeQueryPropagatesCanceledContext(t *testing.T) {
	fixture := newZCodeTestFixture(t)
	fixture.insertSession(
		t, "session-mtime-ctx", "/workspace/app", "Canceled",
		"2026-07-06T13:00:00Z", "2026-07-06T13:01:00Z", "", "",
	)
	row, err := loadZCodeSessionRow(
		t.Context(), fixture.database, "session-mtime-ctx",
	)
	require.NoError(t, err)

	t.Run("canceled context aborts the usage-mtime query", func(t *testing.T) {
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		mtime, err := zcodeSessionFileMtime(canceled, fixture.DBPath, fixture.database, row)
		require.Error(t, err, "canceled context must abort the zcode usage-mtime query")
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, mtime)
	})

	t.Run("missing usage table stays tolerated", func(t *testing.T) {
		_, err := fixture.database.ExecContext(t.Context(), `DROP TABLE model_usage`)
		require.NoError(t, err)
		oldDBMtime := time.Date(2026, 7, 6, 13, 0, 0, 0, time.UTC)
		require.NoError(t, os.Chtimes(fixture.DBPath, oldDBMtime, oldDBMtime))

		mtime, err := zcodeSessionFileMtime(
			t.Context(), fixture.DBPath, fixture.database, row,
		)
		require.NoError(t, err)
		assert.Equal(
			t, int64(1783342860000000000), mtime,
			"a missing model_usage table must not turn into an error",
		)
	})
}
