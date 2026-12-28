package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListSessionSummaryIdentitiesUnderPathUsesFilePathRangeSeek(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	root := filepath.Join(t.TempDir(), "antigravity-acp")
	lower, upper := sourcePathPrefixBounds(root)
	rows, err := d.Reader().Query(
		t.Context(),
		"EXPLAIN QUERY PLAN "+listSessionSummaryIdentitiesUnderPathQuery,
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
	d := testDB(t)
	insertSession(t, d, "session", "project")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "session"))

	err := d.UpsertSession(t.Context(), Session{ID: "session", Project: "changed"})
	require.ErrorIs(t, err, ErrSessionTrashed)
	result, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{{
		Session:     Session{ID: "session", Project: "changed"},
		DataVersion: CurrentDataVersion(),
	}})
	require.ErrorIs(t, err, ErrSessionTrashed)
	assert.Equal(t, 1, result.ExcludedSessions)

	var cause *string
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		"SELECT deletion_cause FROM sessions WHERE id = ?", "session",
	).Scan(&cause))
	assert.Nil(t, cause, "legacy and user trash keep the established NULL cause")
}

func insertSessionWithSourcePath(
	tb testing.TB,
	d *DB,
	id string,
	agent string,
	path string,
	opts ...func(*Session),
) {
	tb.Helper()
	insertSession(tb, d, id, "proj", append([]func(*Session){
		func(s *Session) {
			s.Agent = agent
			s.FilePath = &path
		},
	}, opts...)...)
}
