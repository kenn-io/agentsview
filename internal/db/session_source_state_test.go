package db_test

import (
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListSessionSummaryIdentitiesUnderPathUsesFilePathRangeSeek(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	root := filepath.Join(t.TempDir(), "antigravity-acp")
	lower, upper := db.SourcePathPrefixBoundsForTest(root)
	rows, err := d.Reader().Query(
		t.Context(),
		"EXPLAIN QUERY PLAN "+db.ListSessionSummaryIdentitiesUnderPathQueryForTest,
		lower, upper, "antigravity-cli",
	)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())

	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "idx_sessions_file_path")
	assert.Contains(t, plan, "file_path>? AND file_path<?",
		"summary identity lookup must seek only the affected store root range")
}

func TestUserTrashRemainsRejectedByEverySessionUpsert(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "session", "project")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "session"))

	err := d.UpsertSession(t.Context(), db.Session{ID: "session", Project: "changed"})
	require.ErrorIs(t, err, db.ErrSessionTrashed)
	result, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session:     db.Session{ID: "session", Project: "changed"},
		DataVersion: db.CurrentDataVersion(),
	}})
	require.ErrorIs(t, err, db.ErrSessionTrashed)
	assert.Equal(t, 1, result.ExcludedSessions)

	var cause *string
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		"SELECT deletion_cause FROM sessions WHERE id = ?", "session",
	).Scan(&cause))
	assert.Nil(t, cause, "legacy and user trash keep the established NULL cause")
}
