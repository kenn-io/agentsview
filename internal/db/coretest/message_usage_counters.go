package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func ReadStoredUsageCounters(t *testing.T, d *db.DB, sessionID string) []StoredUsageCounters {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(), `
		SELECT usage_output_tokens, usage_web_search_requests
		FROM messages WHERE session_id = ? ORDER BY ordinal`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	var got []StoredUsageCounters
	for rows.Next() {
		var c StoredUsageCounters
		require.NoError(t, rows.Scan(&c.OutputTokens, &c.WebSearchRequests))
		got = append(got, c)
	}
	require.NoError(t, rows.Err())
	return got
}

type StoredUsageCounters struct {
	OutputTokens, WebSearchRequests int64
}
