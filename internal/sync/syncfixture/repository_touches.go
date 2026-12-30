package syncfixture

import (
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func StoredRepositoryTouches(t *testing.T, database *archivedb.DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := database.Reader().QueryContext(t.Context(), `SELECT m.ordinal,t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	result := map[int]string{}
	for rows.Next() {
		var ordinal int
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &raw))
		result[ordinal] = raw
	}
	require.NoError(t, rows.Err())
	return result
}

func TouchLabels(call db.ToolCall) []string {
	var labels []string
	for _, ref := range call.RepositoryTouches {
		labels = append(labels, ref.DisplayLabel)
	}
	return labels
}
