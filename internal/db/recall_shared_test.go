package db_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractStatsEntryCountPlanIsIndexBounded(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	rows, err := d.Reader().Query(t.Context(),
		"EXPLAIN QUERY PLAN SELECT COUNT(*) FROM recall_entries "+
			"WHERE source_run_id = 'fp-a'")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		assert.False(t, strings.HasPrefix(detail, "SCAN recall_entries"),
			"stats must not scan the whole corpus per pass: %s", detail)
	}
	require.NoError(t, rows.Err())
}

func TestClampRecallVectorCandidates(t *testing.T) {
	for _, tt := range []struct {
		name    string
		k       int
		ceiling int
		want    int
	}{
		{name: "unbounded", k: 8192, ceiling: 0, want: 8192},
		{name: "below ceiling", k: 2048, ceiling: 4096, want: 2048},
		{name: "at ceiling", k: 4096, ceiling: 4096, want: 4096},
		{name: "above ceiling", k: 8192, ceiling: 4096, want: 4096},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want,
				db.ClampRecallVectorCandidates(tt.k, tt.ceiling))
		})
	}
}

func TestRecallSchemaDefaultsReviewStateToUnreviewedAuto(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "agentsview")

	_, err := d.Writer().Exec(t.Context(), `
		INSERT INTO recall_entries (
			id, type, scope, title, body, source_session_id
		) VALUES (?, ?, ?, ?, ?, ?)`,
		"schema-default-review", "fact", "project",
		"Schema default review state",
		"A direct insert must not receive implicit trust.", "s1",
	)
	require.NoError(t, err)

	var reviewState string
	err = d.Reader().QueryRow(t.Context(),
		`SELECT review_state FROM recall_entries WHERE id = ?`,
		"schema-default-review",
	).Scan(&reviewState)
	require.NoError(t, err)
	assert.Equal(t, "unreviewed_auto", reviewState)
}

func TestOpenRepairsMissingRecallEntrySourceEpisodeIndex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := db.Open(t.Context(), path)
	require.NoError(t, err, "initial open")
	d.Close()

	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "raw open")
	_, err = conn.ExecContext(t.Context(), `DROP INDEX IF EXISTS idx_recall_entries_source_episode`)
	require.NoError(t, err, "drop source episode index")
	var count int
	err = conn.QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_master
		 WHERE type='index' AND name='idx_recall_entries_source_episode'`,
	).Scan(&count)
	require.NoError(t, err, "verify source episode index removed")
	require.Equal(t, 0, count)
	conn.Close()

	reopened, err := db.Open(t.Context(), path)
	require.NoError(t, err, "reopen after dropping index")
	defer reopened.Close()

	err = reopened.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM sqlite_master
		 WHERE type='index' AND name='idx_recall_entries_source_episode'`,
	).Scan(&count)
	require.NoError(t, err, "verify source episode index restored")
	assert.Equal(t, 1, count)
}
