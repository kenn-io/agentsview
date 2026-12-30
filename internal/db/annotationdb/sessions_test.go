package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestDeleteSession_LargeSessionFTSDelete(t *testing.T) {
	t.Parallel()
	d := openBulkFTSDeleteFixtureDB(t, true)
	coretest.RequireFTS(t, d.DB)

	schemaBefore := readSchemaVersion(t, d)
	require.NoError(t, d.DeleteSession(t.Context(), largeSessionFixtureID), "DeleteSession")

	coretest.RequireSessionGone(t, d.DB, largeSessionFixtureID)
	assertNoFTSLeak(t, d, largeSessionFixtureToken)
	assert.Equal(t, schemaBefore, readSchemaVersion(t, d),
		"deleting a session should not run DDL or bump schema_version")

	var neighborPins int
	err := d.Reader().QueryRow(t.Context(),
		"SELECT count(*) FROM pinned_messages WHERE session_id LIKE ?",
		largeSessionNeighborPrefix+"-%",
	).Scan(&neighborPins)
	require.NoError(t, err, "neighbor pins count")
	assert.Equal(t, smallCrossSessionNeighbors, neighborPins,
		"neighbor pins count")
}

func BenchmarkDeleteSessionLargeFTS(b *testing.B) {
	coretest.RouteBenchmarkLogs(b)
	parentDir := b.TempDir()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			b.StopTimer()
			d, cleanup := openLargeSessionFixtureDB(b, parentDir, &largeSessionPoisonFixture)
			defer cleanup()
			coretest.RequireFTS(b, d.DB)
			schemaBefore := readSchemaVersion(b, d)
			b.StartTimer()
			require.NoError(b, d.DeleteSession(b.Context(), largeSessionFixtureID))
			b.StopTimer()
			coretest.RequireSessionGone(b, d.DB, largeSessionFixtureID)
			assertNoFTSLeak(b, d, largeSessionFixtureToken)
			assert.Equal(b, schemaBefore, readSchemaVersion(b, d),
				"deleting a session should not run DDL or bump schema_version")
			cleanup()
			b.StartTimer()
		}()
	}
}
